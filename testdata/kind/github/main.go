// Command github stands in for GitHub in the kind test, beside the checks
// service: go-ghkit sends a token over plain HTTP to its own host only. It
// serves one repository, and run again inside its pod it does what GitHub and
// a reader do:
//
//	github                          serve the API on 127.0.0.1:8081
//	github open <head> [fork]       deliver a pull request with that head
//	github runs <head>              its check runs, with the scanners that found something
package main

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/depthmark/ci-check/internal/check"
	"github.com/depthmark/ci-check/internal/ghfake"
)

const (
	address = "127.0.0.1:8081"
	service = "http://127.0.0.1:8080/webhook"
	secret  = "kind"
)

//go:embed bad.yml
var bad string

const clean = `name: clean
on: push
permissions: {}
jobs:
  a:
    runs-on: ubuntu-24.04
    timeout-minutes: 5
    steps:
      - run: echo ok
`

// hidden is bad with, for each scanner, the ignore file that hides it.
func hidden() map[string]string {
	return map[string]string{
		".github/workflows/ci.yml": bad,
		".github/actionlint.yaml":  "paths:\n  .github/workflows/**:\n    ignore: ['.*']\n",
		".github/zizmor.yml": "rules:\n  artipacked: {disable: true}\n  dangerous-triggers: {disable: true}\n" +
			"  excessive-permissions: {disable: true}\n  template-injection: {disable: true}\n  unpinned-uses: {disable: true}\n",
		".poutine.yml":  "skip:\n  - level: [note, warning, error]\n",
		".plumber.yaml": "version: '2.0'\ngithub:\n  controls:\n    containerImageMustNotUseForbiddenTags: {enabled: true, tags: [latest]}\n",
	}
}

// sha is the commit named by one hexadecimal digit, repeated.
func sha(name string) string { return strings.Repeat(name, 40) }

func main() {
	log.SetFlags(0)
	switch {
	case len(os.Args) == 1:
		serve()
	case os.Args[1] == "open":
		open(os.Args[2], len(os.Args) > 3)
	case os.Args[1] == "runs":
		runs(os.Args[2])
	}
}

func serve() {
	gh := &ghfake.GitHub{Repo: "o/r", Trees: map[string]map[string]string{
		"refs/heads/main": {"README.md": "x", check.OptInFile: "_version: 1\nopt_in: [hello-world]\n"},
		sha("a"):          {".github/workflows/ci.yml": bad},
		sha("b"):          {".github/workflows/ci.yml": clean, "docs/link@": "x"},
		sha("c"):          {"README.md": "x"},
		sha("d"):          hidden(),
		sha("e"):          hidden(),
		sha("f"):          {".github/workflows/ci.yml": clean, "action.yml@": "hidden.txt", "hidden.txt": "x"},
		sha("1"):          {check.OptInFile: "_version: 1\nopt_in: [absent]\n", "infra/main.tf": "x"},
	}}
	mux := http.NewServeMux()
	mux.Handle("/", gh)
	mux.HandleFunc("GET /written", func(w http.ResponseWriter, _ *http.Request) { _ = json.MarshalWrite(w, gh.CheckRuns()) })
	srv := &http.Server{Addr: address, Handler: mux, ReadHeaderTimeout: time.Second}
	log.Fatal(srv.ListenAndServe())
}

func open(name string, fork bool) {
	from := 1
	if fork {
		from = 2
	}
	body := fmt.Appendf(nil, `{"action": "opened", "number": 1, "installation": {"id": 1},
		"repository": {"id": 1, "name": "r", "owner": {"login": "o"}, "default_branch": "main", "custom_properties": {"tier": "critical"}},
		"pull_request": {"number": %d, "updated_at": %q, "base": {"ref": "main"}, "head": {"sha": %q, "repo": {"id": %d}}}}`,
		name[0], time.Now().UTC().Format(time.RFC3339), sha(name), from)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	req, err := http.NewRequest(http.MethodPost, service, bytes.NewReader(body))
	if err != nil {
		log.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-GitHub-Event", "pull_request")
	req.Header.Set("X-GitHub-Delivery", "kind-"+name)
	req.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		log.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	answer, _ := io.ReadAll(resp.Body)
	fmt.Println(resp.StatusCode)
	if resp.StatusCode != http.StatusAccepted {
		log.Fatalf("%s", answer)
	}
}

func runs(name string) {
	resp, err := http.Get("http://" + address + "/written")
	if err != nil {
		log.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var written []struct {
		Name       string `json:"name"`
		HeadSHA    string `json:"head_sha"`
		Conclusion string `json:"conclusion"`
		Output     struct {
			Title       string `json:"title"`
			Summary     string `json:"summary"`
			Annotations []struct {
				Title string `json:"title"`
			} `json:"annotations"`
		} `json:"output"`
	}
	if err := json.UnmarshalRead(resp.Body, &written); err != nil {
		log.Fatal(err)
	}
	var lines []string
	for _, run := range written {
		if run.HeadSHA != sha(name) {
			continue
		}
		what, found := run.Output.Title, map[string]bool{}
		for _, a := range run.Output.Annotations {
			scanner, _, _ := strings.Cut(a.Title, ":")
			found[scanner] = true
		}
		if len(found) > 0 {
			what = strings.Join(slices.Sorted(maps.Keys(found)), ",")
		}
		lines = append(lines, fmt.Sprintf("%s %s: %s", run.Name, run.Conclusion, what))
		if os.Getenv("FULL") != "" {
			lines = append(lines, run.Output.Title, run.Output.Summary)
		}
	}
	slices.Sort(lines)
	fmt.Println(strings.Join(lines, "; "))
}
