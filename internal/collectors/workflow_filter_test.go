package collectors

import (
	"context"
	"fmt"
	"net/http"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

// Only the configured workflows are reported, and a failure in any other does
// not fail the branch.
func TestBuildStatus_OnlyConfiguredWorkflows(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/o/r/actions/runs", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `{"workflow_runs":[
			{"workflow_id":1,"name":"CI","head_branch":"main","conclusion":"success"},
			{"workflow_id":2,"name":"Nightly","head_branch":"main","conclusion":"failure"}]}`)
	})
	mux.HandleFunc("/repos/o/r/commits/main/check-runs", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `{"check_runs":[]}`)
	})

	gc := newCollectorFor(t, mux)
	gc.config.GitHub.Workflows = []string{"CI"}

	if err := gc.collectBranchBuildStatus(context.Background(), "o", "r", "main"); err != nil {
		t.Fatal(err)
	}

	if got := testutil.CollectAndCount(gc.metrics.GitHubWorkflowRunStatus); got != 1 {
		t.Errorf("workflow series = %d, want 1", got)
	}

	if got := testutil.ToFloat64(gc.metrics.GitHubBranchBuildStatus.WithLabelValues("o", "r", "main")); got != 1 {
		t.Errorf("branch status = %v, want 1", got)
	}
}
