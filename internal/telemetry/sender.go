package telemetry

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strconv"
	"sync"
	"time"

	storage "github.com/discohaus/discopanel/internal/db"
	"github.com/discohaus/discopanel/internal/diagnostics"
	"github.com/discohaus/discopanel/internal/docker"
	"github.com/discohaus/discopanel/pkg/config"
	"github.com/discohaus/discopanel/pkg/hub"
	"github.com/discohaus/discopanel/pkg/logger"
	v1 "github.com/discohaus/discopanel/pkg/proto/discopanel/v1"
	"gorm.io/gorm"
)

// Process start time used to compute uptime
var processStart = time.Now()

// System setting key storing telemetry opt-in state
const enabledSettingKey = "telemetry.enabled"

// Returned when toggling telemetry on a hosted panel
var ErrManaged = errors.New("telemetry is managed by discohaus on a hosted panel")

// Returned when telemetry is locked off in config
var ErrConfigDisabled = errors.New("telemetry.enabled is false in the config, the switch is locked")

// Sends periodic heartbeats and caches the latest hub response
type Sender struct {
	store  *storage.Store
	docker *docker.Client
	cfg    *config.Config
	diag   *diagnostics.Runner
	log    *logger.Logger

	mu        sync.Mutex
	enabled   bool
	last      *hub.HeartbeatResponse
	lastAt    time.Time
	lastErr   error
	successes int
	failures  int
	lastWarn  time.Time

	// Wakes background loop after enabled state changes
	wake      chan struct{}
	stop      chan struct{}
	done      chan struct{}
	startOnce sync.Once
	stopOnce  sync.Once
}

// Creates telemetry sender without starting background loop
func New(store *storage.Store, dockerClient *docker.Client, cfg *config.Config, diag *diagnostics.Runner, log *logger.Logger) *Sender {
	s := &Sender{
		store:  store,
		docker: dockerClient,
		cfg:    cfg,
		diag:   diag,
		log:    log,
		wake:   make(chan struct{}, 1),
		stop:   make(chan struct{}),
		done:   make(chan struct{}),
	}
	s.enabled = s.loadEnabled()
	return s
}

// Loads persisted telemetry state with hosted and config overrides
func (s *Sender) loadEnabled() bool {
	if hub.Hosted() {
		return true
	}
	if !s.cfg.Telemetry.Enabled {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	row, err := s.store.GetSystemSetting(ctx, enabledSettingKey)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return true
	}
	if err != nil {
		s.log.Error("Telemetry setting unreadable, heartbeat stays on: %v", err)
		return true
	}
	return row.Value != "false"
}

// Reports whether telemetry heartbeats are currently enabled
func (s *Sender) Enabled() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.enabled
}

// Reports whether telemetry is managed by a hosted deployment
func (s *Sender) Managed() bool {
	return hub.Hosted()
}

// Reports whether telemetry is disabled via config file
func (s *Sender) ConfigDisabled() bool {
	return !hub.Hosted() && !s.cfg.Telemetry.Enabled
}

// Saves telemetry preference and triggers immediate send when enabled
func (s *Sender) SetEnabled(ctx context.Context, on bool) error {
	if hub.Hosted() {
		return ErrManaged
	}
	if !s.cfg.Telemetry.Enabled {
		return ErrConfigDisabled
	}
	value := "false"
	if on {
		value = "true"
	}
	if err := s.store.UpdateSystemSetting(ctx, &v1.SystemSetting{Key: enabledSettingKey, Value: value}); err != nil {
		return fmt.Errorf("persist %s: %w", enabledSettingKey, err)
	}
	s.mu.Lock()
	changed := s.enabled != on
	s.enabled = on
	s.mu.Unlock()
	if changed {
		s.log.Info("Telemetry heartbeat turned %s", map[bool]string{true: "on", false: "off"}[on])
		select {
		case s.wake <- struct{}{}:
		default:
		}
	}
	return nil
}

// Starts background heartbeat loop once
func (s *Sender) Start() {
	s.startOnce.Do(func() { go s.loop() })
}

// Stops heartbeat loop and waits for shutdown
func (s *Sender) Stop() {
	s.stopOnce.Do(func() {
		close(s.stop)
		s.startOnce.Do(func() { close(s.done) })
		<-s.done
	})
}

// Returns last hub response, timestamp, and latest attempt error
func (s *Sender) LastHeartbeat() (*hub.HeartbeatResponse, time.Time, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.last, s.lastAt, s.lastErr
}

// Runs periodic heartbeats until stopped
func (s *Sender) loop() {
	defer close(s.done)
	delay := FirstDelay
	for {
		if !s.Enabled() {
			select {
			case <-s.stop:
				return
			case <-s.wake:
			}
			// Send immediately after being re-enabled
			delay = 0
			continue
		}
		timer := time.NewTimer(delay)
		select {
		case <-s.stop:
			timer.Stop()
			return
		case <-s.wake:
			timer.Stop()
			continue
		case <-timer.C:
		}
		ctx, cancel := context.WithTimeout(context.Background(), beatTimeout)
		resp, err := s.beat(ctx)
		cancel()
		delay = s.record(resp, err)
	}
}

// Records heartbeat outcome and returns next wait duration
func (s *Sender) record(resp *hub.HeartbeatResponse, err error) time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastErr = err
	if err == nil {
		s.last = resp
		s.lastAt = time.Now()
		s.failures = 0
		s.successes++
		delay := NextDelay(resp)
		if s.successes == 1 {
			s.log.Info("Telemetry heartbeat reached %s, next in %s", hub.SupportBase(), delay)
		}
		return delay
	}
	s.failures++
	delay := RetryDelay(s.failures, err)
	if s.failures == 1 || time.Since(s.lastWarn) >= warnEvery {
		s.lastWarn = time.Now()
		if he := hub.AsError(err); he != nil && he.Paused() {
			s.log.Warn("Telemetry heartbeat: %s has paused telemetry, next attempt in %s", hub.SupportBase(), delay)
		} else {
			s.log.Warn("Telemetry heartbeat to %s failed (attempt %d): %v, retrying in %s", hub.SupportBase(), s.failures, err, delay)
		}
	}
	return delay
}

// Collects current facts and sends one heartbeat
func (s *Sender) beat(ctx context.Context) (*hub.HeartbeatResponse, error) {
	facts, err := s.Facts(ctx)
	if err != nil {
		return nil, err
	}
	return hub.Heartbeat(ctx, BuildPayload(facts))
}

// Collects current panel facts for a heartbeat payload
func (s *Sender) Facts(ctx context.Context) (Facts, error) {
	port, err := strconv.Atoi(s.cfg.Server.Port)
	if err != nil {
		return Facts{}, fmt.Errorf("server.port %q is not a number", s.cfg.Server.Port)
	}
	servers, err := s.store.ListServers(ctx)
	if err != nil {
		return Facts{}, fmt.Errorf("list servers: %w", err)
	}
	modules, err := s.store.ListModules(ctx)
	if err != nil {
		return Facts{}, fmt.Errorf("list modules: %w", err)
	}
	// Continue without Docker version if daemon is unreachable
	dockerVersion, err := s.docker.ServerVersion(ctx)
	if err != nil {
		dockerVersion = ""
	}
	images := make([]string, 0, len(servers))
	for _, server := range servers {
		if ref, err := s.docker.DesiredImage(server); err == nil {
			images = append(images, ref)
		}
	}
	report, _ := s.diag.Last()
	return Facts{
		InstallID:     hub.InstallID(),
		Version:       config.ResolvedVersion(),
		OS:            runtime.GOOS,
		Arch:          runtime.GOARCH,
		DockerVersion: dockerVersion,
		Servers:       servers,
		Modules:       modules,
		RuntimeImages: images,
		Report:        report,
		PanelPort:     port,
		Uptime:        time.Since(processStart),
	}, nil
}
