package check

import (
	"encoding/json/v2"
	"slices"
	"testing"
)

func TestMandatoryFor(t *testing.T) {
	for name, c := range map[string]struct {
		mandatory, properties string
		want                  string
	}{
		"no rule":                    {`[]`, `{}`, ""},
		"every repository":           {`[{"repos": ["*"]}]`, `{}`, "repos: *"},
		"its name, in any case":      {`[{"repos": ["x", "INFRA-*"]}]`, `{}`, "repos: INFRA-*"},
		"its owner too":              {`[{"repos": ["depthmark/infra-?"]}]`, `{}`, "repos: depthmark/infra-?"},
		"another owner":              {`[{"repos": ["other/*"]}]`, `{}`, ""},
		"part of its name":           {`[{"repos": ["infra"]}]`, `{}`, ""},
		"a property":                 {`[{"customProperties": {"tier": ["high", "Critical"]}}]`, `{"tier": "critical"}`, "tier: critical"},
		"another value":              {`[{"customProperties": {"tier": ["critical"]}}]`, `{"tier": "low"}`, ""},
		"one of several values":      {`[{"customProperties": {"type": ["infra"]}}]`, `{"type": ["app", "infra"]}`, "type: infra"},
		"no value yet":               {`[{"customProperties": {"tier": ["critical"]}}]`, `{"other": "x"}`, "tier: no value yet"},
		"an empty value":             {`[{"customProperties": {"tier": ["critical"]}}]`, `{"tier": ""}`, "tier: no value yet"},
		"a null value":               {`[{"customProperties": {"tier": ["critical"]}}]`, `{"tier": null}`, "tier: no value yet"},
		"an empty list":              {`[{"customProperties": {"type": ["infra"]}}]`, `{"type": []}`, "type: no value yet"},
		"a yes or no":                {`[{"customProperties": {"pci": ["true"]}}]`, `{"pci": true}`, "pci: true"},
		"all that a rule says":       {`[{"repos": ["infra-*"], "customProperties": {"tier": ["critical"], "pci": ["true"]}}]`, `{"tier": "critical", "pci": "true"}`, "repos: infra-*, pci: true, tier: critical"},
		"a part of what a rule says": {`[{"repos": ["infra-*"], "customProperties": {"tier": ["critical"]}}]`, `{"tier": "low"}`, ""},
		"the second rule":            {`[{"repos": ["x"]}, {"customProperties": {"tier": ["low"]}}]`, `{"tier": "low"}`, "tier: low"},
		"a rule that says nothing":   {`[{}]`, `{}`, ""},
	} {
		var mandatory []Rule
		var properties map[string]any
		if err := json.Unmarshal([]byte(c.mandatory), &mandatory); err != nil {
			t.Fatal(name, err)
		}
		if err := json.Unmarshal([]byte(c.properties), &properties); err != nil {
			t.Fatal(name, err)
		}
		if got := (Type{Mandatory: mandatory}).MandatoryFor("Depthmark/infra-a", properties); got != c.want {
			t.Errorf("%s: got %q, want %q", name, got, c.want)
		}
	}
}

func TestOptIns(t *testing.T) {
	if got, err := OptIns(nil); got != nil || err != nil {
		t.Errorf("no file gave %q, %v", got, err)
	}
	for file, want := range map[string][]string{
		"_version: 1\nopt_in: [hello-world, tf]\n": {"hello-world", "tf"},
		"---\n_version: 1\nopt_in:\n  - a # why\n": {"a"},
		"_version: 1\n": nil,
		"{\"_version\": 1, \"opt_in\": [\"json\"]}": {"json"},
	} {
		if got, err := OptIns([]byte(file)); err != nil || !slices.Equal(got, want) {
			t.Errorf("%q gave %q, %v", file, got, err)
		}
	}
	for name, file := range map[string]string{
		"empty":                 "",
		"null":                  "~",
		"no version":            "opt_in: [a]",
		"another version":       "_version: 2\nopt_in: [a]",
		"another key":           "_version: 1\nrequired: [a]",
		"a key twice":           "_version: 1\nopt_in: [a]\nopt_in: [b]",
		"a name and not a list": "_version: 1\nopt_in: a",
		"a second document":     "_version: 1\n---\n_version: 1\nopt_in: [a]",
		"not YAML":              "_version: 1\n\topt_in: [",
	} {
		if got, err := OptIns([]byte(file)); err == nil {
			t.Errorf("%s was read as %q", name, got)
		}
	}
}
