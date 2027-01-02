package checkd

import (
	"bytes"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/depthmark/ci-check/internal/task"
)

func post(t *testing.T, a http.Handler, body any) (int, string, []task.Result) {
	t.Helper()
	data, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	a.ServeHTTP(w, httptest.NewRequest(http.MethodPost, task.Path, bytes.NewReader(data)))
	var results []task.Result
	if w.Code == http.StatusOK {
		if err := json.Unmarshal(w.Body.Bytes(), &results); err != nil {
			t.Fatal(err)
		}
	}
	return w.Code, w.Body.String(), results
}

func sh(script string) task.Step { return task.Step{Cmd: []string{"sh", "-c", script}} }

func TestAStepSeesItsFilesAndNothingElse(t *testing.T) {
	t.Setenv("CHECKD_SECRET", "x")
	dir := t.TempDir()
	step := sh("cat .github/workflows/ci.yml; test -e empty && ls -d .git; env | grep -v '^PWD=\\|^SHLVL=\\|^_=' | sort; echo oops >&2; exit 3")
	step.Env = map[string]string{"CHECK_REPOSITORY": "o/r"}
	code, body, results := post(t, New(dir), task.Task{
		Files:          map[string][]byte{".github/workflows/ci.yml": []byte("on: push\n"), "empty": nil},
		Steps:          []task.Step{step, sh("echo next"), {Cmd: []string{"no-such-program"}}, {}},
		TimeoutSeconds: 10,
	})
	if code != http.StatusOK || len(results) != 4 {
		t.Fatalf("got %d %s", code, body)
	}
	want := "on: push\n.git\nCHECK_REPOSITORY=o/r\nHOME=" + dir + "/home\nLC_ALL=C.UTF-8\nPATH=" + os.Getenv("PATH") + "\nTMPDIR=" + dir + "/tmp\n"
	if got := results[0]; string(got.Stdout) != want || string(got.Stderr) != "oops\n" || got.ExitCode != 3 || got.Error != "" {
		t.Errorf("got %q, %q, exit %d, error %q, want %q", got.Stdout, got.Stderr, got.ExitCode, got.Error, want)
	}
	if got := string(results[1].Stdout); got != "next\n" {
		t.Errorf("the step after a failed one gave %q", got)
	}
	if results[2].Error == "" || results[3].Error == "" {
		t.Errorf("a step that cannot start gave no error: %+v", results[2:])
	}
}

func TestAStepTellsWhatItsProcessesUsed(t *testing.T) {
	_, _, results := post(t, New(t.TempDir()), task.Task{TimeoutSeconds: 20, Steps: []task.Step{
		sh("(i=0; while [ $i -lt 100000 ]; do i=$((i+1)); done); echo done"), {Cmd: []string{"no-such-program"}},
	}})
	if got := results[0]; got.CPUMillis < 10 || got.MaxRSSKiB < 100 {
		t.Errorf("a child kept a CPU busy, and got %d ms and %d KiB", got.CPUMillis, got.MaxRSSKiB)
	}
	if got := results[1]; got.CPUMillis != 0 || got.MaxRSSKiB != 0 {
		t.Errorf("a program that did not start used %d ms and %d KiB", got.CPUMillis, got.MaxRSSKiB)
	}
}

func TestASecondTaskIsRefused(t *testing.T) {
	dir := t.TempDir()
	srv := httptest.NewServer(New(dir))
	defer srv.Close()
	send := func(body string) int {
		resp, err := http.Post(srv.URL+task.Path, "application/json", strings.NewReader(body))
		if err != nil {
			t.Error(err)
			return 0
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	first := make(chan int)
	go func() {
		first <- send(`{"timeoutSeconds": 10, "steps": [{"cmd": ["sh", "-c", "touch ../started; until [ -e ../end ]; do sleep 0.01; done"]}]}`)
	}()
	for _, err := os.Stat(filepath.Join(dir, "started")); err != nil; _, err = os.Stat(filepath.Join(dir, "started")) {
		time.Sleep(time.Millisecond)
	}
	if code := send(`{}`); code != http.StatusGone {
		t.Errorf("while the first runs: %d", code)
	}
	if err := os.WriteFile(filepath.Join(dir, "end"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if code := <-first; code != http.StatusOK {
		t.Errorf("the first: %d", code)
	}
	if code := send(`{}`); code != http.StatusGone {
		t.Errorf("after it ended: %d", code)
	}
}

func TestUnsafeFilesRunNothing(t *testing.T) {
	many := map[string][]byte{}
	for i := range maxFiles + 1 {
		many[fmt.Sprint(i)] = nil
	}
	for name, files := range map[string]map[string][]byte{
		"parent":        {"a/../../x": nil},
		"absolute":      {"/etc/x": nil},
		"not clean":     {"a//b": nil},
		"the root":      {".": nil},
		"no name":       {"": nil},
		"git folder":    {".git/config": nil},
		"nested git":    {"a/.GIT/hooks/x": nil},
		"git file":      {".git": nil},
		"too many":      many,
		"too large":     {"a": make([]byte, maxFileBytes/2), "b": make([]byte, maxFileBytes/2+1)},
		"file as a dir": {"a": nil, "a/b": nil},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			code, body, _ := post(t, New(dir), task.Task{Files: files, Steps: []task.Step{sh("touch ../ran")}, TimeoutSeconds: 10})
			if code != http.StatusUnprocessableEntity {
				t.Errorf("got %d %s", code, body)
			}
			if _, err := os.Stat(filepath.Join(dir, "ran")); err == nil {
				t.Error("the step ran")
			}
		})
	}
}

func TestATimeoutKillsEveryProcessOfTheStep(t *testing.T) {
	dir := t.TempDir()
	start := time.Now()
	_, _, results := post(t, New(dir), task.Task{TimeoutSeconds: 1, Steps: []task.Step{
		sh("(sleep 3; touch ../alive) & echo begun; sleep 30"), sh("echo late"),
	}})
	if took := time.Since(start); took > 3*time.Second {
		t.Errorf("it took %s", took)
	}
	if string(results[0].Stdout) != "begun\n" || results[0].Error != task.Timeout || results[1].Error != task.Timeout || len(results[1].Stdout) > 0 {
		t.Errorf("got %+v", results)
	}
	time.Sleep(time.Until(start.Add(3500 * time.Millisecond)))
	if _, err := os.Stat(filepath.Join(dir, "alive")); err == nil {
		t.Error("a child outlived the step")
	}
}

func TestAStepThatEndsBadlyHasNoExitCode(t *testing.T) {
	_, _, results := post(t, New(t.TempDir()), task.Task{TimeoutSeconds: 20, Steps: []task.Step{
		sh("yes | head -c 9000000"), sh("kill -9 $$"), sh("printf '%05000d' 7 >&2"),
	}})
	if got := results[0]; !strings.Contains(got.Error, "wrote more than") {
		t.Errorf("too much output gave %q", got.Error)
	}
	if got := results[1]; got.Error != "signal: killed" {
		t.Errorf("a killed program gave %q", got.Error)
	}
	if got := results[2]; len(got.Stderr) != maxStderrBytes || !slices.Equal(got.Stderr[maxStderrBytes-2:], []byte("07")) {
		t.Errorf("kept %d bytes of the errors, ending with %q", len(got.Stderr), got.Stderr[max(0, len(got.Stderr)-2):])
	}
}
