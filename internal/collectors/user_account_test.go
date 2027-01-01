package collectors

import (
	"context"
	"fmt"
	"net/http"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

// A user can be listed as an organization, as in the README, although GitHub
// answers 404 for a user at the organization endpoints.
func TestOrgMetrics_UserAccount(t *testing.T) {
	orgRequests := 0

	mux := http.NewServeMux()
	mux.HandleFunc("/orgs/someone", func(w http.ResponseWriter, r *http.Request) {
		orgRequests++

		http.NotFound(w, r)
	})
	mux.HandleFunc("/users/someone", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `{"login":"someone","public_repos":1,"followers":7,"following":3}`)
	})
	mux.HandleFunc("/users/someone/repos", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `[{"name":"r","stargazers_count":5}]`)
	})
	mux.HandleFunc("/repos/someone/r/pulls", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `[]`)
	})

	gc := newCollectorFor(t, mux)
	gc.config.GitHub.Orgs = []string{"someone"}

	for range 2 {
		if err := gc.collectOrgMetrics(context.Background()); err != nil {
			t.Fatal(err)
		}
	}

	if got := testutil.ToFloat64(gc.metrics.GitHubOrgsFollowers.WithLabelValues("someone")); got != 7 {
		t.Errorf("followers = %v, want 7", got)
	}

	if got := testutil.ToFloat64(gc.metrics.GitHubReposStars.WithLabelValues("someone", "r", "public")); got != 5 {
		t.Errorf("stars = %v, want 5", got)
	}

	if got := testutil.CollectAndCount(gc.metrics.GitHubAPIErrorsTotal); got != 0 {
		t.Errorf("API error series = %d, want 0", got)
	}

	if orgRequests != 1 {
		t.Errorf("organization requests = %d, want 1 and then only user requests", orgRequests)
	}
}
