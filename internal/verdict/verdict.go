// Package verdict turns what the steps of a check wrote into one check run. A
// step that could not do its work fails the check, so that nothing passes
// because a program broke.
package verdict

import (
	"cmp"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/depthmark/go-ghkit/checkrun"
	"github.com/google/go-github/v93/github"

	"github.com/depthmark/ci-check/internal/check"
	"github.com/depthmark/ci-check/internal/task"
)

// The conclusions a check run ends with. GitHub lets a neutral one through.
const (
	Success = "success"
	Neutral = "neutral"
	Failure = "failure"
)

// Verdict is a check run's result.
type Verdict struct {
	Conclusion  string
	Title       string
	Summary     string // Markdown
	Text        string // Markdown, shown below the summary
	Annotations []*github.CheckRunAnnotation
	Steps       []Step
}

// Step is what one step came to, for the log.
type Step struct {
	Name, Version      string
	Findings, Blocking int
	Err                error // why it could not do its work
}

type finding struct {
	step, rule, message, help, path string
	level                           string
	line, end                       int
	blocking                        bool
	docs                            string // of its step
}

// shown is how a level of SARIF reads: a color and a word.
var shown = map[string]string{"error": "🔴 High", "warning": "🟠 Medium", "note": "🟡 Low"}

// Of reads the results of steps, which are in the same order. files is the URL
// that the path of a file goes after, or empty for no links.
func Of(steps []check.Step, results []task.Result, files string) Verdict {
	var v Verdict
	var all []finding
	var broken []string
	var table, details strings.Builder
	for i, step := range steps {
		found, version, err := read(step, results[i])
		s := Step{Name: step.Name, Version: version, Findings: len(found), Err: err}
		levels := map[string]int{}
		for _, f := range found {
			levels[f.level]++
			if f.blocking {
				s.Blocking++
			}
		}
		v.Steps, all = append(v.Steps, s), append(all, found...)
		result := "✅ Passed"
		switch {
		case err != nil:
			result, broken = "⚠️ Could not finish", append(broken, step.Name)
			fmt.Fprintf(&details, "\n<details open>\n<summary><b>⚠️ %s could not finish</b></summary>\n\n%s\n%s\n</details>\n",
				step.Name, code(err.Error()), block(results[i].Stderr))
		case step.Format != check.FormatSARIF:
			details.WriteString(block(results[i].Stdout))
			continue
		case s.Blocking > 0:
			result = "❌ Failed"
		}
		failsOn := "any finding"
		switch step.Blocking {
		case "warning":
			failsOn = shown[step.Blocking] + " and above"
		case "error":
			failsOn = shown[step.Blocking]
		case "never":
			failsOn = "no finding, only reports"
		}
		fmt.Fprintf(&table, "| %s | %s | %s |", code(step.Name+" "+version), result, failsOn)
		for _, level := range []string{"error", "warning", "note"} {
			switch n := levels[level]; {
			case err != nil:
				table.WriteString(" |")
			case n > 0:
				fmt.Fprintf(&table, " **%d** |", n)
			default:
				table.WriteString(" 0 |")
			}
		}
		table.WriteString("\n")
	}
	blocking := 0
	for _, s := range v.Steps {
		blocking += s.Blocking
	}
	var lead string
	switch {
	case len(broken) > 0:
		v.Conclusion, v.Title = Failure, strings.Join(broken, ", ")+" could not finish"
		lead = "⚠️ **" + v.Title + "**, so nobody knows what it would have found."
	case blocking > 0:
		v.Conclusion, v.Title = Failure, fmt.Sprintf("%d blocking of %s", blocking, count(len(all)))
		lead = fmt.Sprintf("❌ **%s to fix.**", count(blocking))
	case len(all) > 0:
		v.Conclusion, v.Title = Neutral, count(len(all))+", none blocking"
		lead = "✅ **Nothing has to be fixed.** What was found does not block."
	default:
		v.Conclusion, v.Title, lead = Success, "No finding", "✅ **Nothing found.**"
		if line, _, _ := strings.Cut(string(results[0].Stdout), "\n"); len(steps) == 1 && steps[0].Format != check.FormatSARIF && line != "" {
			v.Title = cut(line, 100) // of a program that only prints
		}
	}
	if table.Len() > 0 {
		v.Summary = lead + "\n\n| Scanner | Result | Fails on | 🔴 High | 🟠 Medium | 🟡 Low |\n| :-- | :-- | :-- | :-: | :-: | :-: |\n" + table.String()
	}
	v.annotate(all, files, &details)
	v.Summary = fit(v.Summary + details.String())
	return v
}

// filesListed is how many files Evidence names.
const filesListed = 100

// Evidence shows what a check pod did, so that a reader need not take a check
// that found nothing at its word. t is the task it got, with the same steps.
func Evidence(steps []check.Step, t task.Task, results []task.Result, pod, traceID string) string {
	var read []string
	for file, data := range t.Files {
		if len(data) > 0 { // the others are only names, see task.Task
			read = append(read, file)
		}
	}
	slices.Sort(read)
	var millis int64
	for _, r := range results {
		millis += r.Millis
	}
	var s strings.Builder
	fmt.Fprintf(&s, "<details>\n<summary><b>🔬 How it ran</b>: %d of %d files read in %.1f s</summary>\n\n", len(read), len(t.Files), float64(millis)/1000)
	fmt.Fprintf(&s, "In the single-use pod %s. Trace ID: %s.\n", code(pod), code(traceID))
	s.WriteString("\n| Program | Command | Exit code | Time |\n| :-- | :-- | :-: | --: |\n")
	for i, step := range steps {
		exit := strconv.Itoa(results[i].ExitCode)
		if results[i].Error != "" {
			exit = code(results[i].Error)
		}
		fmt.Fprintf(&s, "| %s | %s | %s | %d ms |\n", code(step.Name), code(cut(strings.Join(step.Cmd, " "), 120)), exit, results[i].Millis)
	}
	s.WriteString("\nThe files it could read:\n\n")
	for _, file := range read[:min(len(read), filesListed)] {
		fmt.Fprintf(&s, "- %s, %d bytes\n", code(file), len(t.Files[file]))
	}
	if more := len(read) - filesListed; more > 0 {
		fmt.Fprintf(&s, "- and %d more\n", more)
	}
	return fit(s.String()) + "\n</details>\n"
}

// room is what a summary leaves for the line the pipeline ends it with.
const room = 200

// fit cuts a summary at the end of a line: a code span cut in two would show
// what it holds as Markdown.
func fit(summary string) string {
	if limit := checkrun.MaxSummaryBytes - room; len(summary) > limit {
		return summary[:strings.LastIndexByte(summary[:limit], '\n')+1] + "\nCut here: it is too long for GitHub.\n"
	}
	return summary
}

// annotate puts the findings on their lines and in tables, the blocking ones
// first, as far as one request goes. The others are counted.
func (v *Verdict) annotate(all []finding, files string, details *strings.Builder) {
	slices.SortStableFunc(all, func(a, b finding) int {
		if a.blocking != b.blocking {
			if a.blocking {
				return -1
			}
			return 1
		}
		return cmp.Or(strings.Compare(a.path, b.path), a.line-b.line)
	})
	listed := all[:min(len(all), checkrun.AnnotationsPerRequest)]
	first := slices.IndexFunc(listed, func(f finding) bool { return !f.blocking })
	if first < 0 {
		first = len(listed)
	}
	section(details, "details open", "❌ To fix", listed[:first], files)
	section(details, "details", "Does not block", listed[first:], files)
	if left := len(all) - len(listed); left > 0 {
		fmt.Fprintf(details, "\nThe first %d are shown, %d more are not.\n", len(listed), left)
	}
	for _, f := range listed {
		if f.path == "" {
			continue
		}
		level := "warning"
		if f.blocking {
			level = "failure"
		}
		message := f.message
		if f.help != "" {
			message += "\n\n" + f.help
		}
		v.Annotations = append(v.Annotations, &github.CheckRunAnnotation{
			Path: &f.path, StartLine: &f.line, EndLine: &f.end, AnnotationLevel: &level,
			Title:   new(cut(f.step+": "+f.rule, checkrun.MaxAnnotationTitleBytes)),
			Message: new(cut(message, checkrun.MaxAnnotationMessageBytes)),
		})
	}
}

// section writes the table of some findings, under a title that folds it.
func section(s *strings.Builder, tag, title string, found []finding, files string) {
	if len(found) == 0 {
		return
	}
	fmt.Fprintf(s, "\n<%s>\n<summary><b>%s: %s</b></summary>\n\n| Severity | Scanner | Rule | Where | What |\n| :-- | :-- | :-- | :-- | :-- |\n", tag, title, count(len(found)))
	for _, f := range found {
		rule := code(f.rule)
		// A pull request may have written the report, so only the check type says
		// where a link may go.
		if page, ok := strings.CutPrefix(f.help, f.docs); ok && f.docs != "" && helpPage.MatchString(page) {
			rule = "[" + rule + "](" + f.help + ")"
		}
		where := ""
		if f.path != "" {
			where = code(fmt.Sprintf("%s:%d", path.Base(f.path), f.line))
			if files != "" {
				where = fmt.Sprintf("[%s](%s%s#L%d)", where, files, inLink.Replace((&url.URL{Path: f.path}).EscapedPath()), f.line)
			}
		}
		fmt.Fprintf(s, "| %s | %s | %s | %s | %s |\n", shown[f.level], f.step, rule, where, plain(cut(f.message, 300)))
	}
	s.WriteString("\n</details>\n")
}

// helpPage is the end of a link to a rule's help.
var helpPage = regexp.MustCompile(`^[A-Za-z0-9_/#-]+$`)

// inLink escapes what would end the link that a path is put in.
var inLink = strings.NewReplacer("(", "%28", ")", "%29")

// read returns the findings of one step and the version of its program, or why
// there is no telling.
func read(step check.Step, r task.Result) ([]finding, string, error) {
	if r.Error != "" {
		return nil, "", errors.New(r.Error)
	}
	if step.Format != check.FormatSARIF {
		if r.ExitCode == 0 {
			return nil, "", nil
		}
		return []finding{{step: step.Name, rule: "exit code", message: strconv.Itoa(r.ExitCode), level: "error", blocking: true}}, "", nil
	}
	if r.ExitCode != 0 && r.ExitCode != step.FindingsExitCode {
		return nil, "", fmt.Errorf("exit code %d", r.ExitCode)
	}
	found, version, err := parse(step, r.Stdout)
	if err == nil && r.ExitCode != 0 && len(found) == 0 {
		err = fmt.Errorf("exit code %d says it found something, and its report is empty", r.ExitCode)
	}
	return found, version, err
}

// sarif is what is read of a SARIF 2.1.0 report.
type sarif struct {
	Runs []struct {
		Tool struct {
			Driver struct {
				Version         string `json:"version"`
				SemanticVersion string `json:"semanticVersion"`
				Rules           []struct {
					ID                   string `json:"id"`
					HelpURI              string `json:"helpUri"`
					DefaultConfiguration struct {
						Level string `json:"level"`
					} `json:"defaultConfiguration"`
				} `json:"rules"`
			} `json:"driver"`
		} `json:"tool"`
		Invocations []struct {
			ExecutionSuccessful *bool `json:"executionSuccessful"`
		} `json:"invocations"`
		Results []struct {
			RuleID  string `json:"ruleId"`
			Level   string `json:"level"`
			Message struct {
				Text string `json:"text"`
			} `json:"message"`
			Locations []struct {
				PhysicalLocation struct {
					ArtifactLocation struct {
						URI string `json:"uri"`
					} `json:"artifactLocation"`
					Region struct {
						StartLine int `json:"startLine"`
						EndLine   int `json:"endLine"`
					} `json:"region"`
				} `json:"physicalLocation"`
			} `json:"locations"`
		} `json:"results"`
	} `json:"runs"`
}

func parse(step check.Step, report []byte) ([]finding, string, error) {
	var s sarif
	if err := json.Unmarshal(report, &s); err != nil {
		return nil, "", fmt.Errorf("its report cannot be read: %w", err)
	}
	if len(s.Runs) == 0 {
		return nil, "", errors.New("its report holds no run")
	}
	var found []finding
	for _, run := range s.Runs {
		for _, i := range run.Invocations {
			if i.ExecutionSuccessful != nil && !*i.ExecutionSuccessful {
				return nil, "", errors.New("its report says it did not finish")
			}
		}
		for _, r := range run.Results {
			f := finding{step: step.Name, docs: step.Docs, line: 1}
			f.rule = strings.TrimPrefix(r.RuleID, step.Name+"/") // zizmor's start with it
			level := "warning"                                   // as SARIF has it when nothing says otherwise
			for _, rule := range run.Tool.Driver.Rules {
				if rule.ID == r.RuleID {
					f.help, level = rule.HelpURI, cmp.Or(rule.DefaultConfiguration.Level, level)
					break
				}
			}
			level = cmp.Or(r.Level, level)
			f.level = "note" // SARIF also has "none"
			if slices.Contains(check.Levels, level) {
				f.level = level
			}
			// plumber's messages start with a link to the rule, shown on its own.
			f.message = strings.TrimPrefix(r.Message.Text, fmt.Sprintf("[%s](%s): ", r.RuleID, f.help))
			f.blocking = step.Blocking != "never" && slices.Index(check.Levels, level) >= slices.Index(check.Levels, step.Blocking)
			if len(r.Locations) > 0 {
				at := r.Locations[0].PhysicalLocation
				f.path = strings.TrimPrefix(at.ArtifactLocation.URI, "./")
				if name, err := url.PathUnescape(f.path); err == nil {
					f.path = name
				}
				f.line = max(1, at.Region.StartLine)
				f.end = at.Region.EndLine
			}
			f.end = max(f.line, f.end)
			found = append(found, f)
		}
	}
	driver := s.Runs[0].Tool.Driver
	return found, cmp.Or(driver.SemanticVersion, driver.Version), nil
}

func count(n int) string {
	if n == 1 {
		return "1 finding"
	}
	return fmt.Sprintf("%d findings", n)
}

// unquote keeps a text inside the code span or the table cell it is put in.
var unquote = strings.NewReplacer("`", "'", "|", "¦", "\n", " ", "\r", " ")

// code shows a text that a pull request may have written: in a code span,
// GitHub reads no link, no HTML and no @name.
func code(s string) string {
	if s = strings.TrimSpace(unquote.Replace(s)); s == "" {
		return ""
	}
	return "`" + s + "`"
}

// plain shows such a text as words, in one line. Every sign is escaped, so none
// is Markdown or HTML or makes a link, and a space without width ends a mention.
func plain(s string) string {
	var out strings.Builder
	for _, r := range strings.Join(strings.Fields(strings.ToValidUTF8(s, "?")), " ") {
		if r < 0x80 && unicode.In(r, unicode.Punct, unicode.Symbol) {
			out.WriteByte('\\')
		}
		out.WriteRune(r)
		if r == '@' {
			out.WriteRune('\u200b')
		}
	}
	return out.String()
}

// newline is each way to end a line in Markdown, the next one indented.
var newline = strings.NewReplacer("\r\n", "\n    ", "\r", "\n    ", "\n", "\n    ")

// block does the same for several lines, which nothing in them can end.
func block(data []byte) string {
	text := strings.TrimSpace(strings.ToValidUTF8(string(data), "?"))
	if text == "" {
		return ""
	}
	return "\n    " + newline.Replace(text) + "\n"
}

func cut(s string, limit int) string {
	s, _, _ = checkrun.Cut(s, limit, "...") // it only refuses a note over the limit
	return s
}
