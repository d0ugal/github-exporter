package config

import (
	"slices"
	"testing"
)

// "a, b" is a natural way to write a list, and a space at the start of a name
// makes every request for it fail.
func TestLoadConfig_TrimsEnvironmentLists(t *testing.T) {
	t.Setenv("GITHUB_EXPORTER_GITHUB_TOKEN", "token")
	t.Setenv("GITHUB_EXPORTER_GITHUB_ORGS", "one, two")
	t.Setenv("GITHUB_EXPORTER_GITHUB_REPOS", "o/one, o/two,")
	t.Setenv("GITHUB_EXPORTER_GITHUB_BRANCHES", "main, develop")
	t.Setenv("GITHUB_EXPORTER_GITHUB_WORKFLOWS", "CI, Deploy")

	cfg, err := LoadConfig("")
	if err != nil {
		t.Fatal(err)
	}

	for _, list := range []struct {
		name      string
		got, want []string
	}{
		{"orgs", cfg.GitHub.Orgs, []string{"one", "two"}},
		{"repos", cfg.GitHub.Repos, []string{"o/one", "o/two"}},
		{"branches", cfg.GitHub.Branches, []string{"main", "develop"}},
		{"workflows", cfg.GitHub.Workflows, []string{"CI", "Deploy"}},
	} {
		if !slices.Equal(list.got, list.want) {
			t.Errorf("%s = %q, want %q", list.name, list.got, list.want)
		}
	}
}
