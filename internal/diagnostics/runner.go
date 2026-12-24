// Runs panel health checks and release version checks
package diagnostics

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"

	db "github.com/discohaus/discopanel/internal/db"
	"github.com/discohaus/discopanel/internal/docker"
	"github.com/discohaus/discopanel/internal/proxy"
	"github.com/discohaus/discopanel/pkg/config"
	"github.com/discohaus/discopanel/pkg/hub"
	"github.com/discohaus/discopanel/pkg/logger"
	v1 "github.com/discohaus/discopanel/pkg/proto/discopanel/v1"
	"github.com/docker/docker/api/types/container"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Trigger labels identifying what started a diagnostic run
const (
	TriggerStartup = "startup"
	TriggerManual  = "manual"
	TriggerBundle  = "bundle"
)

// System setting key storing latest diagnostic report JSON
const reportSettingKey = "diagnostics.last_report"

// Timeout and startup delay limits for diagnostic runs
const (
	runBudget    = 60 * time.Second
	checkBudget  = 15 * time.Second
	startupDelay = 3 * time.Second
)

// Documentation URLs referenced in check remedies
const (
	docsBase            = "https://docs.discopanel.app"
	docsTroubleshooting = docsBase + "/troubleshooting/"
	docsConfiguration   = docsBase + "/configuration/"
	docsProxy           = docsBase + "/guides/proxy/"
	docsModpacks        = docsBase + "/guides/modpacks/"
	docsTLS             = docsBase + "/guides/tls/"
	docsOIDC            = docsBase + "/configuration/"
	docsFAQ             = docsBase + "/faq/"
	docsModules         = docsBase + "/guides/modules/"
)

// Coordinates diagnostic runs, persisted reports, and release checks
type Runner struct {
	store   *db.Store
	docker  *docker.Client
	cfg     *config.Config
	proxy   *proxy.Manager
	log     *logger.Logger
	version string
	http    *http.Client

	mu       sync.Mutex
	last     *v1.DiagnosticReport
	inflight chan struct{}

	versionMu   sync.Mutex
	versionRes  *v1.GetVersionStatusResponse
	versionAt   time.Time
	versionBusy bool
	// Provides hub release data when telemetry is enabled
	releases ReleaseSource
	// Panel OIDC client checked by auth.oidc diagnostic
	oidc OIDCSource

	stop     chan struct{}
	stopOnce sync.Once
}

// Creates diagnostics runner and loads last persisted report
func NewRunner(store *db.Store, dockerClient *docker.Client, cfg *config.Config, proxyManager *proxy.Manager, log *logger.Logger) *Runner {
	r := &Runner{
		store:   store,
		docker:  dockerClient,
		cfg:     cfg,
		proxy:   proxyManager,
		log:     log,
		version: config.ResolvedVersion(),
		http: &http.Client{
			Timeout:   10 * time.Second,
			Transport: hub.Transport(nil),
			// Limit probe redirects to at most one hop
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= 2 {
					return http.ErrUseLastResponse
				}
				return nil
			},
		},
		stop: make(chan struct{}),
	}
	r.loadPersisted()
	return r
}

// Provides latest hub heartbeat status for release checks
type ReleaseSource interface {
	// Reports whether telemetry heartbeats are enabled
	Enabled() bool
	// Returns latest heartbeat response, timestamp, and error
	LastHeartbeat() (*hub.HeartbeatResponse, time.Time, error)
}

// Reports whether telemetry release source is active
func (r *Runner) telemetryOn() bool {
	r.versionMu.Lock()
	src := r.releases
	r.versionMu.Unlock()
	return src != nil && src.Enabled()
}

// Attaches telemetry heartbeat source for release checks
func (r *Runner) SetReleaseSource(src ReleaseSource) {
	r.versionMu.Lock()
	r.releases = src
	r.versionMu.Unlock()
}

// Exposes panel OIDC discovery state for diagnostics
type OIDCSource interface {
	// Reports whether OIDC discovery completed
	Ready() bool
	// Initializes OIDC provider if not ready
	EnsureProvider(ctx context.Context) error
}

// Attaches OIDC handler for provider readiness checks
func (r *Runner) SetOIDCSource(src OIDCSource) {
	r.versionMu.Lock()
	r.oidc = src
	r.versionMu.Unlock()
}

// Returns attached OIDC source or nil
func (r *Runner) oidcSource() OIDCSource {
	r.versionMu.Lock()
	defer r.versionMu.Unlock()
	return r.oidc
}

// Starts release check loop and optional startup diagnostics
func (r *Runner) Start() {
	go r.versionLoop()
	if !r.cfg.Diagnostics.RunOnStartup {
		r.log.Info("Startup diagnostics disabled by configuration")
		return
	}
	go func() {
		// Wait briefly for listeners and modules to initialize
		select {
		case <-time.After(startupDelay):
		case <-r.stop:
			return
		}
		if _, err := r.Run(context.Background(), TriggerStartup); err != nil {
			r.log.Error("Startup diagnostics failed: %v", err)
		}
	}()
}

// Stops background diagnostic and release loops
func (r *Runner) Stop() {
	r.stopOnce.Do(func() { close(r.stop) })
}

// Returns latest report and whether a run is active
func (r *Runner) Last() (*v1.DiagnosticReport, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.last, r.inflight != nil
}

// Runs or joins diagnostics and waits until completion
func (r *Runner) Run(ctx context.Context, trigger string) (*v1.DiagnosticReport, error) {
	return r.await(ctx, r.launch(trigger))
}

// Starts or joins a diagnostic run asynchronously
func (r *Runner) Launch(trigger string) {
	r.launch(trigger)
}

// Starts or joins a run, returning completion channel
func (r *Runner) launch(trigger string) chan struct{} {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.inflight != nil {
		return r.inflight
	}
	done := make(chan struct{})
	r.inflight = done

	go func() {
		report := r.execute(trigger)
		r.mu.Lock()
		r.last = report
		r.inflight = nil
		r.mu.Unlock()
		r.persist(report)
		r.logSummary(report)
		close(done)
	}()
	return done
}

// Returns cached report within maxAge or runs fresh checks
func (r *Runner) Fresh(ctx context.Context, maxAge time.Duration, trigger string) (*v1.DiagnosticReport, error) {
	r.mu.Lock()
	last := r.last
	r.mu.Unlock()
	if last != nil && last.FinishedAt != nil && time.Since(last.FinishedAt.AsTime()) < maxAge {
		return last, nil
	}
	return r.Run(ctx, trigger)
}

// Waits for run completion or context cancellation
func (r *Runner) await(ctx context.Context, done chan struct{}) (*v1.DiagnosticReport, error) {
	select {
	case <-done:
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.last == nil {
			return nil, errors.New("diagnostics produced no report")
		}
		return r.last, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Metadata and handler for one diagnostic check
type spec struct {
	id       string
	category v1.DiagnosticCategory
	title    string
	timeout  time.Duration
	// Skip check when condition returns false
	when func() bool
	run  func(ctx context.Context, c *check)
}

// Shared cached probes within one diagnostic run
type runState struct {
	selfOnce sync.Once
	self     *container.InspectResponse
	selfErr  error

	pingOnce sync.Once
	pingErr  error

	imageOnce sync.Once
	image     string
	imageErr  error
}

// Runs all enabled checks in parallel and builds report
func (r *Runner) execute(trigger string) *v1.DiagnosticReport {
	ctx, cancel := context.WithTimeout(context.Background(), runBudget)
	defer cancel()

	started := time.Now()
	specs := slices.DeleteFunc(r.specs(), func(sp spec) bool { return sp.when != nil && !sp.when() })
	state := &runState{}
	results := make([]*v1.DiagnosticCheck, len(specs))
	var wg sync.WaitGroup
	for i, sp := range specs {
		wg.Go(func() {
			results[i] = r.runOne(ctx, state, sp)
		})
	}
	wg.Wait()

	slices.SortStableFunc(results, func(a, b *v1.DiagnosticCheck) int {
		if a.Category != b.Category {
			return int(a.Category) - int(b.Category)
		}
		return strings.Compare(a.Id, b.Id)
	})

	report := &v1.DiagnosticReport{
		StartedAt:  timestamppb.New(started),
		FinishedAt: timestamppb.Now(),
		Trigger:    trigger,
		Version:    r.version,
		Checks:     results,
	}
	for _, c := range results {
		switch c.Severity {
		case v1.DiagnosticSeverity_DIAGNOSTIC_SEVERITY_PASS:
			report.PassCount++
		case v1.DiagnosticSeverity_DIAGNOSTIC_SEVERITY_INFO:
			report.InfoCount++
		case v1.DiagnosticSeverity_DIAGNOSTIC_SEVERITY_WARN:
			report.WarnCount++
		case v1.DiagnosticSeverity_DIAGNOSTIC_SEVERITY_FAIL:
			report.FailCount++
		default:
			report.SkipCount++
		}
	}
	return report
}

// Runs one check with timeout and panic recovery
func (r *Runner) runOne(ctx context.Context, state *runState, sp spec) *v1.DiagnosticCheck {
	timeout := sp.timeout
	if timeout <= 0 {
		timeout = checkBudget
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	c := &check{runner: r, state: state, facts: map[string]string{}}
	started := time.Now()
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() {
			if rec := recover(); rec != nil {
				r.log.Error("Diagnostic %s panicked: %v\n%s", sp.id, rec, debug.Stack())
				c.reset()
				c.fail("Check crashed: %v", rec)
			}
		}()
		sp.run(cctx, c)
	}()
	select {
	case <-done:
	case <-cctx.Done():
		// Discard slow check output after timeout
		c = &check{runner: r, state: state, facts: map[string]string{}}
		c.skip("Timed out after %s", timeout.Round(time.Second))
	}

	out := c.proto()
	out.Id = sp.id
	out.Category = sp.category
	out.Title = sp.title
	out.DurationMs = time.Since(started).Milliseconds()
	if out.Severity == v1.DiagnosticSeverity_DIAGNOSTIC_SEVERITY_UNSPECIFIED {
		out.Severity = v1.DiagnosticSeverity_DIAGNOSTIC_SEVERITY_INFO
		if out.Summary == "" {
			out.Summary = "No verdict"
		}
	}
	return out
}

// Saves diagnostic report JSON to system settings
func (r *Runner) persist(report *v1.DiagnosticReport) {
	raw, err := protojson.Marshal(report)
	if err != nil {
		r.log.Error("Failed to encode diagnostics report: %v", err)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	row := &v1.SystemSetting{Key: reportSettingKey, Value: string(raw)}
	if err := r.store.UpdateSystemSetting(ctx, row); err != nil {
		r.log.Error("Failed to persist diagnostics report: %v", err)
	}
}

// Loads previously saved diagnostic report from database
func (r *Runner) loadPersisted() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	row, err := r.store.GetSystemSetting(ctx, reportSettingKey)
	if err != nil || row.Value == "" {
		return
	}
	var report v1.DiagnosticReport
	if err := protojson.Unmarshal([]byte(row.Value), &report); err != nil {
		r.log.Warn("Ignoring unreadable persisted diagnostics report: %v", err)
		return
	}
	r.mu.Lock()
	r.last = &report
	r.mu.Unlock()
}

// Logs run summary counts and individual warnings or failures
func (r *Runner) logSummary(report *v1.DiagnosticReport) {
	elapsed := report.FinishedAt.AsTime().Sub(report.StartedAt.AsTime()).Round(100 * time.Millisecond)
	r.log.Info("Diagnostics (%s): %d passed, %d info, %d warnings, %d failed, %d skipped in %s",
		report.Trigger, report.PassCount, report.InfoCount, report.WarnCount, report.FailCount, report.SkipCount, elapsed)
	for _, c := range report.Checks {
		line := fmt.Sprintf("Diagnostic [%s] %s: %s", c.Id, c.Title, c.Summary)
		if c.Remedy != "" {
			line += " | fix: " + c.Remedy
		}
		switch c.Severity {
		case v1.DiagnosticSeverity_DIAGNOSTIC_SEVERITY_FAIL:
			r.log.Error("%s", line)
		case v1.DiagnosticSeverity_DIAGNOSTIC_SEVERITY_WARN:
			r.log.Warn("%s", line)
		}
	}
}

// Inspects panel container once per diagnostic run
func (c *check) selfContainer(ctx context.Context) (*container.InspectResponse, error) {
	st := c.state
	st.selfOnce.Do(func() {
		if c.runner.docker == nil {
			st.selfErr = errors.New("docker client unavailable")
			return
		}
		st.self, st.selfErr = c.runner.docker.InspectSelf(ctx)
	})
	return st.self, st.selfErr
}
