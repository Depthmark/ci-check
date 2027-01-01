package deploy

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestLicenses(t *testing.T) {
	for name, tc := range map[string]struct{ file, text, want string }{
		"open source":            {"LICENSE", "MIT License", ""},
		"only named":             {"Cargo.toml", "license = \"MIT\"", ""},
		"none":                   {"README.md", "MIT License", "tool comes with no licence"},
		"limits a service":       {"LICENSE.md", "Elastic License 2.0", "limit offering it as a service"},
		"named, and limits one":  {"Cargo.toml", "license = \"BUSL-1.1\"", "limit offering it as a service"},
		"the GPL names the AGPL": {"COPYING", "13. Use with the GNU Affero General Public License.", ""},
	} {
		t.Run(name, func(t *testing.T) {
			from, out := t.TempDir(), t.TempDir()
			if err := os.Mkdir(filepath.Join(from, "tool"), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(from, "tool", tc.file), []byte(tc.text+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			message, err := exec.Command("sh", "licenses.sh", out, from).CombinedOutput()
			if (err != nil) != (tc.want != "") || !strings.Contains(string(message), tc.want) {
				t.Errorf("got %v: %s", err, message)
			}
			if _, err := os.Stat(filepath.Join(out, "tool", tc.file)); tc.want == "" && err != nil {
				t.Error(err)
			}
		})
	}
}

// What is linked into a binary counts, and so does not being able to tell.
func TestLicensesOfABinary(t *testing.T) {
	service := filepath.Join(t.TempDir(), "checks-service")
	if out, err := exec.Command("go", "build", "-o", service, "../cmd/checks-service").CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	out := t.TempDir()
	if message, err := exec.Command("sh", "licenses.sh", out, service).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, message)
	}
	for _, want := range []string{"go/golang.org/x/*/LICENSE", "github.com/depthmark/go-ghkit@v*/LICENSE", "github.com/google/go-github/v*@v*/LICENSE"} {
		if found, _ := filepath.Glob(filepath.Join(out, want)); len(found) == 0 {
			t.Errorf("no %s", want)
		}
	}

	offline := exec.Command("sh", "licenses.sh", t.TempDir(), service)
	offline.Env = append(os.Environ(), "GOPROXY=off", "GOMODCACHE="+t.TempDir())
	if message, err := offline.CombinedOutput(); err == nil || !strings.Contains(string(message), "could not be read") {
		t.Errorf("a module that cannot be downloaded: got %v: %s", err, message)
	}
	if message, err := exec.Command("sh", "licenses.sh", t.TempDir(), "licenses.sh").CombinedOutput(); err == nil {
		t.Errorf("a file that is not a Go binary: passed: %s", message)
	}
}
