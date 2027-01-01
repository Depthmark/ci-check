package check

import "testing"

func TestMatcher(t *testing.T) {
	for _, c := range []struct {
		pattern   string
		yes, none []string
	}{
		{"action.yml", []string{"action.yml", ".github/actions/a/action.yml"}, []string{"xaction.yml", "actionxyml", "action.yml/x"}},
		{".github/zizmor.yml", []string{".github/zizmor.yml"}, []string{"x/.github/zizmor.yml", "zizmor.yml"}},
		{".github/workflows/", []string{".github/workflows/ci.yml", ".github/workflows/sub/ci.yml"}, []string{"x/.github/workflows/ci.yml", ".github/workflows"}},
		{"*.tf", []string{"main.tf", "infra/prod/main.tf"}, []string{"main.tfvars", "main.tf/x"}},
		{"infra/*.tf", []string{"infra/main.tf"}, []string{"infra/prod/main.tf", "main.tf"}},
		{"**/templates/**", []string{"templates/a.yaml", "deploy/helm/x/templates/sub/a.yaml"}, []string{"templates", "mytemplates/a.yaml"}},
		{"v?.txt", []string{"v1.txt", "é/v2.txt"}, []string{"v.txt", "v10.txt"}},
		{"[id].tsx", []string{"app/[id].tsx"}, []string{"app/i.tsx"}},
		{"a|b", []string{"a|b"}, []string{"a", "b"}},
	} {
		match := Matcher([]string{"never", c.pattern})
		for _, file := range c.yes {
			if !match(file) {
				t.Errorf("%q does not match %q", c.pattern, file)
			}
		}
		for _, file := range c.none {
			if match(file) {
				t.Errorf("%q matches %q", c.pattern, file)
			}
		}
	}
	if Matcher(nil)("a") {
		t.Error("no pattern matches a file")
	}
}
