package collectors

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/google/go-github/v94/github"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"golang.org/x/time/rate"
)

// TestBuildStatus_UsesLatestRunAndDropsStaleSeries collects twice: once while
// the workflow is failing and again after it has been fixed.
func TestBuildStatus_UsesLatestRunAndDropsStaleSeries(t *testing.T) {
	var fixed atomic.Bool

	run := func(conclusion, updated string) string {
		return fmt.Sprintf(`{"workflow_id":1,"name":"CI","head_branch":"main","conclusion":%q,`+
			`"run_started_at":"2026-01-01T00:00:00Z","updated_at":%q}`, conclusion, updated)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/repos/o/r/actions/runs", func(w http.ResponseWriter, _ *http.Request) {
		old := run("failure", "2026-01-01T00:01:00Z")
		if fixed.Load() {
			// Newest first, as GitHub returns them.
			old = run("success", "2026-01-01T00:00:30Z") + "," + old
		}

		_, _ = fmt.Fprintf(w, `{"workflow_runs":[%s]}`, old)
	})
	mux.HandleFunc("/repos/o/r/commits/main/check-runs", func(w http.ResponseWriter, _ *http.Request) {
		conclusion := "failure"
		if fixed.Load() {
			conclusion = "success"
		}

		_, _ = fmt.Fprintf(w, `{"check_runs":[{"name":"test","conclusion":%q}]}`, conclusion)
	})

	server := httptest.NewServer(mux)
	defer server.Close()

	baseURL := server.URL + "/"

	client, err := github.NewClient(github.WithURLs(&baseURL, &baseURL))
	if err != nil {
		t.Fatal(err)
	}

	gc := createTestCollector()
	gc.client = client
	gc.limiter = rate.NewLimiter(rate.Inf, 1)

	collect := func() {
		if err := gc.collectBranchBuildStatus(context.Background(), "o", "r", "main"); err != nil {
			t.Fatal(err)
		}
	}

	collect()

	fixed.Store(true)

	collect()

	m := gc.metrics

	if got := testutil.ToFloat64(m.GitHubBranchBuildStatus.WithLabelValues("o", "r", "main")); got != 1 {
		t.Errorf("branch status after fix = %v, want 1", got)
	}

	for name, got := range map[string]int{
		"workflow status":   testutil.CollectAndCount(m.GitHubWorkflowRunStatus),
		"workflow duration": testutil.CollectAndCount(m.GitHubWorkflowRunDuration),
		"check status":      testutil.CollectAndCount(m.GitHubCheckRunStatus),
	} {
		if got != 1 {
			t.Errorf("%s series = %d, want 1", name, got)
		}
	}

	if got := testutil.ToFloat64(m.GitHubWorkflowRunDuration.WithLabelValues("o", "r", "CI", "main", "success")); got != 30 {
		t.Errorf("duration = %v, want the latest run's 30", got)
	}
}
