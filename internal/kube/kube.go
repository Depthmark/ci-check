// Package kube calls the Kubernetes API of the cluster a pod runs in, as the
// pod's own service account, on the standard library only. It knows no resource
// type: each caller names a path and decodes the fields it reads.
package kube

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"time"
)

const (
	// credentials is where Kubernetes mounts a pod's service account.
	credentials = "/var/run/secrets/kubernetes.io/serviceaccount/"

	// requestTimeout bounds one call, its answer included.
	requestTimeout = 15 * time.Second

	// maxAnswerBytes bounds an answer. The largest is a list of pods, at about
	// 10 KiB each.
	maxAnswerBytes = 64 << 20
)

// StatusError is an answer of the API server that is not a success.
type StatusError struct {
	Code    int
	Message string
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("the API server answered %d: %s", e.Code, e.Message)
}

// NotFound reports whether err is the API server saying the object is gone.
func NotFound(err error) bool {
	var status *StatusError
	return errors.As(err, &status) && status.Code == http.StatusNotFound
}

// Client calls one API server. It is safe for concurrent use.
type Client struct {
	base      string
	tokenFile string
	http      *http.Client
}

// InCluster returns the client of the pod this process runs in.
func InCluster() (*Client, error) {
	host, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT")
	if host == "" || port == "" {
		return nil, errors.New("KUBERNETES_SERVICE_HOST and KUBERNETES_SERVICE_PORT are not set: this runs in a pod only")
	}
	return New("https://"+net.JoinHostPort(host, port), credentials+"ca.crt", credentials+"token")
}

// New returns the client of the API server at base, whose certificate the
// authority in caFile signs. It sends the token in tokenFile, read again at
// each call because the kubelet replaces it.
func New(base, caFile, tokenFile string) (*Client, error) {
	ca, err := os.ReadFile(caFile)
	if err != nil {
		return nil, fmt.Errorf("reading the cluster's certificate authority: %w", err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) {
		return nil, fmt.Errorf("%s holds no PEM certificate", caFile)
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	return &Client{
		base:      base,
		tokenFile: tokenFile,
		http: &http.Client{
			Transport: transport,
			Timeout:   requestTimeout,
			// The token goes to the API server and nowhere else.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

// Do calls path, sends in as JSON of contentType and decodes a success into
// out, or copies it there when out is a *[]byte, as a pod's log needs. Either
// may be nil. Any other answer is a *StatusError.
func (c *Client) Do(ctx context.Context, method, path, contentType string, in, out any) error {
	var body io.Reader
	if in != nil {
		data, err := json.Marshal(in)
		if err != nil {
			return fmt.Errorf("encoding the request: %w", err)
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return fmt.Errorf("building the request: %w", err)
	}
	token, err := os.ReadFile(c.tokenFile)
	if err != nil {
		return fmt.Errorf("reading the service account token: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	req.Header.Set("Accept", "application/json")
	if in != nil {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("calling the API server: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswerBytes+1))
	if err != nil {
		return fmt.Errorf("reading the API server's answer: %w", err)
	}
	if len(data) > maxAnswerBytes {
		return fmt.Errorf("the API server's answer is larger than %d bytes", maxAnswerBytes)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		var status struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(data, &status) // a proxy in front may answer in HTML
		return &StatusError{Code: resp.StatusCode, Message: status.Message}
	}
	switch out := out.(type) {
	case nil:
		return nil
	case *[]byte:
		*out = data
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("decoding the API server's answer: %w", err)
	}
	return nil
}
