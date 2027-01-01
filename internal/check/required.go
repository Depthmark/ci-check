package check

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"
)

// Rule is a set of repositories: those that fit all it says. Case does not
// count, because a rule that misses a repository says nothing.
type Rule struct {
	// Repos are patterns, as those of files, of a name or of an owner and a
	// name.
	Repos []string `json:"repos"`

	// CustomProperties are the values that fit, by property. A repository
	// without a value fits too: nobody has said yet that it can do without.
	CustomProperties map[string][]string `json:"customProperties"`
}

// MandatoryFor returns which rule says that a repository cannot do without the
// check, or nothing when none does. The properties are as GitHub sends them.
func (t Type) MandatoryFor(repo string, properties map[string]any) string {
	for _, r := range t.Mandatory {
		if why := r.fits(repo, properties); why != "" {
			return why
		}
	}
	return ""
}

func (r Rule) fits(repo string, properties map[string]any) string {
	var why []string
	if len(r.Repos) > 0 {
		i := slices.IndexFunc(r.Repos, func(p string) bool {
			return Matcher([]string{strings.ToLower(p)})(strings.ToLower(repo))
		})
		if i < 0 {
			return ""
		}
		why = append(why, "repos: "+r.Repos[i])
	}
	for _, name := range slices.Sorted(maps.Keys(r.CustomProperties)) {
		has := values(properties[name])
		i := slices.IndexFunc(has, func(v string) bool {
			return slices.ContainsFunc(r.CustomProperties[name], func(want string) bool { return strings.EqualFold(want, v) })
		})
		switch {
		case len(has) == 0:
			why = append(why, name+": no value yet")
		case i < 0:
			return ""
		default:
			why = append(why, name+": "+has[i])
		}
	}
	return strings.Join(why, ", ")
}

// values returns those of one custom property, which GitHub sends as a text or
// as a list of them.
func values(property any) []string {
	list, ok := property.([]any)
	if !ok {
		list = []any{property}
	}
	var all []string
	for _, v := range list {
		if v != nil && v != "" {
			all = append(all, fmt.Sprint(v))
		}
	}
	return all
}

// OptInFile is where a repository names the checks that it requires on top of
// the mandatory ones.
const OptInFile = ".github/checks.yml"

type optIns struct {
	Version int      `yaml:"_version"`
	OptIn   []string `yaml:"opt_in"`
}

// OptIns returns the names in an OptInFile, or none when file is nil. It is
// strict: a typo must not leave a check out.
func OptIns(file []byte) ([]string, error) {
	if file == nil {
		return nil, nil
	}
	var asked optIns
	d := yaml.NewDecoder(bytes.NewReader(file))
	d.KnownFields(true)
	if err := d.Decode(&asked); err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	if asked.Version != 1 {
		return nil, fmt.Errorf("_version must be 1 (got %d)", asked.Version)
	}
	if err := d.Decode(new(yaml.Node)); !errors.Is(err, io.EOF) {
		return nil, errors.New("it must hold one YAML document")
	}
	return asked.OptIn, nil
}
