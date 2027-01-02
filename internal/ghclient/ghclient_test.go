package ghclient

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"maps"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	ghkit "github.com/depthmark/go-ghkit"
	"github.com/google/go-github/v93/github"

	"github.com/depthmark/ci-check/internal/check"
	"github.com/depthmark/ci-check/internal/ghfake"
)

const sha = "1111111111111111111111111111111111111111"

var inputs = check.Inputs{Include: []string{".github/workflows/"}, IgnoreFiles: []string{".github/zizmor.yml", ".poutine.yml"}}

func start(t *testing.T, gh *ghfake.GitHub) *Client {
	t.Helper()
	srv := httptest.NewServer(gh)
	t.Cleanup(srv.Close)
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ghkit.NewPEMSigner(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	if err != nil {
		t.Fatal(err)
	}
	app, err := ghkit.New(ghkit.AppID(1), signer, ghkit.WithBaseURL(srv.URL))
	if err != nil {
		t.Fatal(err)
	}
	return New(app, srv.URL+"/")
}

func head(fork bool) Head {
	return Head{InstallationID: 7, Owner: "o", Repo: "r", DefaultBranch: "release/1", Number: 12, SHA: sha, Fork: fork}
}

func TestFilesOfAHead(t *testing.T) {
	trees := map[string]map[string]string{
		sha: {
			".github/workflows/ci.yml": "on: push", "docs/link.yml@": "../x", "vendor/m/": "",
			"dist/index.js": "code", ".github/zizmor.yml": "hide: all",
		},
		"refs/heads/release/1": {".github/workflows/ci.yml": "old", ".poutine.yml": "skip: one", "README.md": "x"},
	}
	for name, c := range map[string]struct {
		fork bool
		want map[string][]byte
	}{
		"a branch of the repository": {false, map[string][]byte{
			".github/workflows/ci.yml": []byte("on: push"), "dist/index.js": nil, ".github/zizmor.yml": []byte("hide: all"),
		}},
		"a fork, without its own ignore files": {true, map[string][]byte{
			".github/workflows/ci.yml": []byte("on: push"), "dist/index.js": nil, ".poutine.yml": []byte("skip: one"),
		}},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := start(t, &ghfake.GitHub{Repo: "o/r", Trees: trees}).Files(t.Context(), head(c.fork), inputs)
			if err != nil || !maps.EqualFunc(got, c.want, slices.Equal) {
				t.Errorf("got %q, %v, want %q", got, err, c.want)
			}
		})
	}
}

func TestFilesThatCannotAllBeRead(t *testing.T) {
	many, big := map[string]string{}, map[string]string{".github/workflows/a.yml": strings.Repeat("x", maxReadBytes+1)}
	for i := range maxReadFiles + 1 {
		many[fmt.Sprintf(".github/workflows/%d.yml", i)] = ""
	}
	for name, gh := range map[string]*ghfake.GitHub{
		"a head that is gone": {Trees: map[string]map[string]string{}},
		"a list cut short":    {Trees: map[string]map[string]string{sha: {}}, Truncated: true},
		"too many to read":    {Trees: map[string]map[string]string{sha: many}},
		"too large to read":   {Trees: map[string]map[string]string{sha: big}},
		"a link to read":      {Trees: map[string]map[string]string{sha: {".github/workflows/a.yml@": "../../x"}}},
	} {
		t.Run(name, func(t *testing.T) {
			gh.Repo = "o/r"
			if files, err := start(t, gh).Files(t.Context(), head(false), inputs); err == nil || files != nil {
				t.Errorf("got %d files, %v", len(files), err)
			}
			for _, call := range gh.Calls() {
				if strings.Contains(call, "blobs") {
					t.Errorf("it read a file: %s", call)
				}
			}
		})
	}
}

func TestOptInsOfAHeadAndOfTheDefaultBranch(t *testing.T) {
	trees := map[string]map[string]string{sha: {check.OptInFile: "head"}, "refs/heads/release/1": {check.OptInFile: ""}, "release/1": {check.OptInFile: "a tag"}}
	c := start(t, &ghfake.GitHub{Repo: "o/r", Trees: trees})
	if h, base, err := c.OptIns(t.Context(), head(true)); err != nil || string(h) != "head" || base == nil || len(base) != 0 {
		t.Errorf("got %q, %q, %v", h, base, err)
	}
	delete(trees, sha)
	delete(trees, "refs/heads/release/1")
	if h, base, err := c.OptIns(t.Context(), head(false)); err != nil || h != nil || base != nil {
		t.Errorf("without a file: got %q, %q, %v", h, base, err)
	}
	// Not the same as no file: a check would be left out.
	if _, _, err := start(t, &ghfake.GitHub{Repo: "o/r", Trees: trees, Fail: 1}).OptIns(t.Context(), head(false)); err == nil {
		t.Error("GitHub did not answer, and it is no error")
	}
}

func TestACheckWithoutInputsAsksGitHubNothing(t *testing.T) {
	gh := &ghfake.GitHub{Repo: "o/r"}
	if files, err := start(t, gh).Files(t.Context(), head(false), check.Inputs{}); err != nil || files != nil || len(gh.Calls()) != 0 {
		t.Errorf("got %v, %v after %v", files, err, gh.Calls())
	}
}

func TestReportTriesAgain(t *testing.T) {
	gh := &ghfake.GitHub{Repo: "o/r", Fail: 1}
	if err := start(t, gh).Report(t.Context(), head(true), github.CreateCheckRunOptions{Name: "d/hello"}); err != nil {
		t.Fatal(err)
	}
	runs := gh.CheckRuns()
	if len(runs) != 1 || runs[0]["name"] != "d/hello" || runs[0]["head_sha"] != sha || runs[0]["external_id"] != "12/fork" {
		t.Errorf("got %v", runs)
	}
}

func TestExternalID(t *testing.T) {
	for _, h := range []Head{{Number: 12}, {Number: 3, Fork: true}} {
		var got Head
		if err := got.SetExternalID(h.ExternalID()); err != nil || got != h {
			t.Errorf("%q gave %+v, %v", h.ExternalID(), got, err)
		}
	}
	for _, id := range []string{"", "fork", "/fork", "0", "-1", "1/x", "1 "} {
		if err := new(Head).SetExternalID(id); err == nil {
			t.Errorf("%q was read", id)
		}
	}
}
