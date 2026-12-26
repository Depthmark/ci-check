package kube

import (
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// serve starts an API server that answers with h, and returns its client and
// the path of the token file the client reads.
func serve(t *testing.T, h http.HandlerFunc) (*Client, string) {
	t.Helper()
	srv := httptest.NewTLSServer(h)
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	ca, token := filepath.Join(dir, "ca.crt"), filepath.Join(dir, "token")
	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	if err := os.WriteFile(ca, cert, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(token, []byte("first\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := New(srv.URL, ca, token)
	if err != nil {
		t.Fatal(err)
	}
	return c, token
}

func TestDo_SendsTheCurrentTokenAndDecodes(t *testing.T) {
	var auth, contentType, body string
	c, token := serve(t, func(w http.ResponseWriter, r *http.Request) {
		auth, contentType = r.Header.Get("Authorization"), r.Header.Get("Content-Type")
		data, _ := io.ReadAll(r.Body)
		body = string(data)
		_, _ = io.WriteString(w, `{"kind":"Pod","unread":1}`)
	})
	var out struct {
		Kind string `json:"kind"`
	}
	if err := c.Do(t.Context(), http.MethodPatch, "/x", "application/merge-patch+json", map[string]int{"a": 1}, &out); err != nil {
		t.Fatal(err)
	}
	if auth != "Bearer first" || contentType != "application/merge-patch+json" || body != `{"a":1}` || out.Kind != "Pod" {
		t.Errorf("got auth %q, type %q, body %q, kind %q", auth, contentType, body, out.Kind)
	}
	if err := os.WriteFile(token, []byte("second"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := c.Do(t.Context(), http.MethodGet, "/x", "", nil, nil); err != nil {
		t.Fatal(err)
	}
	if auth != "Bearer second" {
		t.Errorf("after the kubelet replaced the token, got %q, want the new one", auth)
	}
}

func TestDo_Refused(t *testing.T) {
	tests := []struct {
		name     string
		answer   http.HandlerFunc
		want     string
		notFound bool
	}{
		{"a refusal carries its message", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"message":"pods is forbidden"}`)
		}, "answered 403: pods is forbidden", false},
		{"a missing object", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `<html>`)
		}, "answered 404", true},
		{"a redirect is not followed", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "https://elsewhere.invalid/", http.StatusFound)
		}, "answered 302", false},
		{"an answer that is not JSON", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `nope`)
		}, "decoding", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, _ := serve(t, tt.answer)
			err := c.Do(t.Context(), http.MethodGet, "/x", "", nil, new(struct{}))
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("got %v, want an error with %q", err, tt.want)
			}
			if NotFound(err) != tt.notFound {
				t.Errorf("NotFound = %v, want %v", NotFound(err), tt.notFound)
			}
		})
	}
}

func TestNew_RefusesAnotherServersCertificate(t *testing.T) {
	c, token := serve(t, func(http.ResponseWriter, *http.Request) { t.Error("the server was reached") })
	other := filepath.Join(t.TempDir(), "ca.crt")
	if err := os.WriteFile(other, []byte("not a certificate"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := New(c.base, other, token); err == nil {
		t.Error("a CA file with no certificate was accepted")
	}
	c.http.Transport.(*http.Transport).TLSClientConfig.RootCAs = nil
	if err := c.Do(t.Context(), http.MethodGet, "/x", "", nil, nil); err == nil {
		t.Error("a certificate the CA did not sign was accepted")
	}
}
