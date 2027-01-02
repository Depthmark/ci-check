// Package checkd runs the one task of a check pod. The programs it starts read
// input that an attacker may have written, as the same user as checkd: it gives
// them no secret, hides its own memory from them, and takes no second task,
// which they could have prepared something for.
package checkd

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json/v2"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/depthmark/ci-check/internal/task"
)

const (
	maxFiles     = 20_000
	maxFileBytes = 50 << 20
	// maxTaskBytes holds that many bytes in base64, and the paths.
	maxTaskBytes = maxFileBytes*4/3 + 16<<20

	maxStdoutBytes = 8 << 20
	maxStderrBytes = 4 << 10
)

// Certificate makes a certificate for this process alone, and returns it in PEM
// too, for the log that publishes it.
func Certificate() (tls.Certificate, []byte, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, nil, fmt.Errorf("making a key: %w", err)
	}
	// Valid from the year 1, so that a late clock does not refuse it.
	template := &x509.Certificate{SerialNumber: big.NewInt(1), DNSNames: []string{task.ServerName}, NotAfter: time.Now().AddDate(1, 0, 0)}
	der, err := x509.CreateCertificate(rand.Reader, template, template, key.Public(), key)
	if err != nil {
		return tls.Certificate{}, nil, fmt.Errorf("making a certificate: %w", err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), nil
}

// Agent answers POST /task once, and 410 ever after.
type Agent struct {
	dir   string
	taken atomic.Bool
}

// New returns an Agent that works in dir, which exists and is empty.
func New(dir string) *Agent { return &Agent{dir: dir} }

func (a *Agent) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || r.URL.Path != task.Path {
		http.NotFound(w, r)
		return
	}
	if a.taken.Swap(true) {
		http.Error(w, "this pod has had its one task", http.StatusGone)
		return
	}
	var t task.Task
	if err := json.UnmarshalRead(http.MaxBytesReader(w, r.Body, maxTaskBytes), &t); err != nil {
		http.Error(w, "reading the task: "+err.Error(), http.StatusBadRequest)
		return
	}
	if err := a.write(t.Files); err != nil {
		http.Error(w, "refusing the files: "+err.Error(), http.StatusUnprocessableEntity)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), time.Duration(t.TimeoutSeconds)*time.Second)
	defer cancel()
	results := make([]task.Result, len(t.Steps))
	for i, step := range t.Steps {
		results[i] = a.run(ctx, step)
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.MarshalWrite(w, results) // the service sees a cut answer, and nobody else is there to tell
}

// write puts the files under src. It checks all of them before the first one,
// so a refused task leaves nothing.
func (a *Agent) write(files map[string][]byte) error {
	if len(files) > maxFiles {
		return fmt.Errorf("%d files, over %d", len(files), maxFiles)
	}
	total := 0
	for name, data := range files {
		if total += len(data); total > maxFileBytes {
			return fmt.Errorf("more than %d bytes", maxFileBytes)
		}
		if !filepath.IsLocal(name) || path.Clean(name) != name || name == "." {
			return fmt.Errorf("%q is not a path below the root", name)
		}
		// A repository's own .git folder tells the git program what to run.
		if strings.EqualFold(name, ".git") || strings.Contains(strings.ToLower("/"+name+"/"), "/.git/") {
			return fmt.Errorf("%q is in a .git folder", name)
		}
	}
	// actionlint looks for the .git folder to find the root of the files.
	for _, dir := range []string{"home", "tmp", "src/.git"} {
		if err := os.MkdirAll(filepath.Join(a.dir, dir), 0o700); err != nil {
			return fmt.Errorf("making %s: %w", dir, err)
		}
	}
	root, err := os.OpenRoot(filepath.Join(a.dir, "src"))
	if err != nil {
		return fmt.Errorf("opening the root: %w", err)
	}
	defer func() { _ = root.Close() }()
	for name, data := range files {
		if err := root.MkdirAll(path.Dir(name), 0o700); err != nil {
			return fmt.Errorf("making the folder of %q: %w", name, err)
		}
		if err := root.WriteFile(name, data, 0o600); err != nil {
			return fmt.Errorf("writing %q: %w", name, err)
		}
	}
	return nil
}

func (a *Agent) run(ctx context.Context, step task.Step) task.Result {
	if ctx.Err() != nil {
		return task.Result{Error: task.Timeout}
	}
	if len(step.Cmd) == 0 {
		return task.Result{Error: "the step names no program"}
	}
	stdout, stderr := &head{}, &tail{}
	cmd := exec.CommandContext(ctx, step.Cmd[0], step.Cmd[1:]...)
	cmd.Dir = filepath.Join(a.dir, "src")
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + filepath.Join(a.dir, "home"),
		"TMPDIR=" + filepath.Join(a.dir, "tmp"),
		"LC_ALL=C.UTF-8",
	}
	for name, value := range step.Env {
		cmd.Env = append(cmd.Env, name+"="+value)
	}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	// The program's children are in its group, and die with it.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	kill := func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.Cancel = kill
	cmd.WaitDelay = time.Second

	start := time.Now()
	err := cmd.Run()
	if cmd.Process != nil {
		_ = kill() // what it left in the background, if anything
	}
	result := task.Result{Stdout: stdout.data, Stderr: *stderr, Millis: time.Since(start).Milliseconds()}
	if s := cmd.ProcessState; s != nil {
		result.CPUMillis = (s.UserTime() + s.SystemTime()).Milliseconds()
		if usage, ok := s.SysUsage().(*syscall.Rusage); ok {
			result.MaxRSSKiB = usage.Maxrss // in KiB on Linux, in bytes on macOS
		}
	}
	var exit *exec.ExitError
	switch {
	case ctx.Err() != nil:
		result.Error = task.Timeout
	case stdout.over:
		result.Error = fmt.Sprintf("it wrote more than %d bytes", maxStdoutBytes)
	case errors.As(err, &exit) && exit.Exited():
		result.ExitCode = exit.ExitCode()
	case err != nil:
		result.Error = err.Error()
	}
	return result
}

// head keeps what is written up to maxStdoutBytes, then refuses, which ends
// the program: a cut report could hide a finding.
type head struct {
	data []byte
	over bool
}

func (h *head) Write(p []byte) (int, error) {
	if len(h.data)+len(p) > maxStdoutBytes {
		h.over = true
		return 0, errors.New("too much output")
	}
	h.data = append(h.data, p...)
	return len(p), nil
}

// tail keeps the last maxStderrBytes written.
type tail []byte

func (t *tail) Write(p []byte) (int, error) {
	*t = append(*t, p...)
	if extra := len(*t) - maxStderrBytes; extra > 0 {
		*t = append((*t)[:0], (*t)[extra:]...)
	}
	return len(p), nil
}
