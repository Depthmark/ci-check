package verdict

import (
	"fmt"
	"strings"

	"github.com/depthmark/ci-check/internal/check"
)

// Result is how one required check ended. Rule is the one of the platform that
// requires it, or empty when the repository asked for it.
type Result struct{ Check, Rule, Conclusion string }

// Required sums up the required checks of a commit in one more, the only one
// that a ruleset has to ask for. The repository may ask for those that are
// optional. A problem is why the required ones are not all known, and fails it.
func Required(results []Result, optional []string, problem string) Verdict {
	v := Verdict{Conclusion: Success, Title: fmt.Sprintf("%d of %d required checks passed", len(results), len(results))}
	failed := 0
	var table strings.Builder
	for _, r := range results {
		by := code(check.OptInFile)
		if r.Rule != "" {
			by = "the platform, " + code(r.Rule)
		}
		if r.Conclusion == Failure {
			failed++
		}
		result := map[string]string{Success: "✅ Passed", Neutral: "✅ Passed, with findings", Failure: "❌ Failed"}[r.Conclusion]
		fmt.Fprintf(&table, "| %s | %s | %s |\n", code(r.Check), result, by)
	}
	switch {
	case problem != "":
		v.Conclusion, v.Title = Failure, "The required checks are not all known"
		v.Summary = v.Title + ":\n" + block([]byte(problem)) + "\n"
	case failed > 0:
		v.Conclusion, v.Title = Failure, fmt.Sprintf("%d of %d required checks failed", failed, len(results))
	case len(results) == 0:
		v.Title = "No check is required here"
		v.Summary = v.Title + ".\n\n"
	}
	if len(results) > 0 {
		v.Summary += "| Check | Result | Required by |\n| --- | --- | --- |\n" + table.String()
	}
	if len(optional) > 0 {
		names := make([]string, len(optional))
		for i, name := range optional {
			names[i] = code(name)
		}
		v.Summary += fmt.Sprintf("\nThis repository can require more, as `opt_in` in %s: %s.\n", code(check.OptInFile), strings.Join(names, ", "))
	}
	return v
}
