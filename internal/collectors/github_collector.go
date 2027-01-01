package collectors

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/d0ugal/github-exporter/internal/config"
	"github.com/d0ugal/github-exporter/internal/metrics"
	"github.com/d0ugal/promexporter/app"
	"github.com/d0ugal/promexporter/tracing"
	"github.com/google/go-github/v94/github"
	"github.com/prometheus/client_golang/prometheus"
	"go.opentelemetry.io/otel/attribute"
	"golang.org/x/time/rate"
)

type repoName struct{ owner, repo string }

// account holds what is reported for an organization, or for a user listed as one.
type account struct {
	publicRepos, followers, following *int
}

type GitHubCollector struct {
	config  *config.Config
	metrics *metrics.GitHubRegistry
	app     *app.App
	client  *github.Client
	limiter *rate.Limiter
	mu      sync.RWMutex

	// repos holds the repositories each source listed last, and visibility the
	// label last used for each, to remove series that no longer apply
	repos      map[string]map[repoName]bool
	visibility map[repoName]string

	// users are the configured orgs that turned out to be user accounts
	users map[string]bool

	// Rate limiting state
	rateLimitTotal     int
	rateLimitRemaining int
	rateLimitReset     time.Time
	lastRateLimitCheck time.Time
}

func NewGitHubCollector(cfg *config.Config, metricsRegistry *metrics.GitHubRegistry, app *app.App) (*GitHubCollector, error) {
	// Default HTTP client has no timeout — a hung TCP connection to
	// api.github.com would block the collector forever. Wire
	// cfg.GitHub.Timeout (validated to be at least 1s) through
	// WithTimeout so every API call has a concrete deadline.
	opts := []github.ClientOptionsFunc{github.WithTimeout(cfg.GitHub.Timeout.Duration)}
	// v88's WithAuthToken rejects an empty string at construction time;
	// only attach the option when we actually have a token so tests
	// (and any unauthenticated probes) still build a usable client.
	if token := cfg.GitHub.Token.Value(); token != "" {
		opts = append(opts, github.WithAuthToken(token))
	}

	client, err := github.NewClient(opts...)
	if err != nil {
		return nil, fmt.Errorf("create github client: %w", err)
	}

	// Create initial conservative rate limiter - will be updated dynamically based on actual API limits
	// Start with a very conservative rate (1 request per second)
	limiter := rate.NewLimiter(1, 1)

	return &GitHubCollector{
		config:  cfg,
		metrics: metricsRegistry,
		app:     app,
		client:  client,
		limiter: limiter,
	}, nil
}

func (gc *GitHubCollector) Start(ctx context.Context) {
	go gc.run(ctx)
}

func (gc *GitHubCollector) run(ctx context.Context) {
	// Run immediately on start
	gc.collectMetrics(ctx)

	// Calculate initial refresh interval
	refreshInterval := gc.calculateRefreshInterval()

	ticker := time.NewTicker(refreshInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			slog.Info("Shutting down GitHub collector")
			return
		case <-ticker.C:
			gc.collectMetrics(ctx)

			// Recalculate refresh interval based on current rate limits
			newInterval := gc.calculateRefreshInterval()
			if newInterval != refreshInterval {
				slog.Info("Updating refresh interval", "old", refreshInterval, "new", newInterval)
				refreshInterval = newInterval
				ticker.Reset(refreshInterval)
			}
		}
	}
}

func (gc *GitHubCollector) collectMetrics(ctx context.Context) {
	startTime := time.Now()

	slog.Debug("Collecting GitHub metrics")

	// Create span for collection cycle
	tracer := gc.app.GetTracer()

	var (
		collectorSpan *tracing.CollectorSpan
		spanCtx       context.Context
	)

	if tracer != nil && tracer.IsEnabled() {
		collectorSpan = tracer.NewCollectorSpan(ctx, "github-collector", "collect-metrics")
		collectorSpan.SetAttributes(
			attribute.Int("github.orgs_count", len(gc.config.GitHub.Orgs)),
			attribute.Int("github.repos_count", len(gc.config.GitHub.Repos)),
			attribute.Int("github.branches_count", len(gc.config.GitHub.Branches)),
		)

		spanCtx = collectorSpan.Context()
		defer collectorSpan.End()
	} else {
		spanCtx = ctx
	}

	if collectorSpan != nil {
		collectorSpan.AddEvent("collection_started")
	}

	// Check and update rate limits first
	rateLimitStart := time.Now()
	if err := gc.updateRateLimits(spanCtx); err != nil {
		rateLimitDuration := time.Since(rateLimitStart).Seconds()

		slog.Error("Failed to update rate limits", "error", err)

		if collectorSpan != nil {
			collectorSpan.SetAttributes(
				attribute.Float64("rate_limit.duration_seconds", rateLimitDuration),
			)
			collectorSpan.RecordError(err, attribute.String("operation", "update-rate-limits"))
			collectorSpan.AddEvent("rate_limit_update_failed",
				attribute.String("error", err.Error()),
			)
		}

		gc.metrics.GitHubAPIErrorsTotal.With(prometheus.Labels{
			"endpoint":   "rate_limit",
			"error_type": "update_error",
		}).Inc()

		return
	}

	rateLimitDuration := time.Since(rateLimitStart).Seconds()

	if collectorSpan != nil {
		collectorSpan.SetAttributes(
			attribute.Float64("rate_limit.duration_seconds", rateLimitDuration),
		)
		collectorSpan.AddEvent("rate_limit_updated")
	}

	// Wait for rate limiter
	if err := gc.limiter.Wait(spanCtx); err != nil {
		slog.Error("Rate limiter error", "error", err)

		if collectorSpan != nil {
			collectorSpan.RecordError(err, attribute.String("operation", "rate-limiter-wait"))
		}

		return
	}

	// Collect organization metrics
	orgStart := time.Now()
	if err := gc.collectOrgMetrics(spanCtx); err != nil {
		orgDuration := time.Since(orgStart).Seconds()

		slog.Error("Failed to collect organization metrics", "error", err)

		if collectorSpan != nil {
			collectorSpan.SetAttributes(
				attribute.Float64("org_metrics.duration_seconds", orgDuration),
			)
			collectorSpan.RecordError(err, attribute.String("operation", "collect-org-metrics"))
		}

		gc.metrics.GitHubAPIErrorsTotal.With(prometheus.Labels{
			"endpoint":   "orgs",
			"error_type": "collection_error",
		}).Inc()
	} else {
		orgDuration := time.Since(orgStart).Seconds()
		if collectorSpan != nil {
			collectorSpan.SetAttributes(
				attribute.Float64("org_metrics.duration_seconds", orgDuration),
			)
			collectorSpan.AddEvent("org_metrics_collected",
				attribute.Float64("duration_seconds", orgDuration),
			)
		}
	}

	// Collect repository metrics
	repoStart := time.Now()
	if err := gc.collectRepoMetrics(spanCtx); err != nil {
		repoDuration := time.Since(repoStart).Seconds()

		slog.Error("Failed to collect repository metrics", "error", err)

		if collectorSpan != nil {
			collectorSpan.SetAttributes(
				attribute.Float64("repo_metrics.duration_seconds", repoDuration),
			)
			collectorSpan.RecordError(err, attribute.String("operation", "collect-repo-metrics"))
		}

		gc.metrics.GitHubAPIErrorsTotal.With(prometheus.Labels{
			"endpoint":   "repos",
			"error_type": "collection_error",
		}).Inc()
	} else {
		repoDuration := time.Since(repoStart).Seconds()
		if collectorSpan != nil {
			collectorSpan.SetAttributes(
				attribute.Float64("repo_metrics.duration_seconds", repoDuration),
			)
			collectorSpan.AddEvent("repo_metrics_collected",
				attribute.Float64("duration_seconds", repoDuration),
			)
		}
	}

	// Collect build status metrics if branches are configured
	if len(gc.config.GitHub.Branches) > 0 {
		buildStart := time.Now()
		if err := gc.collectBuildStatusMetrics(spanCtx); err != nil {
			buildDuration := time.Since(buildStart).Seconds()

			slog.Error("Failed to collect build status metrics", "error", err)

			if collectorSpan != nil {
				collectorSpan.SetAttributes(
					attribute.Float64("build_status.duration_seconds", buildDuration),
				)
				collectorSpan.RecordError(err, attribute.String("operation", "collect-build-status"))
			}

			gc.metrics.GitHubAPIErrorsTotal.With(prometheus.Labels{
				"endpoint":   "build_status",
				"error_type": "collection_error",
			}).Inc()
		} else {
			buildDuration := time.Since(buildStart).Seconds()
			if collectorSpan != nil {
				collectorSpan.SetAttributes(
					attribute.Float64("build_status.duration_seconds", buildDuration),
				)
				collectorSpan.AddEvent("build_status_collected",
					attribute.Float64("duration_seconds", buildDuration),
				)
			}
		}
	}

	duration := time.Since(startTime).Seconds()

	if collectorSpan != nil {
		collectorSpan.SetAttributes(
			attribute.Float64("collection.duration_seconds", duration),
		)
		collectorSpan.AddEvent("collection_completed",
			attribute.Float64("duration_seconds", duration),
		)
	}

	slog.Debug("GitHub metrics collection completed")
}

// calculateRefreshInterval calculates the optimal refresh interval based on rate limits
func (gc *GitHubCollector) calculateRefreshInterval() time.Duration {
	// If a specific refresh interval is configured, use it
	if gc.config.GitHub.RefreshInterval.Duration > 0 {
		return gc.config.GitHub.RefreshInterval.Duration
	}

	gc.mu.RLock()
	defer gc.mu.RUnlock()

	// If we don't have rate limit info yet, use a conservative default
	if gc.rateLimitRemaining == 0 || gc.rateLimitTotal == 0 {
		return time.Duration(gc.config.GetDefaultInterval()) * time.Second
	}

	// Calculate how many API calls we need per collection cycle
	// Each org requires: 1 call for org info + 1 call for repos
	// Each specific repo requires: 1 call
	totalCallsPerCycle := len(gc.config.GitHub.Orgs)*2 + len(gc.config.GitHub.Repos)

	// Add calls for build status metrics if branches are configured
	if len(gc.config.GitHub.Branches) > 0 {
		// Each repo + branch combination requires: 1 call for workflow runs + 1 call for check runs
		totalCallsPerCycle += len(gc.config.GitHub.Repos) * len(gc.config.GitHub.Branches) * 2
	}

	// Add 1 for rate limit check
	totalCallsPerCycle++

	// Calculate how many cycles we can do with remaining rate limit
	// Apply buffer to stay under limit
	availableCalls := int(float64(gc.rateLimitRemaining) * gc.config.GitHub.RateLimitBuffer)

	if availableCalls <= 0 {
		// If no calls available, wait until rate limit resets
		timeUntilReset := time.Until(gc.rateLimitReset)
		if timeUntilReset > 0 {
			return timeUntilReset
		}
		// Fallback to default if reset time is in the past
		return time.Duration(gc.config.GetDefaultInterval()) * time.Second
	}

	cyclesPossible := availableCalls / totalCallsPerCycle
	if cyclesPossible <= 0 {
		cyclesPossible = 1
	}

	// Calculate interval: distribute remaining time evenly across possible cycles
	timeUntilReset := time.Until(gc.rateLimitReset)
	if timeUntilReset <= 0 {
		timeUntilReset = time.Hour // Default to 1 hour if reset time is invalid
	}

	interval := timeUntilReset / time.Duration(cyclesPossible)

	// Ensure minimum interval of 30 seconds
	if interval < 30*time.Second {
		interval = 30 * time.Second
	}

	// Ensure maximum interval of 1 hour
	if interval > time.Hour {
		interval = time.Hour
	}

	slog.Debug("Calculated refresh interval",
		"interval", interval,
		"rate_limit_remaining", gc.rateLimitRemaining,
		"calls_per_cycle", totalCallsPerCycle,
		"cycles_possible", cyclesPossible,
		"time_until_reset", timeUntilReset)

	return interval
}

// updateRateLimits fetches current rate limit information from GitHub
func (gc *GitHubCollector) updateRateLimits(ctx context.Context) error {
	tracer := gc.app.GetTracer()

	var (
		collectorSpan *tracing.CollectorSpan
		spanCtx       context.Context
	)

	if tracer != nil && tracer.IsEnabled() {
		collectorSpan = tracer.NewCollectorSpan(ctx, "github-collector", "update-rate-limits")

		spanCtx = collectorSpan.Context()
		defer collectorSpan.End()
	} else {
		spanCtx = ctx
	}

	// Only check rate limits if it's been more than 5 minutes since last check
	// or if we've never checked before
	gc.mu.RLock()
	lastCheck := gc.lastRateLimitCheck
	gc.mu.RUnlock()

	if time.Since(lastCheck) < 5*time.Minute && !lastCheck.IsZero() {
		if collectorSpan != nil {
			collectorSpan.AddEvent("rate_limit_check_skipped",
				attribute.String("reason", "recent_check"),
			)
		}

		return nil // Skip rate limit check
	}

	// Wait for rate limiter
	waitStart := time.Now()

	if err := gc.limiter.Wait(spanCtx); err != nil {
		if collectorSpan != nil {
			collectorSpan.RecordError(err, attribute.String("operation", "rate-limiter-wait"))
		}

		return fmt.Errorf("rate limiter error: %w", err)
	}

	waitDuration := time.Since(waitStart).Seconds()

	// Get rate limit information using the new API
	apiStart := time.Now()
	rateLimit, resp, err := gc.client.RateLimit.Get(spanCtx)
	apiDuration := time.Since(apiStart).Seconds()

	if err != nil {
		if collectorSpan != nil {
			collectorSpan.SetAttributes(
				attribute.Float64("api_call.duration_seconds", apiDuration),
			)
			collectorSpan.RecordError(err, attribute.String("operation", "get-rate-limit"))
		}

		return fmt.Errorf("failed to get rate limit info: %w", err)
	}

	// Update API call metrics
	gc.metrics.GitHubAPICallsTotal.With(prometheus.Labels{
		"endpoint": "rate_limit",
		"status":   fmt.Sprintf("%d", resp.StatusCode),
	}).Inc()

	// Update rate limit state
	gc.mu.Lock()

	var (
		limit, remaining int
		resetTime        time.Time
	)

	if rateLimit.Core != nil {
		gc.rateLimitTotal = rateLimit.Core.Limit
		gc.rateLimitRemaining = rateLimit.Core.Remaining
		limit = rateLimit.Core.Limit

		remaining = rateLimit.Core.Remaining
		if !rateLimit.Core.Reset.IsZero() {
			gc.rateLimitReset = rateLimit.Core.Reset.Time
			resetTime = rateLimit.Core.Reset.Time
		}
	}

	gc.lastRateLimitCheck = time.Now()
	gc.mu.Unlock()

	// Update rate limit metrics
	if rateLimit.Core != nil {
		gc.metrics.GitHubRateLimitTotal.With(prometheus.Labels{}).Set(float64(rateLimit.Core.Limit))
		gc.metrics.GitHubRateLimitRemaining.With(prometheus.Labels{}).Set(float64(rateLimit.Core.Remaining))

		if !rateLimit.Core.Reset.IsZero() {
			gc.metrics.GitHubRateLimitReset.With(prometheus.Labels{}).Set(float64(rateLimit.Core.Reset.Unix()))
		}
	}

	// Update rate limiter based on current limits
	limiterStart := time.Now()

	gc.updateRateLimiter()

	limiterDuration := time.Since(limiterStart).Seconds()

	if collectorSpan != nil {
		collectorSpan.SetAttributes(
			attribute.Float64("rate_limiter_wait.duration_seconds", waitDuration),
			attribute.Float64("api_call.duration_seconds", apiDuration),
			attribute.Float64("rate_limiter_update.duration_seconds", limiterDuration),
			attribute.Int("rate_limit.total", limit),
			attribute.Int("rate_limit.remaining", remaining),
		)

		if !resetTime.IsZero() {
			collectorSpan.SetAttributes(
				attribute.Int64("rate_limit.reset_timestamp", resetTime.Unix()),
			)
		}

		collectorSpan.AddEvent("rate_limit_updated",
			attribute.Int("total", limit),
			attribute.Int("remaining", remaining),
		)
	}

	return nil
}

// updateRateLimiter updates the rate limiter based on current rate limit information.
// We mutate the limiter in place via SetLimit/SetBurst rather than swapping the pointer
// so that concurrent readers (gc.limiter.Wait calls scattered across collect functions)
// never observe a half-replaced limiter — the rate.Limiter's own internal mutex
// serialises the rate change against in-flight Waits.
func (gc *GitHubCollector) updateRateLimiter() {
	gc.mu.RLock()
	remaining := gc.rateLimitRemaining
	resetTime := gc.rateLimitReset
	gc.mu.RUnlock()

	if resetTime.IsZero() {
		return
	}

	// Calculate time until reset
	timeUntilReset := time.Until(resetTime)
	if timeUntilReset <= 0 {
		timeUntilReset = time.Hour // Default to 1 hour
	}

	// Calculate rate: remaining requests / time until reset
	// Apply buffer to stay under limit
	// With nothing left, allow one request by the time the limit resets. A rate
	// of zero would block the collector for good, including the request that
	// finds out about the reset.
	effectiveRemaining := max(int(float64(remaining)*gc.config.GitHub.RateLimitBuffer), 1)
	ratePerSecond := float64(effectiveRemaining) / timeUntilReset.Seconds()

	gc.limiter.SetLimit(rate.Limit(ratePerSecond))
	gc.limiter.SetBurst(1)

	slog.Debug("Updated rate limiter",
		"rate_per_second", ratePerSecond,
		"remaining", remaining,
		"time_until_reset", timeUntilReset,
		"effective_remaining", effectiveRemaining)
}

func (gc *GitHubCollector) collectOrgMetrics(ctx context.Context) error {
	tracer := gc.app.GetTracer()

	var (
		collectorSpan *tracing.CollectorSpan
		spanCtx       context.Context
	)

	if tracer != nil && tracer.IsEnabled() {
		collectorSpan = tracer.NewCollectorSpan(ctx, "github-collector", "collect-org-metrics")
		collectorSpan.SetAttributes(
			attribute.Int("orgs.count", len(gc.config.GitHub.Orgs)),
		)

		spanCtx = collectorSpan.Context()
		defer collectorSpan.End()
	} else {
		spanCtx = ctx
	}

	successCount := 0
	errorCount := 0

	// Collect metrics for each organization
	for _, org := range gc.config.GitHub.Orgs {
		orgStart := time.Now()

		// Wait for rate limiter
		if err := gc.limiter.Wait(spanCtx); err != nil {
			if collectorSpan != nil {
				collectorSpan.RecordError(err, attribute.String("org", org), attribute.String("operation", "rate-limiter-wait"))
			}

			errorCount++

			continue
		}

		// Get organization information
		apiStart := time.Now()
		orgInfo, resp, err := gc.getAccount(spanCtx, org)
		apiDuration := time.Since(apiStart).Seconds()

		if err != nil {
			slog.Error("Failed to get organization info", "org", org, "error", err)

			if collectorSpan != nil {
				collectorSpan.SetAttributes(
					attribute.Float64("org.api_duration_seconds", apiDuration),
				)
				collectorSpan.RecordError(err, attribute.String("org", org), attribute.String("operation", "get-org-info"))
			}

			gc.metrics.GitHubAPIErrorsTotal.With(prometheus.Labels{
				"endpoint":   "orgs",
				"error_type": "api_error",
			}).Inc()

			errorCount++
			// Skip this org entirely - don't collect repos for a non-existent org
			continue
		}

		// Update API call metrics
		statusCode := "unknown"
		if resp != nil {
			statusCode = fmt.Sprintf("%d", resp.StatusCode)
		}

		gc.metrics.GitHubAPICallsTotal.With(prometheus.Labels{
			"endpoint": "orgs",
			"status":   statusCode,
		}).Inc()

		// Check for 404 even if err is nil (some APIs return status without error)
		if resp != nil && resp.StatusCode == http.StatusNotFound {
			slog.Warn("Organization not found (404), skipping", "org", org)
			// Skip this org entirely - don't collect repos for a non-existent org
			continue
		}

		// Validate organization info before proceeding
		if orgInfo == nil {
			slog.Error("Organization info is nil", "org", org)
			continue
		}

		// Set organization metrics
		if orgInfo.publicRepos != nil {
			gc.metrics.GitHubOrgsPublicRepos.With(prometheus.Labels{
				"org": org,
			}).Set(float64(*orgInfo.publicRepos))
		}

		if orgInfo.followers != nil {
			gc.metrics.GitHubOrgsFollowers.With(prometheus.Labels{
				"org": org,
			}).Set(float64(*orgInfo.followers))
		}

		if orgInfo.following != nil {
			gc.metrics.GitHubOrgsFollowing.With(prometheus.Labels{
				"org": org,
			}).Set(float64(*orgInfo.following))
		}

		orgDuration := time.Since(orgStart).Seconds()

		if collectorSpan != nil {
			collectorSpan.AddEvent("org_info_retrieved",
				attribute.String("org", org),
				attribute.Float64("duration_seconds", orgDuration),
			)
		}

		// Get repositories for the organization
		// Only collect repos if org fetch was successful
		reposStart := time.Now()
		if err := gc.collectOrgRepos(spanCtx, org); err != nil {
			reposDuration := time.Since(reposStart).Seconds()

			slog.Error("Failed to collect organization repositories", "org", org, "error", err)

			if collectorSpan != nil {
				collectorSpan.SetAttributes(
					attribute.Float64("org.repos_duration_seconds", reposDuration),
				)
				collectorSpan.RecordError(err, attribute.String("org", org), attribute.String("operation", "collect-org-repos"))
			}

			errorCount++
			// Continue to next org instead of failing completely
			continue
		}

		reposDuration := time.Since(reposStart).Seconds()
		totalOrgDuration := time.Since(orgStart).Seconds()

		if collectorSpan != nil {
			collectorSpan.SetAttributes(
				attribute.Float64("org.total_duration_seconds", totalOrgDuration),
				attribute.Float64("org.repos_duration_seconds", reposDuration),
			)
			collectorSpan.AddEvent("org_collected",
				attribute.String("org", org),
				attribute.Float64("total_duration_seconds", totalOrgDuration),
			)
		}

		successCount++
	}

	// Set total organizations count
	gc.metrics.GitHubOrgsTotal.With(prometheus.Labels{}).Set(float64(len(gc.config.GitHub.Orgs)))

	if collectorSpan != nil {
		collectorSpan.SetAttributes(
			attribute.Int("collection.successful", successCount),
			attribute.Int("collection.errors", errorCount),
			attribute.Int("collection.total", len(gc.config.GitHub.Orgs)),
		)
		collectorSpan.AddEvent("org_metrics_completed",
			attribute.Int("successful", successCount),
			attribute.Int("errors", errorCount),
		)
	}

	return nil
}

func (gc *GitHubCollector) collectOrgRepos(ctx context.Context, org string) error {
	tracer := gc.app.GetTracer()

	var (
		collectorSpan *tracing.CollectorSpan
		spanCtx       context.Context
	)

	if tracer != nil && tracer.IsEnabled() {
		collectorSpan = tracer.NewCollectorSpan(ctx, "github-collector", "collect-org-repos")
		collectorSpan.SetAttributes(
			attribute.String("org", org),
		)

		spanCtx = collectorSpan.Context()
		defer collectorSpan.End()
	} else {
		spanCtx = ctx
	}

	// Validate org parameter
	if org == "" {
		err := fmt.Errorf("org parameter cannot be empty")
		if collectorSpan != nil {
			collectorSpan.RecordError(err)
		}

		return err
	}

	// Page through every repository for the org. Without the loop we'd only
	// see the first 100 repositories — orgs like grafana have thousands and
	// would silently report wrong totals.
	options := github.ListOptions{PerPage: 100}

	var (
		repos       []*github.Repository
		lastResp    *github.Response
		apiDuration float64
	)

	for {
		if err := gc.limiter.Wait(spanCtx); err != nil {
			if collectorSpan != nil {
				collectorSpan.RecordError(err, attribute.String("operation", "rate-limiter-wait"))
			}

			return fmt.Errorf("rate limiter error: %w", err)
		}

		apiStart := time.Now()
		page, resp, err := gc.listAccountRepos(spanCtx, org, options)
		apiDuration += time.Since(apiStart).Seconds()

		if err != nil {
			if collectorSpan != nil {
				collectorSpan.SetAttributes(
					attribute.Float64("api_call.duration_seconds", apiDuration),
				)
				collectorSpan.RecordError(err, attribute.String("operation", "list-repos-by-org"))
			}

			return fmt.Errorf("failed to list repositories for org %s: %w", org, err)
		}

		// Skip if organization not found (404)
		if resp != nil && resp.StatusCode == http.StatusNotFound {
			slog.Warn("Organization not found, skipping repository collection", "org", org)
			return nil
		}

		repos = append(repos, page...)
		lastResp = resp

		if resp == nil || resp.NextPage == 0 {
			break
		}

		options.Page = resp.NextPage
	}

	// Update API call metrics — record the status of the final response.
	statusCode := "unknown"
	if lastResp != nil {
		statusCode = fmt.Sprintf("%d", lastResp.StatusCode)
	}

	gc.metrics.GitHubAPICallsTotal.With(prometheus.Labels{
		"endpoint": "repos",
		"status":   statusCode,
	}).Inc()

	// Count repositories by visibility
	publicCount := 0
	privateCount := 0
	listed := map[repoName]bool{}

	for _, repo := range repos {
		// Skip repos with missing required fields
		if repo == nil || repo.Name == nil || *repo.Name == "" {
			slog.Warn("Skipping repository with missing or empty name", "org", org)
			continue
		}

		visibility := "public"
		if repo.Private != nil && *repo.Private {
			visibility = "private"
		}

		if visibility == "public" {
			publicCount++
		} else {
			privateCount++
		}

		// Set repository metrics
		listed[repoName{org, *repo.Name}] = true
		gc.setRepoMetrics(ctx, org, *repo.Name, visibility, repo)
	}

	gc.dropUnlistedRepos("org:"+org, listed)

	// Set repository counts (double-check org is not empty before setting metrics)
	if org == "" {
		err := fmt.Errorf("org parameter is empty when setting repo counts")

		slog.Error("Cannot set GitHubReposTotal: org is empty")

		if collectorSpan != nil {
			collectorSpan.RecordError(err)
		}

		return err
	}

	gc.metrics.GitHubReposTotal.With(prometheus.Labels{
		"org":        org,
		"visibility": "public",
	}).Set(float64(publicCount))
	gc.metrics.GitHubReposTotal.With(prometheus.Labels{
		"org":        org,
		"visibility": "private",
	}).Set(float64(privateCount))

	if collectorSpan != nil {
		collectorSpan.SetAttributes(
			attribute.Float64("api_call.duration_seconds", apiDuration),
			attribute.Int("repos.total", len(repos)),
			attribute.Int("repos.public", publicCount),
			attribute.Int("repos.private", privateCount),
		)
		collectorSpan.AddEvent("org_repos_collected",
			attribute.Int("total", len(repos)),
			attribute.Int("public", publicCount),
			attribute.Int("private", privateCount),
		)
	}

	return nil
}

// getAccount gets an organization. GitHub answers 404 for a user account, so
// that is looked up as a user instead, and remembered for the next time.
func (gc *GitHubCollector) getAccount(ctx context.Context, name string) (*account, *github.Response, error) {
	if !gc.users[name] {
		org, resp, err := gc.client.Organizations.Get(ctx, name)
		if err == nil {
			return &account{org.PublicRepos, org.Followers, org.Following}, resp, nil
		}

		if resp == nil || resp.StatusCode != http.StatusNotFound {
			return nil, resp, err
		}

		if err := gc.limiter.Wait(ctx); err != nil {
			return nil, nil, fmt.Errorf("rate limiter error: %w", err)
		}
	}

	user, resp, err := gc.client.Users.Get(ctx, name)
	if err != nil {
		return nil, resp, err
	}

	if gc.users == nil {
		gc.users = map[string]bool{}
	}

	gc.users[name] = true

	return &account{user.PublicRepos, user.Followers, user.Following}, resp, nil
}

// listAccountRepos gets one page of an organization's or user's repositories.
func (gc *GitHubCollector) listAccountRepos(ctx context.Context, name string, options github.ListOptions) ([]*github.Repository, *github.Response, error) {
	if gc.users[name] {
		return gc.client.Repositories.ListByUser(ctx, name, &github.RepositoryListByUserOptions{ListOptions: options})
	}

	return gc.client.Repositories.ListByOrg(ctx, name, &github.RepositoryListByOrgOptions{Type: "all", ListOptions: options})
}

func (gc *GitHubCollector) collectRepoMetrics(ctx context.Context) error {
	tracer := gc.app.GetTracer()

	var (
		collectorSpan *tracing.CollectorSpan
		spanCtx       context.Context
	)

	if tracer != nil && tracer.IsEnabled() {
		collectorSpan = tracer.NewCollectorSpan(ctx, "github-collector", "collect-repo-metrics")
		collectorSpan.SetAttributes(
			attribute.Int("repos.count", len(gc.config.GitHub.Repos)),
			attribute.Bool("repos.wildcard", gc.hasWildcardRepos()),
		)

		spanCtx = collectorSpan.Context()
		defer collectorSpan.End()
	} else {
		spanCtx = ctx
	}

	// Check if wildcard is specified for repos
	if gc.hasWildcardRepos() {
		if collectorSpan != nil {
			collectorSpan.AddEvent("wildcard_repos_detected")
		}

		return gc.collectAllRepos(spanCtx)
	}

	successCount := 0
	errorCount := 0

	// Collect metrics for specific repositories
	for _, repoFullName := range gc.config.GitHub.Repos {
		repoStart := time.Now()

		parts := strings.Split(repoFullName, "/")
		if len(parts) != 2 {
			slog.Error("Invalid repository format", "repo", repoFullName)

			errorCount++

			continue
		}

		owner := parts[0]
		repo := parts[1]

		// Skip if owner or repo is empty
		if owner == "" || repo == "" {
			slog.Error("Invalid repository format: owner or repo is empty", "repo", repoFullName)

			errorCount++

			continue
		}

		// Wait for rate limiter
		if err := gc.limiter.Wait(spanCtx); err != nil {
			if collectorSpan != nil {
				collectorSpan.RecordError(err, attribute.String("repo", repoFullName), attribute.String("operation", "rate-limiter-wait"))
			}

			errorCount++

			continue
		}

		// Get repository information
		apiStart := time.Now()
		repoInfo, resp, err := gc.client.Repositories.Get(spanCtx, owner, repo)
		apiDuration := time.Since(apiStart).Seconds()

		if err != nil {
			repoDuration := time.Since(repoStart).Seconds()

			slog.Error("Failed to get repository info", "owner", owner, "repo", repo, "error", err)

			if collectorSpan != nil {
				collectorSpan.SetAttributes(
					attribute.Float64("repo.api_duration_seconds", apiDuration),
					attribute.Float64("repo.total_duration_seconds", repoDuration),
				)
				collectorSpan.RecordError(err, attribute.String("repo", repoFullName), attribute.String("operation", "get-repo-info"))
			}

			gc.metrics.GitHubAPIErrorsTotal.With(prometheus.Labels{
				"endpoint":   "repos",
				"error_type": "api_error",
			}).Inc()

			if resp != nil && resp.StatusCode == http.StatusNotFound {
				gc.metrics.DeleteRepoSeries(owner, repo)
			}

			errorCount++

			continue
		}

		// Update API call metrics
		gc.metrics.GitHubAPICallsTotal.With(prometheus.Labels{
			"endpoint": "repos",
			"status":   fmt.Sprintf("%d", resp.StatusCode),
		}).Inc()

		// Set repository metrics
		visibility := "public"
		if repoInfo.Private != nil && *repoInfo.Private {
			visibility = "private"
		}

		metricsStart := time.Now()

		gc.setRepoMetrics(spanCtx, owner, repo, visibility, repoInfo)

		metricsDuration := time.Since(metricsStart).Seconds()
		repoDuration := time.Since(repoStart).Seconds()

		if collectorSpan != nil {
			collectorSpan.SetAttributes(
				attribute.Float64("repo.api_duration_seconds", apiDuration),
				attribute.Float64("repo.metrics_duration_seconds", metricsDuration),
				attribute.Float64("repo.total_duration_seconds", repoDuration),
			)
			collectorSpan.AddEvent("repo_collected",
				attribute.String("repo", repoFullName),
				attribute.String("visibility", visibility),
			)
		}

		successCount++
	}

	if collectorSpan != nil {
		collectorSpan.SetAttributes(
			attribute.Int("collection.successful", successCount),
			attribute.Int("collection.errors", errorCount),
			attribute.Int("collection.total", len(gc.config.GitHub.Repos)),
		)
		collectorSpan.AddEvent("repo_metrics_completed",
			attribute.Int("successful", successCount),
			attribute.Int("errors", errorCount),
		)
	}

	return nil
}

func (gc *GitHubCollector) setRepoMetrics(ctx context.Context, owner, repo, visibility string, repoInfo *github.Repository) {
	// Validate required parameters to prevent panic from missing labels
	if owner == "" {
		slog.Warn("Skipping setRepoMetrics: owner is empty", "repo", repo)
		return
	}

	if repo == "" {
		slog.Warn("Skipping setRepoMetrics: repo is empty", "owner", owner)
		return
	}

	if visibility == "" {
		visibility = "unknown"
	}

	// Repository info metric with labels
	archived := "false"
	if repoInfo.Archived != nil && *repoInfo.Archived {
		archived = "true"
	}

	fork := "false"
	if repoInfo.Fork != nil && *repoInfo.Fork {
		fork = "true"
	}

	language := ""
	if repoInfo.Language != nil {
		language = *repoInfo.Language
	}

	// Visibility is a label on every series of the repository
	name := repoName{owner, repo}
	if previous, known := gc.visibility[name]; known && previous != visibility {
		gc.metrics.DeleteRepoSeries(owner, repo)
	}

	if gc.visibility == nil {
		gc.visibility = map[repoName]string{}
	}

	gc.visibility[name] = visibility

	// Set info metric (always 1 for info metrics)
	gc.metrics.GitHubReposInfo.DeletePartialMatch(prometheus.Labels{"org": owner, "repo": repo})
	gc.metrics.GitHubReposInfo.With(prometheus.Labels{
		"org":        owner,
		"repo":       repo,
		"visibility": visibility,
		"archived":   archived,
		"fork":       fork,
		"language":   language,
	}).Set(1)

	// Stars
	if repoInfo.StargazersCount != nil {
		gc.metrics.GitHubReposStars.With(prometheus.Labels{
			"org":        owner,
			"repo":       repo,
			"visibility": visibility,
		}).Set(float64(*repoInfo.StargazersCount))
	}

	// Forks
	if repoInfo.ForksCount != nil {
		gc.metrics.GitHubReposForks.With(prometheus.Labels{
			"org":        owner,
			"repo":       repo,
			"visibility": visibility,
		}).Set(float64(*repoInfo.ForksCount))
	}

	// Watchers
	if repoInfo.WatchersCount != nil {
		gc.metrics.GitHubReposWatchers.With(prometheus.Labels{
			"org":        owner,
			"repo":       repo,
			"visibility": visibility,
		}).Set(float64(*repoInfo.WatchersCount))
	}

	// Open issues
	if repoInfo.OpenIssuesCount != nil {
		gc.metrics.GitHubReposOpenIssues.With(prometheus.Labels{
			"org":        owner,
			"repo":       repo,
			"visibility": visibility,
		}).Set(float64(*repoInfo.OpenIssuesCount))
	}

	// Open PRs - we need to fetch this separately as it's not in the basic repo info
	gc.setOpenPRsMetric(ctx, owner, repo, visibility)

	// Size, which GitHub gives in KiB
	if repoInfo.Size != nil {
		gc.metrics.GitHubReposSize.With(prometheus.Labels{
			"org":        owner,
			"repo":       repo,
			"visibility": visibility,
		}).Set(float64(*repoInfo.Size) * 1024)
	}

	// Last updated
	if repoInfo.UpdatedAt != nil {
		gc.metrics.GitHubReposLastUpdated.With(prometheus.Labels{
			"org":        owner,
			"repo":       repo,
			"visibility": visibility,
		}).Set(float64(repoInfo.UpdatedAt.Unix()))
	}

	// Created at
	if repoInfo.CreatedAt != nil {
		gc.metrics.GitHubReposCreatedAt.With(prometheus.Labels{
			"org":        owner,
			"repo":       repo,
			"visibility": visibility,
		}).Set(float64(repoInfo.CreatedAt.Unix()))
	}
}

// dropUnlistedRepos removes the series of repositories that a source listed last
// time and no longer does, because they were deleted, renamed or moved.
func (gc *GitHubCollector) dropUnlistedRepos(source string, listed map[repoName]bool) {
	for name := range gc.repos[source] {
		if !listed[name] {
			gc.metrics.DeleteRepoSeries(name.owner, name.repo)
			delete(gc.visibility, name)
		}
	}

	if gc.repos == nil {
		gc.repos = map[string]map[repoName]bool{}
	}

	gc.repos[source] = listed
}

// setOpenPRsMetric fetches and sets the open PRs count for a repository
func (gc *GitHubCollector) setOpenPRsMetric(ctx context.Context, owner, repo, visibility string) {
	// Wait for rate limiter
	if err := gc.limiter.Wait(ctx); err != nil {
		slog.Error("Rate limiter error while fetching PRs", "owner", owner, "repo", repo, "error", err)
		return
	}

	// With one pull request per page, the number of pages is the count. The
	// search API gives the count directly, but allows only 30 requests a minute.
	pulls, resp, err := gc.client.PullRequests.List(ctx, owner, repo, &github.PullRequestListOptions{
		State:       "open",
		ListOptions: github.ListOptions{PerPage: 1},
	})
	if err != nil {
		slog.Error("Failed to count open PRs", "owner", owner, "repo", repo, "error", err)
		gc.metrics.GitHubAPIErrorsTotal.With(prometheus.Labels{
			"endpoint":   "pulls",
			"error_type": "api_error",
		}).Inc()

		return
	}

	// Update API call metrics
	gc.metrics.GitHubAPICallsTotal.With(prometheus.Labels{
		"endpoint": "pulls",
		"status":   fmt.Sprintf("%d", resp.StatusCode),
	}).Inc()

	// A single page has no link to a last page
	openPRsCount := len(pulls)
	if resp.LastPage > 0 {
		openPRsCount = resp.LastPage
	}

	gc.metrics.GitHubReposOpenPRs.With(prometheus.Labels{
		"org":        owner,
		"repo":       repo,
		"visibility": visibility,
	}).Set(float64(openPRsCount))
}

// hasWildcardRepos checks if "*" is specified in the repos list
func (gc *GitHubCollector) hasWildcardRepos() bool {
	for _, repo := range gc.config.GitHub.Repos {
		if repo == "*" {
			return true
		}
	}

	return false
}

// collectAllRepos collects metrics for all repositories the user has access to
func (gc *GitHubCollector) collectAllRepos(ctx context.Context) error {
	slog.Info("Wildcard repos specified, collecting all accessible repositories")

	var allRepos []*github.Repository

	page := 1
	perPage := 100

	for {
		// Wait for rate limiter
		if err := gc.limiter.Wait(ctx); err != nil {
			return fmt.Errorf("rate limiter error: %w", err)
		}

		// Get repositories for current page
		repos, resp, err := gc.client.Repositories.ListByAuthenticatedUser(ctx, &github.RepositoryListByAuthenticatedUserOptions{
			Type: "all",
			ListOptions: github.ListOptions{
				Page:    page,
				PerPage: perPage,
			},
		})
		if err != nil {
			slog.Error("Failed to list repositories", "page", page, "error", err)
			gc.metrics.GitHubAPIErrorsTotal.With(prometheus.Labels{
				"endpoint":   "repos",
				"error_type": "api_error",
			}).Inc()

			return fmt.Errorf("failed to list repositories page %d: %w", page, err)
		}

		// Update API call metrics
		if resp != nil {
			gc.metrics.GitHubAPICallsTotal.With(prometheus.Labels{
				"endpoint": "repos",
				"status":   fmt.Sprintf("%d", resp.StatusCode),
			}).Inc()
		}

		// Add repos to our collection
		allRepos = append(allRepos, repos...)

		// Check if we've reached the last page
		if resp == nil || page >= resp.LastPage || len(repos) < perPage {
			break
		}

		page++
	}

	// Process each repository
	listed := map[repoName]bool{}

	for _, repo := range allRepos {
		if repo == nil || repo.Name == nil || repo.Owner == nil || repo.Owner.Login == nil {
			slog.Warn("Skipping repository with missing required fields", "repo", repo)
			continue
		}

		owner := *repo.Owner.Login
		name := *repo.Name

		// Skip if owner or repo name is empty
		if owner == "" || name == "" {
			slog.Warn("Skipping repository with empty owner or name", "owner", owner, "repo", name)
			continue
		}

		// Determine visibility
		visibility := "public"
		if repo.Private != nil && *repo.Private {
			visibility = "private"
		}

		// Set repository metrics
		listed[repoName{owner, name}] = true
		gc.setRepoMetrics(ctx, owner, name, visibility, repo)
	}

	gc.dropUnlistedRepos("accessible", listed)

	slog.Info("Collected metrics for repositories", "count", len(allRepos))

	return nil
}

// collectBuildStatusMetrics collects build status metrics for configured branches
func (gc *GitHubCollector) collectBuildStatusMetrics(ctx context.Context) error {
	// Check if wildcard is specified for repos
	if gc.hasWildcardRepos() {
		return gc.collectBuildStatusForAllRepos(ctx)
	}

	// Collect metrics for specific repositories
	for _, repoFullName := range gc.config.GitHub.Repos {
		parts := strings.Split(repoFullName, "/")
		if len(parts) != 2 {
			slog.Error("Invalid repository format", "repo", repoFullName)
			continue
		}

		owner := parts[0]
		repo := parts[1]

		// Try branches in order, stop at first success
		for _, branchName := range gc.config.GitHub.Branches {
			err := gc.collectBranchBuildStatus(ctx, owner, repo, branchName)
			if err == nil {
				break
			}

			if errors.Is(err, errBranchNotFound) {
				slog.Debug("Branch not found, trying next", "owner", owner, "repo", repo, "branch", branchName)
				continue
			}

			slog.Error("Failed to collect branch build status", "owner", owner, "repo", repo, "branch", branchName, "error", err)
			gc.metrics.GitHubAPIErrorsTotal.With(prometheus.Labels{
				"endpoint":   "build_status",
				"error_type": "branch_error",
			}).Inc()

			break
		}
	}

	return nil
}

// collectBuildStatusForAllRepos collects build status metrics for all accessible repositories
func (gc *GitHubCollector) collectBuildStatusForAllRepos(ctx context.Context) error {
	slog.Debug("Collecting build status metrics for all accessible repositories")

	var allRepos []*github.Repository

	page := 1
	perPage := 100

	for {
		// Wait for rate limiter
		if err := gc.limiter.Wait(ctx); err != nil {
			return fmt.Errorf("rate limiter error: %w", err)
		}

		// Get repositories for current page
		repos, resp, err := gc.client.Repositories.ListByAuthenticatedUser(ctx, &github.RepositoryListByAuthenticatedUserOptions{
			Type: "all",
			ListOptions: github.ListOptions{
				Page:    page,
				PerPage: perPage,
			},
		})
		if err != nil {
			slog.Error("Failed to list repositories", "page", page, "error", err)
			gc.metrics.GitHubAPIErrorsTotal.With(prometheus.Labels{
				"endpoint":   "repos",
				"error_type": "api_error",
			}).Inc()

			return fmt.Errorf("failed to list repositories page %d: %w", page, err)
		}

		// Update API call metrics
		if resp != nil {
			gc.metrics.GitHubAPICallsTotal.With(prometheus.Labels{
				"endpoint": "repos",
				"status":   fmt.Sprintf("%d", resp.StatusCode),
			}).Inc()
		}

		// Add repos to our collection
		allRepos = append(allRepos, repos...)

		// Check if we've reached the last page
		if resp == nil || page >= resp.LastPage || len(repos) < perPage {
			break
		}

		page++
	}

	// Collect build status for each repository and branch
	for _, repo := range allRepos {
		if repo == nil || repo.Owner == nil || repo.Name == nil {
			slog.Warn("Skipping repository with missing required fields for build status", "repo", repo)
			continue
		}

		owner := *repo.Owner.Login
		repoName := *repo.Name

		// Skip if owner or repo name is empty
		if owner == "" || repoName == "" {
			slog.Warn("Skipping repository with empty owner or name for build status", "owner", owner, "repo", repoName)
			continue
		}

		// Try branches in order, stop at first success
		for _, branchName := range gc.config.GitHub.Branches {
			err := gc.collectBranchBuildStatus(ctx, owner, repoName, branchName)
			if err == nil {
				break
			}

			if errors.Is(err, errBranchNotFound) {
				slog.Debug("Branch not found, trying next", "owner", owner, "repo", repoName, "branch", branchName)
				continue
			}

			slog.Error("Failed to collect branch build status", "owner", owner, "repo", repoName, "branch", branchName, "error", err)
			gc.metrics.GitHubAPIErrorsTotal.With(prometheus.Labels{
				"endpoint":   "build_status",
				"error_type": "branch_error",
			}).Inc()

			break
		}
	}

	slog.Debug("Build status metrics collection completed", "repos_processed", len(allRepos))

	return nil
}

// monitorsWorkflow reports whether a workflow is one of those configured. With
// none configured, every workflow is monitored.
func (gc *GitHubCollector) monitorsWorkflow(name string) bool {
	return len(gc.config.GitHub.Workflows) == 0 || slices.Contains(gc.config.GitHub.Workflows, name)
}

// errBranchNotFound is returned when a branch does not exist in the repository.
var errBranchNotFound = errors.New("branch not found")

// collectBranchBuildStatus collects build status for a specific branch
func (gc *GitHubCollector) collectBranchBuildStatus(ctx context.Context, owner, repo, branch string) error {
	// Wait for rate limiter
	if err := gc.limiter.Wait(ctx); err != nil {
		return fmt.Errorf("rate limiter error: %w", err)
	}

	// Get the branch's most recent workflow runs, newest first
	workflowRuns, resp, err := gc.client.Actions.ListRepositoryWorkflowRuns(ctx, owner, repo, &github.ListWorkflowRunsOptions{
		Branch: branch,
		ListOptions: github.ListOptions{
			PerPage: 50,
		},
	})
	if err != nil {
		return fmt.Errorf("failed to get workflow runs for branch %s: %w", branch, err)
	}

	// Update API call metrics
	if resp != nil {
		gc.metrics.GitHubAPICallsTotal.With(prometheus.Labels{
			"endpoint": "workflow_runs",
			"status":   fmt.Sprintf("%d", resp.StatusCode),
		}).Inc()
	}

	// Process workflow runs
	branchStatus := 1.0 // Default to success
	hasRuns := false
	seen := make(map[string]bool)

	for _, run := range workflowRuns.WorkflowRuns {
		if run.WorkflowID == nil || run.Name == nil || run.HeadBranch == nil {
			continue
		}

		// Filter by the specific branch we're monitoring
		if *run.HeadBranch != branch {
			continue
		}

		workflowName := *run.Name

		if !gc.monitorsWorkflow(workflowName) {
			continue
		}

		hasRuns = true

		// Only the latest run of each workflow counts.
		if seen[workflowName] {
			continue
		}

		seen[workflowName] = true

		// The conclusion is a label, so drop the previous run's series.
		previous := prometheus.Labels{"org": owner, "repo": repo, "workflow": workflowName, "branch": branch}
		gc.metrics.GitHubWorkflowRunStatus.DeletePartialMatch(previous)
		gc.metrics.GitHubWorkflowRunDuration.DeletePartialMatch(previous)

		conclusion := "unknown"
		if run.Conclusion != nil {
			conclusion = *run.Conclusion
		}

		// Set workflow run status metric
		statusValue := gc.getStatusValue(conclusion)
		gc.metrics.GitHubWorkflowRunStatus.With(prometheus.Labels{
			"org":        owner,
			"repo":       repo,
			"workflow":   workflowName,
			"branch":     branch,
			"conclusion": conclusion,
		}).Set(statusValue)

		// Set workflow run duration metric
		if run.RunStartedAt != nil && run.UpdatedAt != nil {
			duration := run.UpdatedAt.Sub(run.RunStartedAt.Time).Seconds()
			gc.metrics.GitHubWorkflowRunDuration.With(prometheus.Labels{
				"org":        owner,
				"repo":       repo,
				"workflow":   workflowName,
				"branch":     branch,
				"conclusion": conclusion,
			}).Set(duration)
		}

		// Update branch status (worst latest run wins)
		if statusValue < branchStatus {
			branchStatus = statusValue
		}
	}

	// Set branch build status metric
	if hasRuns {
		gc.metrics.GitHubBranchBuildStatus.With(prometheus.Labels{
			"org":    owner,
			"repo":   repo,
			"branch": branch,
		}).Set(branchStatus)
	}

	// Get check runs for the branch
	if err := gc.collectCheckRuns(ctx, owner, repo, branch); err != nil {
		if errors.Is(err, errBranchNotFound) {
			return errBranchNotFound
		}

		slog.Error("Failed to collect check runs", "owner", owner, "repo", repo, "branch", branch, "error", err)
	}

	return nil
}

// collectCheckRuns collects check run status for a specific branch
func (gc *GitHubCollector) collectCheckRuns(ctx context.Context, owner, repo, branch string) error {
	// Wait for rate limiter
	if err := gc.limiter.Wait(ctx); err != nil {
		return fmt.Errorf("rate limiter error: %w", err)
	}

	// Get check runs for the branch
	checkRuns, resp, err := gc.client.Checks.ListCheckRunsForRef(ctx, owner, repo, branch, &github.ListCheckRunsOptions{
		ListOptions: github.ListOptions{
			PerPage: 100,
		},
	})
	if err != nil {
		var githubErr *github.ErrorResponse
		if errors.As(err, &githubErr) && githubErr.Response.StatusCode == http.StatusUnprocessableEntity {
			return errBranchNotFound
		}

		return fmt.Errorf("failed to get check runs for branch %s: %w", branch, err)
	}

	// Update API call metrics
	if resp != nil {
		gc.metrics.GitHubAPICallsTotal.With(prometheus.Labels{
			"endpoint": "check_runs",
			"status":   fmt.Sprintf("%d", resp.StatusCode),
		}).Inc()
	}

	// Process check runs
	for _, checkRun := range checkRuns.CheckRuns {
		if checkRun.Name == nil {
			continue
		}

		checkName := *checkRun.Name

		conclusion := "unknown"
		if checkRun.Conclusion != nil {
			conclusion = *checkRun.Conclusion
		}

		gc.metrics.GitHubCheckRunStatus.DeletePartialMatch(prometheus.Labels{
			"org": owner, "repo": repo, "check_name": checkName, "branch": branch,
		})

		// Set check run status metric
		statusValue := gc.getStatusValue(conclusion)
		gc.metrics.GitHubCheckRunStatus.With(prometheus.Labels{
			"org":        owner,
			"repo":       repo,
			"check_name": checkName,
			"branch":     branch,
			"conclusion": conclusion,
		}).Set(statusValue)
	}

	return nil
}

// getStatusValue converts GitHub status/conclusion to numeric value
func (gc *GitHubCollector) getStatusValue(conclusion string) float64 {
	switch conclusion {
	case "success":
		return 1.0
	case "failure", "cancelled", "timed_out":
		return 0.0
	case "pending", "in_progress", "queued":
		return 2.0
	case "skipped", "neutral":
		return 3.0
	default:
		return 2.0 // Default to pending for unknown statuses
	}
}

// Stop stops the collector
func (gc *GitHubCollector) Stop() {
	// No cleanup needed for GitHub collector
}
