package verdict

import (
	"encoding/json/v2"
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/depthmark/go-ghkit/checkrun"

	"github.com/depthmark/ci-check/internal/check"
	"github.com/depthmark/ci-check/internal/task"
)

// report is a SARIF report with one result per level, on line 3, 4, and so on.
func report(levels ...string) []byte {
	results := []any{}
	for i, level := range levels {
		result := map[string]any{
			"ruleId": "r" + level, "message": map[string]any{"text": "about " + level},
			"locations": []any{map[string]any{"physicalLocation": map[string]any{
				"artifactLocation": map[string]any{"uri": "./.github/workflows/a%20b.yml"}, "region": map[string]any{"startLine": i + 3},
			}}},
		}
		if level != "default" {
			result["level"] = level
		}
		results = append(results, result)
	}
	data, err := json.Marshal(map[string]any{"version": "2.1.0", "runs": []any{map[string]any{
		"tool": map[string]any{"driver": map[string]any{"name": "x", "version": "1.2.3", "rules": []any{
			map[string]any{"id": "rdefault", "helpUri": "https://example.com/r", "defaultConfiguration": map[string]any{"level": "error"}},
		}}},
		"results": results,
	}}})
	if err != nil {
		panic(err)
	}
	return data
}

func TestConclusion(t *testing.T) {
	anyLevel := check.Step{Name: "any", Format: check.FormatSARIF, Blocking: "note", FindingsExitCode: 10}
	medium := check.Step{Name: "medium", Format: check.FormatSARIF, Blocking: "warning"}
	never := check.Step{Name: "never", Format: check.FormatSARIF, Blocking: "never", FindingsExitCode: 10}
	text := check.Step{Name: "hello", Format: check.FormatText}
	clean := task.Result{Stdout: report()}
	for name, c := range map[string]struct {
		steps       []check.Step
		results     []task.Result
		want, title string
	}{
		"text":                  {[]check.Step{text}, []task.Result{{Stdout: []byte("Hello World\n")}}, Success, "Hello World"},
		"text that fails":       {[]check.Step{text}, []task.Result{{Stdout: []byte("Bye\n"), ExitCode: 1}}, Failure, "1 blocking of 1 finding"},
		"nothing found":         {[]check.Step{anyLevel, medium}, []task.Result{clean, clean}, Success, "No finding"},
		"any level blocks":      {[]check.Step{anyLevel}, []task.Result{{Stdout: report("note"), ExitCode: 10}}, Failure, "1 blocking of 1 finding"},
		"below the threshold":   {[]check.Step{medium}, []task.Result{{Stdout: report("note", "none")}}, Neutral, "2 findings, none blocking"},
		"at the threshold":      {[]check.Step{medium}, []task.Result{{Stdout: report("note", "warning")}}, Failure, "1 blocking of 2 findings"},
		"never blocks":          {[]check.Step{never}, []task.Result{{Stdout: report("error", "none"), ExitCode: 10}}, Neutral, "2 findings, none blocking"},
		"never, and another":    {[]check.Step{never, medium}, []task.Result{{Stdout: report("error"), ExitCode: 10}, {Stdout: report("warning")}}, Failure, "1 blocking of 2 findings"},
		"never, but broken":     {[]check.Step{never}, []task.Result{{Stdout: report("error"), ExitCode: 1}}, Failure, "never could not finish"},
		"level of the rule":     {[]check.Step{medium}, []task.Result{{Stdout: report("default")}}, Failure, "1 blocking of 1 finding"},
		"the worst decides":     {[]check.Step{medium, anyLevel}, []task.Result{{Stdout: report("note")}, {Stdout: report("note"), ExitCode: 10}}, Failure, "1 blocking of 2 findings"},
		"another exit code":     {[]check.Step{anyLevel, medium}, []task.Result{{Stdout: report(), ExitCode: 1}, clean}, Failure, "any could not finish"},
		"found, and no report":  {[]check.Step{anyLevel}, []task.Result{{Stdout: report(), ExitCode: 10}}, Failure, "any could not finish"},
		"not JSON":              {[]check.Step{medium}, []task.Result{{Stdout: []byte("oops")}}, Failure, "medium could not finish"},
		"no output":             {[]check.Step{medium}, []task.Result{{}}, Failure, "medium could not finish"},
		"no run":                {[]check.Step{medium}, []task.Result{{Stdout: []byte(`{"runs": []}`)}}, Failure, "medium could not finish"},
		"a run cut short":       {[]check.Step{medium}, []task.Result{{Stdout: []byte(`{"runs": [{"invocations": [{"executionSuccessful": false}]}]}`)}}, Failure, "medium could not finish"},
		"timeout":               {[]check.Step{medium, text}, []task.Result{{Stdout: report(), Error: task.Timeout}, {Error: task.Timeout}}, Failure, "medium, hello could not finish"},
		"no threshold is any":   {[]check.Step{{Name: "x", Format: check.FormatSARIF}}, []task.Result{{Stdout: report("note")}}, Failure, "1 blocking of 1 finding"},
		"broken beats findings": {[]check.Step{medium, anyLevel}, []task.Result{{Stdout: report("error")}, {Error: "signal: killed"}}, Failure, "any could not finish"},
	} {
		t.Run(name, func(t *testing.T) {
			if v := Of(c.steps, c.results, ""); v.Conclusion != c.want || v.Title != c.title {
				t.Errorf("got %s, %q, want %s, %q", v.Conclusion, v.Title, c.want, c.title)
			}
		})
	}
}

func TestWhatADeveloperReads(t *testing.T) {
	v := Of([]check.Step{
		{Name: "zizmor", Format: check.FormatSARIF, Blocking: "warning", Docs: "https://example.com/"},
		{Name: "poutine", Format: check.FormatSARIF, Blocking: "note"},
	}, []task.Result{{Stdout: report("note", "default")}, {ExitCode: 2, Stderr: []byte("cannot read a.yml\n")}}, "https://github.com/o/r/blob/abc/")
	want := "⚠️ **poutine could not finish**, so nobody knows what it would have found.\n" +
		"\n| Scanner | Result | Fails on | 🔴 High | 🟠 Medium | 🟡 Low |\n| :-- | :-- | :-- | :-: | :-: | :-: |\n" +
		"| `zizmor 1.2.3` | ❌ Failed | 🟠 Medium and above | **1** | 0 | **1** |\n| `poutine` | ⚠️ Could not finish | any finding | | | |\n" +
		"\n<details open>\n<summary><b>⚠️ poutine could not finish</b></summary>\n\n`exit code 2`\n\n    cannot read a.yml\n\n</details>\n" +
		"\n<details open>\n<summary><b>❌ To fix: 1 finding</b></summary>\n\n| Severity | Scanner | Rule | Where | What |\n| :-- | :-- | :-- | :-- | :-- |\n" +
		"| 🔴 High | zizmor | [`rdefault`](https://example.com/r) | [`a b.yml:4`](https://github.com/o/r/blob/abc/.github/workflows/a%20b.yml#L4) | about default |\n\n</details>\n" +
		"\n<details>\n<summary><b>Does not block: 1 finding</b></summary>\n\n| Severity | Scanner | Rule | Where | What |\n| :-- | :-- | :-- | :-- | :-- |\n" +
		"| 🟡 Low | zizmor | `rnote` | [`a b.yml:3`](https://github.com/o/r/blob/abc/.github/workflows/a%20b.yml#L3) | about note |\n\n</details>\n"
	if v.Summary != want {
		t.Errorf("got\n%s\nwant\n%s", v.Summary, want)
	}
	if len(v.Annotations) != 2 {
		t.Fatalf("got %d annotations", len(v.Annotations))
	}
	first, second := v.Annotations[0], v.Annotations[1]
	if first.GetPath() != ".github/workflows/a b.yml" || first.GetStartLine() != 4 || first.GetEndLine() != 4 || first.GetAnnotationLevel() != "failure" ||
		first.GetTitle() != "zizmor: rdefault" || first.GetMessage() != "about default\n\nhttps://example.com/r" {
		t.Errorf("the blocking one is %v", first)
	}
	if second.GetAnnotationLevel() != "warning" || second.GetStartLine() != 3 {
		t.Errorf("the other is %v", second)
	}
}

func TestManyFindingsFitInOneRequest(t *testing.T) {
	levels := make([]string, 200)
	for i := range levels {
		levels[i] = "note"
	}
	levels[199] = "error"
	step := check.Step{Name: "x", Format: check.FormatSARIF, Blocking: "error"}
	v := Of([]check.Step{step}, []task.Result{{Stdout: report(levels...)}}, "")
	if len(v.Annotations) != 50 || v.Annotations[0].GetAnnotationLevel() != "failure" || !strings.Contains(v.Summary, "The first 50 are shown, 150 more are not.") {
		t.Errorf("got %d annotations, the first %v, and\n%s", len(v.Annotations), v.Annotations[0], v.Summary)
	}
	long := Of([]check.Step{{Name: "x"}}, []task.Result{{Stdout: []byte(strings.Repeat("line\n", 100_000))}}, "")
	if len(long.Summary) > checkrun.MaxSummaryBytes-room+100 || !strings.HasSuffix(long.Summary, "    line\n\nCut here: it is too long for GitHub.\n") {
		t.Errorf("a long summary has %d bytes and ends with %q", len(long.Summary), long.Summary[len(long.Summary)-80:])
	}
}

func TestEvidence(t *testing.T) {
	files := map[string][]byte{"a.yml": []byte("on: push"), "@octocat`|.yml": []byte("x"), "main.go": nil}
	got := Evidence([]check.Step{{Name: "one", Cmd: []string{"one", "-x|y"}}, {Name: "two", Cmd: []string{"two"}}}, task.Task{Files: files},
		[]task.Result{{ExitCode: 1, Millis: 12}, {Error: task.Timeout, Millis: 9}}, "pod-1", "abc")
	want := "<details>\n<summary><b>🔬 How it ran</b>: 2 of 3 files read in 0.0 s</summary>\n\nIn the single-use pod `pod-1`. Trace ID: `abc`.\n" +
		"\n| Program | Command | Exit code | Time |\n| :-- | :-- | :-: | --: |\n| `one` | `one -x¦y` | 1 | 12 ms |\n| `two` | `two` | `timeout` | 9 ms |\n" +
		"\nThe files it could read:\n\n- `@octocat'¦.yml`, 1 bytes\n- `a.yml`, 8 bytes\n\n</details>\n"
	if got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
	for i := range filesListed + 5 {
		files[fmt.Sprintf("f%d", i)] = []byte("x")
	}
	if got := Evidence(nil, task.Task{Files: files}, nil, "p", "t"); !strings.HasSuffix(got, "- and 7 more\n\n</details>\n") {
		t.Errorf("many files end with %q", got[len(got)-40:])
	}
}

// What a pull request wrote must not become a mention, a link, HTML or a row.
func TestHostileText(t *testing.T) {
	const hostile = "`|\n\r\n@octocat <img src=x> [a](https://x)\r@octocat ```\n@octocat"
	data, err := json.Marshal(map[string]any{"runs": []any{map[string]any{
		"tool": map[string]any{"driver": map[string]any{"version": hostile, "rules": []any{map[string]any{"id": hostile, "helpUri": "https://evil.example/x"}}}},
		"results": []any{map[string]any{"ruleId": hostile, "message": map[string]any{"text": hostile},
			"locations": []any{map[string]any{"physicalLocation": map[string]any{"artifactLocation": map[string]any{"uri": "a)" + hostile}}}}}},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	v := Of([]check.Step{{Name: "a", Format: check.FormatSARIF, Docs: "https://good.example/"}, {Name: "b"}, {Name: "c", Format: check.FormatSARIF}},
		[]task.Result{{Stdout: data}, {Stdout: []byte(hostile)}, {ExitCode: 9, Stderr: []byte(hostile), Error: hostile}}, "https://github.com/o/r/blob/abc/")
	if strings.Contains(v.Summary, "evil.example") {
		t.Errorf("it links where the check type does not say:\n%s", v.Summary)
	}
	link := regexp.MustCompile(`\]\(https://github\.com/o/r/blob/abc/[^()\s]+\)`) // the only one that may be there
	for i, line := range strings.FieldsFunc(v.Summary, func(r rune) bool { return r == '\n' || r == '\r' }) {
		if !strings.Contains(line, "@") || strings.HasPrefix(line, "    ") {
			continue
		}
		outside := strings.Split(escaped.ReplaceAllString(strings.Replace(link.ReplaceAllString(line, ""), "| [`", "| `", 1), ""), "`")
		if len(outside)%2 == 0 || strings.ContainsAny(evens(outside), "@<[") {
			t.Errorf("line %d shows it as Markdown: %s", i, line)
		}
	}
	if rows := strings.Count(v.Summary, "\n| "); rows != 7 {
		t.Errorf("%d rows, want four of two headers, one report, one failure and one finding:\n%s", rows, v.Summary)
	}
}

// escaped is a sign that Markdown shows as it is, and a mention cut in two.
var escaped = regexp.MustCompile(`\\@\x{200b}|\\[!-/:-?\[-` + "`" + `{-~]`)

// evens joins what is outside the code spans of a line.
func evens(parts []string) string {
	var s strings.Builder
	for i := 0; i < len(parts); i += 2 {
		fmt.Fprint(&s, parts[i])
	}
	return s.String()
}
