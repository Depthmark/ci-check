// Package ghfake is as much of GitHub's REST API as the checks service calls,
// for its tests. It answers a call only when the token holds the one
// permission that call needs, so a wider token fails a test.
package ghfake

import (
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/v2"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// GitHub is one repository of one installation. Set its fields before the
// first call.
type GitHub struct {
	// Repo is its owner and name, and Trees the files of each commit or
	// branch by path. A path that ends with "@" is a link, and one that ends
	// with "/" a submodule.
	Repo  string
	Trees map[string]map[string]string

	// Truncated cuts every list of files, and Fail is how many calls are
	// answered 502 first.
	Truncated bool
	Fail      int

	// Deliveries are those of the App, the newest first, listed two to a
	// page. Redeliver is called with the ID of one to send again.
	Deliveries []map[string]any
	Redeliver  func(id string)

	mu    sync.Mutex
	calls []string         // guarded by mu
	runs  []map[string]any // guarded by mu
}

// Calls returns the method and path of each call but those for a token.
func (g *GitHub) Calls() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.calls
}

// CheckRuns returns the check runs written, as they came.
func (g *GitHub) CheckRuns() []map[string]any {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.runs
}

func (g *GitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if path, ok := strings.CutPrefix(r.URL.Path, "/app/hook/deliveries"); ok {
		g.deliveries(w, r, path)
		return
	}
	var body map[string]any
	if r.Method == http.MethodPost {
		if err := json.UnmarshalRead(r.Body, &body); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
	}
	if strings.HasSuffix(r.URL.Path, "/access_tokens") {
		permissions, _ := body["permissions"].(map[string]any)
		var token strings.Builder
		token.WriteString("ghs_")
		for name, level := range permissions {
			token.WriteString(name + ":" + level.(string) + ";")
		}
		_, name, _ := strings.Cut(g.Repo, "/")
		answer(w, http.StatusCreated, map[string]any{
			"token": token.String(), "permissions": permissions, "repository_selection": "selected",
			"repositories": []map[string]any{{"id": 1, "name": name, "full_name": g.Repo}},
			"expires_at":   time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
		})
		return
	}
	path, ok := strings.CutPrefix(r.URL.EscapedPath(), "/repos/"+g.Repo+"/")
	g.calls = append(g.calls, r.Method+" "+path)
	if g.Fail > 0 {
		g.Fail--
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	need := "contents:read;"
	if path == "check-runs" {
		need = "checks:write;"
	}
	if _, token, _ := strings.Cut(r.Header.Get("Authorization"), "ghs_"); !ok || token != need {
		answer(w, http.StatusForbidden, map[string]any{"message": "this token holds " + token + " and not " + need})
		return
	}
	ref, isTree := strings.CutPrefix(path, "git/trees/")
	sha, isBlob := strings.CutPrefix(path, "git/blobs/")
	file, isFile := strings.CutPrefix(path, "contents/")
	ref, _ = url.PathUnescape(ref)
	files, known := g.Trees[ref]
	content, there := g.Trees[r.URL.Query().Get("ref")][file]
	switch {
	case isFile && there:
		answer(w, http.StatusOK, map[string]any{
			"type": "file", "path": file, "size": len(content),
			"encoding": "base64", "content": base64.StdEncoding.EncodeToString([]byte(content)),
		})
	case isTree && known && r.URL.Query().Get("recursive") == "1":
		entries := []map[string]any{}
		for path, content := range files {
			mode, kind := "100644", "blob"
			if link, ok := strings.CutSuffix(path, "@"); ok {
				path, mode = link, "120000"
			} else if module, ok := strings.CutSuffix(path, "/"); ok {
				path, mode, kind = module, "160000", "commit"
			}
			entries = append(entries, map[string]any{"path": path, "mode": mode, "type": kind, "sha": blobSHA(content), "size": len(content)})
		}
		answer(w, http.StatusOK, map[string]any{"sha": ref, "tree": entries, "truncated": g.Truncated})
	case isBlob:
		for _, files := range g.Trees {
			for _, content := range files {
				if blobSHA(content) == sha {
					_, _ = w.Write([]byte(content))
					return
				}
			}
		}
		w.WriteHeader(http.StatusNotFound)
	case path == "check-runs" && r.Method == http.MethodPost:
		g.runs = append(g.runs, body)
		answer(w, http.StatusCreated, map[string]any{"id": len(g.runs)})
	default:
		answer(w, http.StatusNotFound, map[string]any{"message": "Not Found"})
	}
}

// deliveries answers the App itself, and no installation.
func (g *GitHub) deliveries(w http.ResponseWriter, r *http.Request, path string) {
	g.calls = append(g.calls, r.Method+" deliveries"+path)
	if token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); !ok || strings.Count(token, ".") != 2 {
		answer(w, http.StatusUnauthorized, map[string]any{"message": "this is no JWT"})
		return
	}
	if id, ok := strings.CutSuffix(path, "/attempts"); ok && r.Method == http.MethodPost {
		g.Redeliver(strings.TrimPrefix(id, "/"))
		answer(w, http.StatusAccepted, map[string]any{})
		return
	}
	from, _ := strconv.Atoi(r.URL.Query().Get("cursor"))
	to := min(from+2, len(g.Deliveries))
	if to < len(g.Deliveries) {
		w.Header().Set("Link", `<http://`+r.Host+r.URL.Path+`?cursor=`+strconv.Itoa(to)+`>; rel="next"`)
	}
	answer(w, http.StatusOK, g.Deliveries[from:to])
}

func blobSHA(content string) string {
	sum := sha1.Sum([]byte(content)) //nolint:gosec // as long as a Git object ID, and nothing more
	return hex.EncodeToString(sum[:])
}

func answer(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.MarshalWrite(w, body)
}
