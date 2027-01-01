// Package check is what a CheckType says of one check: the files it reads, the
// programs it runs on them, and which of their findings fail a pull request. It
// also says which repositories require it.
package check

import (
	"regexp"
	"strings"
)

// Type is the spec of a CheckType, as far as the checks service reads it. The
// API server has already checked it against the schema in the chart's
// crds/crds.yaml.
type Type struct {
	// ReportsIn is the name of its check run on a pull request.
	ReportsIn string `json:"reportsIn"`

	// Mandatory are the repositories that cannot do without it. One rule that
	// fits is enough.
	Mandatory []Rule `json:"mandatory"`
	Inputs    Inputs `json:"inputs"`
	Steps     []Step `json:"steps"`
}

// Inputs are the files whose content the steps get. The others are there too,
// but empty.
type Inputs struct {
	// Include are the files that the check is about: without any of them, there
	// is nothing to check.
	Include []string `json:"include"`

	// IgnoreFiles are read from the default branch when the head is a fork's:
	// a fork must not hide its own findings.
	IgnoreFiles []string `json:"ignoreFiles"`
}

// Step is one program and how to read what it writes.
type Step struct {
	Name string            `json:"name"`
	Cmd  []string          `json:"cmd"`
	Env  map[string]string `json:"env"`

	// When skips the step on a commit that has none of these files.
	When []string `json:"when"`

	// Format is FormatText or FormatSARIF.
	Format string `json:"format"`

	// FindingsExitCode is how a program that found something exits, when that
	// is not 0. Any other code means it could not do its work.
	FindingsExitCode int `json:"findingsExitCode"`

	// Blocking is the lowest level of SARIF that fails the check, or "never" when
	// findings are only shown.
	Blocking string `json:"blocking"`

	// Docs is the URL that the help pages of its rules start with. No other
	// link in its report is shown.
	Docs string `json:"docs"`
}

const (
	// FormatText is a program whose output is shown, and whose exit code
	// alone says if it passed.
	FormatText = "text"
	// FormatSARIF is one that writes a SARIF 2.1.0 report.
	FormatSARIF = "sarif"
)

// Levels are those of SARIF, from the least serious.
var Levels = []string{"note", "warning", "error"}

// wildcards turns those of a quoted pattern into a regular expression.
var wildcards = strings.NewReplacer(`\*\*/`, `(.*/)?`, `\*\*`, `.*`, `\*`, `[^/]*`, `\?`, `[^/]`)

// Matcher returns whether one of patterns names a file. `*` is any text without
// a slash, `**` any text, and `?` one character but a slash. A pattern without a
// slash is every file of that name, and one that ends with a slash all the files
// of that folder.
func Matcher(patterns []string) func(file string) bool {
	all := make([]string, len(patterns))
	for i, p := range patterns {
		switch {
		case !strings.Contains(p, "/"):
			p = "**/" + p
		case strings.HasSuffix(p, "/"):
			p += "**"
		}
		all[i] = wildcards.Replace(regexp.QuoteMeta(p))
	}
	return regexp.MustCompile(`(?s)^(` + strings.Join(all, "|") + `)$`).MatchString
}
