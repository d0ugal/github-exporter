package collectors

import (
	"context"
	"fmt"
	"net/http"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

// A repository that is gone, or whose labels changed, must not leave its old
// series behind, whichever way it was found.
func TestStaleRepositorySeries(t *testing.T) {
	var list, single string

	mux := http.NewServeMux()
	serveList := func(w http.ResponseWriter, _ *http.Request) { _, _ = fmt.Fprint(w, list) }
	mux.HandleFunc("/orgs/o", func(w http.ResponseWriter, _ *http.Request) { _, _ = fmt.Fprint(w, `{"login":"o"}`) })
	mux.HandleFunc("/orgs/o/repos", serveList)
	mux.HandleFunc("/user/repos", serveList)
	mux.HandleFunc("/repos/o/one", func(w http.ResponseWriter, r *http.Request) {
		if single == "" {
			http.NotFound(w, r)
			return
		}

		_, _ = fmt.Fprint(w, single)
	})
	mux.HandleFunc("/repos/", func(w http.ResponseWriter, _ *http.Request) { _, _ = fmt.Fprint(w, `[]`) })

	repo := func(name, language string, private bool) string {
		return fmt.Sprintf(`{"name":%q,"owner":{"login":"o"},"language":%q,"private":%t,"stargazers_count":1}`, name, language, private)
	}

	for name, tc := range map[string]struct {
		orgs, repos []string
	}{
		"organization": {orgs: []string{"o"}},
		"wildcard":     {repos: []string{"*"}},
		"named":        {repos: []string{"o/one"}},
	} {
		t.Run(name, func(t *testing.T) {
			gc := newCollectorFor(t, mux)
			gc.config.GitHub.Orgs = tc.orgs
			gc.config.GitHub.Repos = tc.repos

			collect := func() {
				if err := gc.collectOrgMetrics(context.Background()); err != nil {
					t.Fatal(err)
				}

				if err := gc.collectRepoMetrics(context.Background()); err != nil {
					t.Fatal(err)
				}
			}
			check := func(when string, want int) {
				t.Helper()

				info := testutil.CollectAndCount(gc.metrics.GitHubReposInfo)
				stars := testutil.CollectAndCount(gc.metrics.GitHubReposStars)

				if info != want || stars != want {
					t.Errorf("%s: info series = %d, stars series = %d, want %d", when, info, stars, want)
				}
			}

			single = repo("one", "Go", false)
			list = "[" + single + "]"

			collect()
			check("at first", 1)

			single = repo("one", "Rust", true)
			list = "[" + single + "]"

			collect()
			check("after a label change", 1)

			single = ""
			list = "[]"

			collect()
			check("after it is gone", 0)
		})
	}
}
