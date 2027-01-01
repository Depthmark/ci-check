package checkd

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// What a program that checkd starts can read of checkd, as the same user. The
// child is this test again, and each line it prints is one thing it could read.
func TestHideKeepsAChildOut(t *testing.T) {
	if parent := os.Getenv("CHECKD_TEST_PARENT"); parent != "" {
		for _, what := range []string{"environ", "mem", "maps", "fd/0", "cwd"} {
			name := "/proc/" + parent + "/" + what
			if f, err := os.Open(name); err == nil {
				_ = f.Close()
				fmt.Println("read", what)
			}
		}
		return
	}
	if os.Getuid() == 0 {
		t.Skip("root reads every process")
	}
	child := func() string {
		cmd := exec.Command(os.Args[0], "-test.run=^TestHideKeepsAChildOut$")
		cmd.Env = append(os.Environ(), fmt.Sprint("CHECKD_TEST_PARENT=", os.Getpid()))
		out, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		return string(out)
	}
	if got := strings.Count(child(), "read "); got != 5 {
		t.Fatalf("before Hide, a child read %d of 5: this test proves nothing", got)
	}
	if err := Hide(); err != nil {
		t.Fatal(err)
	}
	if got := child(); strings.Contains(got, "read ") {
		t.Errorf("after Hide, a child still got:\n%s", got)
	}
}
