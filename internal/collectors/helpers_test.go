package collectors

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/d0ugal/promexporter/app"
	"github.com/google/go-github/v94/github"
	"golang.org/x/time/rate"
)

// newCollectorFor returns a collector that talks to a fake GitHub API.
func newCollectorFor(t *testing.T, api http.Handler) *GitHubCollector {
	t.Helper()

	server := httptest.NewServer(api)
	t.Cleanup(server.Close)

	baseURL := server.URL + "/"

	client, err := github.NewClient(github.WithURLs(&baseURL, &baseURL))
	if err != nil {
		t.Fatal(err)
	}

	gc := createTestCollector()
	gc.app = app.New("test")
	gc.client = client
	gc.limiter = rate.NewLimiter(rate.Inf, 1)

	return gc
}
