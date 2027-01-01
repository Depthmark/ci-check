package verdict

import (
	"strings"
	"testing"
)

func TestRequired(t *testing.T) {
	scan, hello := Result{"d/scan", "repos: *", Success}, Result{"d/hello", "", Neutral}
	failed := Result{"d/scan", "tier: critical", Failure}
	for name, c := range map[string]struct {
		results           []Result
		optional          []string
		problem           string
		conclusion, title string
		in                []string
	}{
		"all pass": {[]Result{scan, hello}, nil, "", Success, "2 of 2 required checks passed",
			[]string{"| `d/scan` | ✅ Passed | the platform, `repos: *` |", "| `d/hello` | ✅ Passed, with findings | `.github/checks.yml` |"}},
		"one fails": {[]Result{failed, hello}, []string{"tf", "x"}, "", Failure, "1 of 2 required checks failed",
			[]string{"| `d/scan` | ❌ Failed | the platform, `tier: critical` |", "`opt_in` in `.github/checks.yml`: `tf`, `x`."}},
		"none": {nil, []string{"tf"}, "", Success, "No check is required here", []string{"No check is required here.", "`tf`"}},
		"not all known": {[]Result{scan}, nil, "it asks for <b>`x`\n@me", Failure, "The required checks are not all known",
			[]string{"\n    it asks for <b>`x`\n    @me\n", "| `d/scan` | ✅ Passed |"}},
	} {
		v := Required(c.results, c.optional, c.problem)
		if v.Conclusion != c.conclusion || v.Title != c.title {
			t.Errorf("%s: got %s, %q", name, v.Conclusion, v.Title)
		}
		for _, want := range c.in {
			if !strings.Contains(v.Summary, want) {
				t.Errorf("%s: %q is not in\n%s", name, want, v.Summary)
			}
		}
	}
}
