package collectors

import (
	"context"
	"fmt"
	"net/http"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

func TestRepoMetrics_SizeAndOpenPRs(t *testing.T) {
	for name, tc := range map[string]struct {
		link, body string
		want       float64
	}{
		"none":    {"", `[]`, 0},
		"one":     {"", `[{"number":1}]`, 1},
		"several": {`<https://api.github.com/x?page=2>; rel="next", <https://api.github.com/x?page=37>; rel="last"`, `[{"number":1}]`, 37},
	} {
		t.Run(name, func(t *testing.T) {
			mux := http.NewServeMux()
			mux.HandleFunc("/repos/o/r", func(w http.ResponseWriter, _ *http.Request) {
				_, _ = fmt.Fprint(w, `{"name":"r","size":100}`)
			})
			mux.HandleFunc("/repos/o/r/pulls", func(w http.ResponseWriter, r *http.Request) {
				if state := r.URL.Query().Get("state"); state != "open" {
					t.Errorf("state = %q, want open", state)
				}

				if tc.link != "" {
					w.Header().Set("Link", tc.link)
				}

				_, _ = fmt.Fprint(w, tc.body)
			})

			gc := newCollectorFor(t, mux)
			gc.config.GitHub.Repos = []string{"o/r"}

			if err := gc.collectRepoMetrics(context.Background()); err != nil {
				t.Fatal(err)
			}

			if got := testutil.CollectAndCount(gc.metrics.GitHubReposOpenPRs); got != 1 {
				t.Fatalf("open PR series = %d, want 1", got)
			}

			if got := testutil.ToFloat64(gc.metrics.GitHubReposOpenPRs.WithLabelValues("o", "r", "public")); got != tc.want {
				t.Errorf("open PRs = %v, want %v", got, tc.want)
			}

			// GitHub gives the size in KiB.
			if got := testutil.ToFloat64(gc.metrics.GitHubReposSize.WithLabelValues("o", "r", "public")); got != 100*1024 {
				t.Errorf("size = %v, want %v", got, 100*1024)
			}
		})
	}
}
