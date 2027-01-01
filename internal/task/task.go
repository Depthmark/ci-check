// Package task is what the checks service sends to checkd and gets back. Both
// are built from it, so the two cannot drift.
package task

import (
	"crypto/sha256"
	"encoding/hex"
)

// Path is where checkd takes its one task.
const Path = "/task"

// Task is the one task of a check pod.
type Task struct {
	// Files are the commit's files, by path. A file no step reads comes
	// empty, for the tools that ask whether it exists.
	Files map[string][]byte `json:"files"`

	// Steps run one after the other, each whatever the one before returned.
	Steps []Step `json:"steps"`

	// TimeoutSeconds is the time all the steps have together.
	TimeoutSeconds int `json:"timeoutSeconds"`
}

// Step is one program, run at the root of the files.
type Step struct {
	Cmd []string `json:"cmd"`

	// Env is added to PATH, HOME, TMPDIR and LC_ALL, all a program gets.
	Env map[string]string `json:"env"`
}

// Timeout is the Error of a step that ran out of time.
const Timeout = "timeout"

// Result is how a step ended. It comes from a pod that read an attacker's
// input, so nothing in it is trusted.
type Result struct {
	ExitCode int    `json:"exitCode"`
	Stdout   []byte `json:"stdout"`
	Stderr   []byte `json:"stderr"` // its end
	Millis   int64  `json:"millis"`

	// CPUMillis is the CPU time of the program and its children, and MaxRSSKiB
	// the most memory that one of them held. Both are 0 when it did not start.
	// shortcut: Linux counts what checkd held at the start, about 40 MiB, so a
	// smaller program shows that; read the pod's cgroup if small ones matter.
	CPUMillis int64 `json:"cpuMillis"`
	MaxRSSKiB int64 `json:"maxRssKiB"`

	// Error says why ExitCode means nothing: Timeout, or a program that did
	// not start, was killed or wrote too much.
	Error string `json:"error"`
}

// Fingerprint names a certificate in DER. checkd writes that of its own as the
// first line of its log, where only the Kubernetes API can give it, and the
// checks service talks to no other.
func Fingerprint(der []byte) string {
	sum := sha256.Sum256(der)
	return "sha256:" + hex.EncodeToString(sum[:])
}
