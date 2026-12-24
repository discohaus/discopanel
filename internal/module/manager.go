package module

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/discohaus/discopanel/internal/alias"
	"github.com/discohaus/discopanel/internal/command"
	storage "github.com/discohaus/discopanel/internal/db"
	"github.com/discohaus/discopanel/internal/docker"
	"github.com/discohaus/discopanel/internal/proxy"
	"github.com/discohaus/discopanel/pkg/config"
	"github.com/discohaus/discopanel/pkg/logger"
	v1 "github.com/discohaus/discopanel/pkg/proto/discopanel/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Handles the lifecycle of modules
type Manager struct {
	store        *storage.Store
	docker       *docker.Client
	sender       *command.Sender
	config       *config.Config
	proxyManager *proxy.Manager
	logger       *logger.Logger
	logStreamer  *logger.LogStreamer
	tokenMinter  TokenMinter
	mu           sync.Mutex
	running      bool
}

// Mints scoped API tokens for module containers
type TokenMinter interface {
	GenerateModuleToken(ctx context.Context, userID, moduleName, moduleID, role string) (string, *v1.ApiToken, error)
}

// Creates a new module manager
func NewManager(store *storage.Store, docker *docker.Client, sender *command.Sender, cfg *config.Config, proxyManager *proxy.Manager, log *logger.Logger) *Manager {
	return &Manager{
		store:        store,
		docker:       docker,
		sender:       sender,
		config:       cfg,
		proxyManager: proxyManager,
		logger:       log,
	}
}

// Sets the module token minter
func (m *Manager) SetTokenMinter(minter TokenMinter) {
	m.tokenMinter = minter
}

// Sets log streamer for module containers
func (m *Manager) SetLogStreamer(streamer *logger.LogStreamer) {
	m.logStreamer = streamer
}

// Starts module manager and seeds built-in templates
func (m *Manager) Start() error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.running {
		return nil
	}

	if !m.config.Module.Enabled {
		m.logger.Info("Module system is disabled in configuration")
		return nil
	}

	if err := InitBuiltinTemplates(m.store); err != nil {
		m.logger.Error("Failed to initialize built-in module templates: %v", err)
	}

	m.running = true
	m.logger.Info("Module manager started")

	// Seed and start panel-level global modules
	go m.seedGlobalModules()
	return nil
}

// Seeds all built-in global module instances
func (m *Manager) seedGlobalModules() {
	if m.config.Module.DoctorEnabled {
		m.seedGlobalModule(doctorInstance(m.config))
	}
	m.seedGlobalModule(botInstance())
}

// Creates a global module if missing and starts it
func (m *Manager) seedGlobalModule(seed *v1.Module) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	modules, err := m.store.ListModules(ctx)
	if err != nil {
		m.logger.Error("%s seed: failed to list modules: %v", seed.Name, err)
		return
	}
	var module *v1.Module
	for _, mod := range modules {
		if mod.TemplateId == seed.TemplateId {
			module = mod
			break
		}
	}

	if module == nil {
		// Reassign default port if it is already taken
		if m.proxyManager != nil && len(seed.Ports) > 0 {
			owner := proxy.NetOwner{Kind: proxy.OwnerModule, ID: seed.Id}
			probe := &v1.Module{Id: owner.ID, Ports: seed.Ports}
			if err := m.proxyManager.ValidateNetwork(ctx, owner, m.proxyManager.ModuleNetRequests(ctx, probe, nil)); err != nil {
				free, ferr := m.AllocateModulePortExcluding(ctx, seed.Ports[0].Protocol, nil)
				if ferr != nil {
					m.logger.Error("%s seed: no free port: %v", seed.Name, ferr)
					return
				}
				seed.Ports[0].HostPort = int32(free)
			}
		}
		if err := m.store.CreateModule(ctx, seed); err != nil {
			m.logger.Error("%s seed: failed to create module: %v", seed.Name, err)
			return
		}
		m.logger.Info("Seeded the global %s module", seed.Name)
		module = seed
	}

	// Respect user disabling auto-start for this module
	if !module.AutoStart {
		return
	}
	if err := m.StartModule(ctx, module.Id); err != nil {
		m.logger.Error("%s seed: failed to start module: %v", seed.Name, err)
	}
}

// Gracefully stops all managed modules
func (m *Manager) Stop() error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if !m.running {
		return nil
	}

	ctx := context.Background()
	modules, err := m.store.ListModules(ctx)
	if err != nil {
		m.logger.Error("Failed to list modules for shutdown: %v", err)
	} else {
		for _, module := range modules {
			if module.Detached {
				m.logger.Info("Skipping shutdown of detached module: %s", module.Name)
				continue
			}

			if module.Status == v1.ModuleStatus_MODULE_STATUS_RUNNING {
				m.logger.Info("Stopping module: %s", module.Name)
				if err := m.StopModule(ctx, module.Id); err != nil {
					m.logger.Error("Failed to stop module %s: %v", module.Name, err)
				}
			}
		}
	}

	m.running = false
	m.logger.Info("Module manager stopped")
	return nil
}

// Creates a container and optionally starts the module
func (m *Manager) CreateAndStartModule(ctx context.Context, moduleID string, startImmediately bool) error {
	module, err := m.store.GetModule(ctx, moduleID)
	if err != nil {
		return fmt.Errorf("failed to get module: %w", err)
	}

	template, err := m.store.GetModuleTemplate(ctx, module.TemplateId)
	if err != nil {
		return fmt.Errorf("failed to get module template: %w", err)
	}

	// Global modules have no parent server
	var server *v1.Server
	if module.ServerId != "" {
		server, err = m.loadServer(ctx, module.ServerId)
		if err != nil {
			return fmt.Errorf("failed to get server: %w", err)
		}
	}

	// Mint a fresh API token for container env
	if m.tokenMinter == nil {
		return fmt.Errorf("module %s requires an api token but minter is not ready", module.Name)
	}
	if module.TokenId != "" {
		if err := m.store.DeleteApiToken(ctx, module.TokenId); err != nil {
			m.logger.Warn("Failed to delete stale module token: %v", err)
		}
	}
	plaintext, token, err := m.tokenMinter.GenerateModuleToken(ctx, module.CreatedByUserId, module.Name, module.Id, moduleTokenRole(template))
	if err != nil {
		return fmt.Errorf("failed to mint module token: %w", err)
	}
	module.TokenId = token.Id
	module.TokenPlaintext = plaintext

	module.Status = v1.ModuleStatus_MODULE_STATUS_CREATING
	if err := m.store.UpdateModule(ctx, module); err != nil {
		return fmt.Errorf("failed to update module status: %w", err)
	}

	var serverConfig *v1.ServerProperties
	if server != nil {
		serverConfig, _ = m.store.GetServerProperties(ctx, server.Id)
	}

	containerID, err := m.docker.CreateModuleContainer(ctx, module, template, server, serverConfig, m.config, m.siblingModules(ctx, module))
	if err != nil {
		module.Status = v1.ModuleStatus_MODULE_STATUS_ERROR
		m.store.UpdateModule(ctx, module)
		return fmt.Errorf("failed to create module container: %w", err)
	}

	module.ContainerId = containerID
	module.Status = v1.ModuleStatus_MODULE_STATUS_STOPPED
	if err := m.store.UpdateModule(ctx, module); err != nil {
		return fmt.Errorf("failed to update module with container ID: %w", err)
	}

	m.logger.Info("Created module container %s for module %s", containerID[:12], module.Name)

	if startImmediately {
		return m.StartModule(ctx, moduleID)
	}

	return nil
}

// Returns token role from template metadata or default
func moduleTokenRole(template *v1.ModuleTemplate) string {
	if role := template.Metadata["module_role"]; role != "" {
		return role
	}
	return "module"
}

// Reports whether module is missing a valid API token
func (m *Manager) moduleTokenMissing(ctx context.Context, module *v1.Module) bool {
	if m.tokenMinter == nil {
		return false
	}
	if module.TokenId == "" {
		return true
	}
	_, err := m.store.GetApiToken(ctx, module.TokenId)
	return err != nil
}

// Recreates all live module containers with fresh API tokens
func (m *Manager) ReissueTokens(ctx context.Context) error {
	modules, err := m.store.ListModules(ctx)
	if err != nil {
		return fmt.Errorf("failed to list modules: %w", err)
	}
	var errs []error
	for _, module := range modules {
		if module.ContainerId == "" {
			continue
		}
		// Missing containers will mint a token on next start
		if _, err := m.docker.GetContainerStatus(ctx, module.ContainerId); err != nil {
			m.logger.Info("Module %s has no container to rebuild, token mints on next start", module.Name)
			continue
		}
		if err := m.RecreateModule(ctx, module.Id); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", module.Name, err))
			continue
		}
		m.logger.Info("Reissued token to module %s", module.Name)
	}
	return errors.Join(errs...)
}

// Loads server record with computed proxy ports
func (m *Manager) loadServer(ctx context.Context, serverID string) (*v1.Server, error) {
	server, err := m.store.GetServer(ctx, serverID)
	if err != nil {
		return nil, err
	}
	if err := m.store.HydrateProxyPorts(ctx, server); err != nil {
		return nil, err
	}
	return server, nil
}

// Maps sibling modules by name for alias resolution
func (m *Manager) siblingModules(ctx context.Context, module *v1.Module) map[string]*v1.Module {
	siblings := make(map[string]*v1.Module)
	serverModules, err := m.store.ListServerModules(ctx, module.ServerId)
	if err == nil {
		for _, sibling := range serverModules {
			if sibling.Id != module.Id {
				siblings[sibling.Name] = sibling
			}
		}
	}
	return siblings
}

// Returns an error if deny-severity config checks fail
func (m *Manager) GateModuleConfig(ctx context.Context, module *v1.Module, template *v1.ModuleTemplate) error {
	if len(template.ConfigFields) == 0 {
		return nil
	}
	aliasCtx := alias.NewContext()
	aliasCtx.Config = m.config
	aliasCtx.Module = module
	if module.ServerId != "" {
		if server, err := m.loadServer(ctx, module.ServerId); err == nil {
			aliasCtx.Server = server
			if props, err := m.store.GetServerProperties(ctx, module.ServerId); err == nil {
				aliasCtx.ServerProperties = props
			}
		}
	}
	aliasCtx.Modules = m.siblingModules(ctx, module)
	return DenyError(ValidateConfigFields(template.ConfigFields, module.EnvOverrides, aliasCtx))
}

// Reports whether container config hash differs from current settings
func (m *Manager) NeedsRecreate(ctx context.Context, moduleID string) (bool, error) {
	module, err := m.store.GetModule(ctx, moduleID)
	if err != nil {
		return false, err
	}
	if module.ContainerId == "" {
		return false, nil
	}
	template, err := m.store.GetModuleTemplate(ctx, module.TemplateId)
	if err != nil {
		return false, err
	}
	var server *v1.Server
	var serverConfig *v1.ServerProperties
	if module.ServerId != "" {
		server, err = m.loadServer(ctx, module.ServerId)
		if err != nil {
			return false, err
		}
		serverConfig, _ = m.store.GetServerProperties(ctx, module.ServerId)
	}
	current, err := m.docker.ModuleContainerConfigHash(ctx, module.ContainerId)
	if err != nil {
		return false, err
	}
	desired := m.docker.DesiredModuleConfigHash(module, template, server, serverConfig, m.config, m.siblingModules(ctx, module))
	return current != desired, nil
}

// Validates module bind mounts using parent server context
func (m *Manager) checkBinds(ctx context.Context, module *v1.Module) error {
	var server *v1.Server
	var serverConfig *v1.ServerProperties
	if module.ServerId != "" {
		loaded, err := m.loadServer(ctx, module.ServerId)
		if err != nil {
			return fmt.Errorf("failed to get server: %w", err)
		}
		server = loaded
		serverConfig, _ = m.store.GetServerProperties(ctx, server.Id)
	}
	return m.docker.CheckModuleBinds(module, server, serverConfig, m.config, m.siblingModules(ctx, module))
}

// Starts an existing module container
func (m *Manager) StartModule(ctx context.Context, moduleID string) error {
	module, err := m.store.GetModule(ctx, moduleID)
	if err != nil {
		return fmt.Errorf("failed to get module: %w", err)
	}

	if module.ContainerId == "" {
		return m.CreateAndStartModule(ctx, moduleID, true)
	}

	_, err = m.docker.GetContainerStatus(ctx, module.ContainerId)
	if err != nil {
		m.logger.Info("Container for module %s no longer exists, recreating", module.Name)
		module.ContainerId = ""
		if err := m.store.UpdateModule(ctx, module); err != nil {
			return fmt.Errorf("failed to clear module container ID: %w", err)
		}
		return m.CreateAndStartModule(ctx, moduleID, true)
	}

	// Recreate container if config hash drifted
	stale, err := m.NeedsRecreate(ctx, moduleID)
	if err != nil {
		m.logger.Warn("Failed to check config drift for module %s: %v", module.Name, err)
	}
	if stale {
		m.logger.Info("Container for module %s has stale config, recreating", module.Name)
	}

	// Recreate container if its API token is missing
	if !stale && m.moduleTokenMissing(ctx, module) {
		m.logger.Info("Container for module %s has no api token, recreating", module.Name)
		stale = true
	}
	if stale {
		if err := m.docker.RemoveContainer(ctx, module.ContainerId); err != nil {
			m.logger.Error("Failed to remove stale module container: %v", err)
		}
		module.ContainerId = ""
		if err := m.store.UpdateModule(ctx, module); err != nil {
			return fmt.Errorf("failed to clear module container ID: %w", err)
		}
		return m.CreateAndStartModule(ctx, moduleID, true)
	}

	if err := m.startDependencies(ctx, module); err != nil {
		return fmt.Errorf("failed to start dependencies: %w", err)
	}

	module.Status = v1.ModuleStatus_MODULE_STATUS_STARTING
	if err := m.store.UpdateModule(ctx, module); err != nil {
		return fmt.Errorf("failed to update module status: %w", err)
	}

	// Revalidate bind mounts before starting reused container
	if err := m.checkBinds(ctx, module); err != nil {
		module.Status = v1.ModuleStatus_MODULE_STATUS_ERROR
		m.store.UpdateModule(ctx, module)
		return err
	}

	if err := m.docker.StartContainer(ctx, module.ContainerId); err != nil {
		module.Status = v1.ModuleStatus_MODULE_STATUS_ERROR
		m.store.UpdateModule(ctx, module)
		return fmt.Errorf("failed to start module container: %w", err)
	}

	if m.logStreamer != nil {
		if err := m.logStreamer.StartStreaming(module.Id, module.ContainerId); err != nil {
			m.logger.Warn("Failed to start log streaming for module %s: %v", module.Name, err)
		}
	}

	module.Status = v1.ModuleStatus_MODULE_STATUS_RUNNING
	module.LastStarted = timestamppb.Now()
	if err := m.store.UpdateModule(ctx, module); err != nil {
		return fmt.Errorf("failed to update module status: %w", err)
	}

	// Sync proxy routes for the started module
	if m.proxyManager != nil {
		if err := m.proxyManager.SyncListeners(ctx); err != nil {
			m.logger.Error("Failed to sync routes after starting %s: %v", module.Name, err)
		}
	}

	m.logger.Info("Started module: %s", module.Name)

	if module.InitCommand != "" {
		go m.runInitCommand(module.Id)
	}

	return nil
}

// Executes the module's init command after an optional delay
func (m *Manager) runInitCommand(moduleID string) {
	ctx := context.Background()

	module, err := m.store.GetModule(ctx, moduleID)
	if err != nil {
		m.logger.Error("Init command: failed to get module %s: %v", moduleID, err)
		return
	}

	if module.InitCommandDelay > 0 {
		m.logger.Info("Init command: waiting %ds before executing for module %s", module.InitCommandDelay, module.Name)
		time.Sleep(time.Duration(module.InitCommandDelay) * time.Second)
	}

	status, err := m.GetModuleStatus(ctx, moduleID)
	if err != nil || status != v1.ModuleStatus_MODULE_STATUS_RUNNING {
		m.logger.Warn("Init command: module %s is no longer running, skipping", module.Name)
		return
	}

	m.logger.Info("Init command: executing for module %s: %s", module.Name, module.InitCommand)
	stdout, stderr, err := m.docker.Exec(ctx, module.ContainerId, []string{"sh", "-c", module.InitCommand})
	if err != nil {
		m.logger.Error("Init command: failed for module %s: %v", module.Name, err)
		return
	}
	if stdout != "" {
		m.logger.Info("Init command: output for module %s: %s", module.Name, stdout)
	}
	if stderr != "" {
		m.logger.Warn("Init command: stderr for module %s: %s", module.Name, stderr)
	}

	if module.RestartAfterInit {
		m.logger.Info("Init command: restarting module %s after init", module.Name)
		// Revalidate bind mounts before restarting container
		if err := m.checkBinds(ctx, module); err != nil {
			m.logger.Error("Init command: not restarting module %s: %v", module.Name, err)
			return
		}
		if err := m.docker.RestartContainer(ctx, module.ContainerId, 5*time.Second); err != nil {
			m.logger.Error("Init command: failed to restart module %s: %v", module.Name, err)
		}
	}
}

// Starts and waits for module dependencies
func (m *Manager) startDependencies(ctx context.Context, module *v1.Module) error {
	if len(module.Dependencies) == 0 {
		return nil
	}

	for _, dep := range module.Dependencies {
		if dep == nil || dep.ModuleId == "" {
			continue
		}

		depModule, err := m.store.GetModule(ctx, dep.ModuleId)
		if err != nil {
			return fmt.Errorf("dependency module %s not found: %w", dep.ModuleId, err)
		}

		if depModule.Status != v1.ModuleStatus_MODULE_STATUS_RUNNING {
			m.logger.Info("Starting dependency %s for module %s", depModule.Name, module.Name)

			if depModule.ContainerId == "" {
				if err := m.CreateAndStartModule(ctx, dep.ModuleId, true); err != nil {
					return fmt.Errorf("failed to create and start dependency %s: %w", depModule.Name, err)
				}
			} else {
				if err := m.StartModule(ctx, dep.ModuleId); err != nil {
					return fmt.Errorf("failed to start dependency %s: %w", depModule.Name, err)
				}
			}
		}

		if dep.WaitForHealthy {
			timeout := int(dep.TimeoutSeconds)
			if timeout == 0 {
				timeout = 60
			}
			if err := m.waitForHealthy(ctx, dep.ModuleId, timeout); err != nil {
				return fmt.Errorf("dependency %s not healthy: %w", depModule.Name, err)
			}
		}
	}

	return nil
}

// Waits for a module to pass its health check
func (m *Manager) waitForHealthy(ctx context.Context, moduleID string, timeoutSeconds int) error {
	module, err := m.store.GetModule(ctx, moduleID)
	if err != nil {
		return err
	}

	template, err := m.store.GetModuleTemplate(ctx, module.TemplateId)
	if err != nil {
		return err
	}

	// Wait for container running when no health check configured
	if template.HealthCheckPath == "" && template.HealthCheckPort == 0 {
		m.logger.Debug("No health check configured for %s, checking container status", module.Name)
		return m.waitForRunning(ctx, moduleID, timeoutSeconds)
	}
	if err := ValidateHTTPPath(template.HealthCheckPath); err != nil {
		return fmt.Errorf("invalid health check path: %w", err)
	}

	interval := time.Duration(module.HealthCheckInterval) * time.Second
	if interval <= 0 {
		interval = 5 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	timeout := time.After(time.Duration(timeoutSeconds) * time.Second)
	retries := module.HealthCheckRetries
	if retries == 0 {
		retries = 3
	}

	failCount := 0
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timeout:
			return fmt.Errorf("health check timed out after %d seconds", timeoutSeconds)
		case <-ticker.C:
			containerIP, err := m.docker.ContainerIP(ctx, module.ContainerId)
			if err != nil {
				failCount++
				if failCount >= int(retries) {
					return fmt.Errorf("failed to get container IP after %d retries", retries)
				}
				continue
			}

			host := net.JoinHostPort(containerIP, strconv.Itoa(int(template.HealthCheckPort)))
			healthURL := "http://" + host + template.HealthCheckPath
			if m.checkHealth(healthURL, int(module.HealthCheckTimeout)) {
				m.logger.Info("Module %s is healthy", module.Name)
				return nil
			}

			failCount++
			m.logger.Debug("Health check failed for %s (attempt %d/%d)", module.Name, failCount, retries)
			if failCount >= int(retries) {
				return fmt.Errorf("health check failed after %d attempts", retries)
			}
		}
	}
}

// Waits for a module container to reach running state
func (m *Manager) waitForRunning(ctx context.Context, moduleID string, timeoutSeconds int) error {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()

	timeout := time.After(time.Duration(timeoutSeconds) * time.Second)

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timeout:
			return fmt.Errorf("container not running after %d seconds", timeoutSeconds)
		case <-ticker.C:
			status, err := m.GetModuleStatus(ctx, moduleID)
			if err != nil {
				continue
			}
			if status == v1.ModuleStatus_MODULE_STATUS_RUNNING {
				return nil
			}
		}
	}
}

// Validates a relative HTTP path for module probes
func ValidateHTTPPath(p string) error {
	if p == "" {
		return nil
	}
	if !strings.HasPrefix(p, "/") || strings.HasPrefix(p, "//") {
		return errors.New("path must start with a single slash")
	}
	for _, r := range p {
		if r == '@' || r == '\\' || r == '#' || r <= 0x20 || r == 0x7f || unicode.IsSpace(r) {
			return errors.New("path contains invalid characters")
		}
	}
	pathPart, _, _ := strings.Cut(p, "?")
	for _, seg := range strings.Split(pathPart, "/") {
		if seg == ".." {
			return errors.New("path cannot contain parent traversal segments")
		}
	}
	unescaped, err := url.PathUnescape(pathPart)
	if err != nil {
		return errors.New("path contains invalid percent encoding")
	}
	if strings.ContainsAny(unescaped, "@\\\r\n") {
		return errors.New("path contains invalid encoded characters")
	}
	for _, seg := range strings.Split(unescaped, "/") {
		if seg == ".." {
			return errors.New("path cannot contain parent traversal segments")
		}
	}
	parsed, err := url.Parse("http://127.0.0.1:80" + p)
	if err != nil || parsed.Scheme != "http" || parsed.Host != "127.0.0.1:80" || parsed.User != nil {
		return errors.New("path failed URL validation")
	}
	return nil
}

// Performs an HTTP health check without following redirects
func (m *Manager) checkHealth(rawURL string, timeoutSeconds int) bool {
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed.User != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return false
	}
	if timeoutSeconds == 0 {
		timeoutSeconds = 5
	}

	client := &http.Client{
		Timeout: time.Duration(timeoutSeconds) * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	resp, err := client.Get(rawURL)
	if err != nil {
		return false
	}
	defer resp.Body.Close()

	return resp.StatusCode >= 200 && resp.StatusCode < 400
}

// Stops a running module
func (m *Manager) StopModule(ctx context.Context, moduleID string) error {
	module, err := m.store.GetModule(ctx, moduleID)
	if err != nil {
		return fmt.Errorf("failed to get module: %w", err)
	}

	if module.ContainerId == "" {
		return fmt.Errorf("module has no container")
	}

	module.Status = v1.ModuleStatus_MODULE_STATUS_STOPPING
	if err := m.store.UpdateModule(ctx, module); err != nil {
		return fmt.Errorf("failed to update module status: %w", err)
	}

	// Mark error if stop fails so status stays accurate
	if _, err := m.docker.StopContainer(ctx, module.ContainerId, 30); err != nil {
		m.logger.Error("Failed to stop module container: %v", err)
		module.Status = v1.ModuleStatus_MODULE_STATUS_ERROR
		if uerr := m.store.UpdateModule(ctx, module); uerr != nil {
			m.logger.Error("Failed to update module status: %v", uerr)
		}
		return fmt.Errorf("failed to stop module container: %w", err)
	}

	module.Status = v1.ModuleStatus_MODULE_STATUS_STOPPED
	if err := m.store.UpdateModule(ctx, module); err != nil {
		return fmt.Errorf("failed to update module status: %w", err)
	}

	// Remove proxy routes for the stopped module
	if m.proxyManager != nil {
		if err := m.proxyManager.SyncListeners(ctx); err != nil {
			m.logger.Error("Failed to sync routes after stopping %s: %v", module.Name, err)
		}
	}

	m.logger.Info("Stopped module: %s", module.Name)
	return nil
}

// Restarts a module
func (m *Manager) RestartModule(ctx context.Context, moduleID string) error {
	if err := m.StopModule(ctx, moduleID); err != nil {
		return fmt.Errorf("failed to stop module: %w", err)
	}

	time.Sleep(1 * time.Second)

	return m.StartModule(ctx, moduleID)
}

// Recreates a module container
func (m *Manager) RecreateModule(ctx context.Context, moduleID string) error {
	module, err := m.store.GetModule(ctx, moduleID)
	if err != nil {
		return fmt.Errorf("failed to get module: %w", err)
	}

	wasRunning := module.Status == v1.ModuleStatus_MODULE_STATUS_RUNNING

	if wasRunning {
		if err := m.StopModule(ctx, moduleID); err != nil {
			m.logger.Error("Failed to stop module for recreation: %v", err)
		}
	}

	if module.ContainerId != "" {
		if err := m.docker.RemoveContainer(ctx, module.ContainerId); err != nil {
			m.logger.Error("Failed to remove old module container: %v", err)
		}
		module.ContainerId = ""
		m.store.UpdateModule(ctx, module)
	}

	if err := m.CreateAndStartModule(ctx, moduleID, wasRunning); err != nil {
		return fmt.Errorf("failed to recreate module: %w", err)
	}

	return nil
}

// Stops and removes a module and its container
func (m *Manager) DeleteModule(ctx context.Context, moduleID string) error {
	module, err := m.store.GetModule(ctx, moduleID)
	if err != nil {
		return fmt.Errorf("failed to get module: %w", err)
	}

	// Built-in global modules can only be disabled
	if template, terr := m.store.GetModuleTemplate(ctx, module.TemplateId); terr == nil &&
		template.Type == v1.ModuleTemplateType_MODULE_TEMPLATE_TYPE_BUILTIN && module.ServerId == "" {
		return fmt.Errorf("system module %s can only be disabled", module.Name)
	}

	if module.Status == v1.ModuleStatus_MODULE_STATUS_RUNNING {
		if err := m.StopModule(ctx, moduleID); err != nil {
			m.logger.Error("Failed to stop module for deletion: %v", err)
		}
	}

	if module.ContainerId != "" {
		if err := m.docker.RemoveContainer(ctx, module.ContainerId); err != nil {
			m.logger.Error("Failed to remove module container: %v", err)
		}
	}

	if module.TokenId != "" {
		if err := m.store.DeleteApiToken(ctx, module.TokenId); err != nil {
			m.logger.Error("Failed to delete module API token: %v", err)
		}
	}

	if err := m.store.DeleteModule(ctx, moduleID); err != nil {
		return fmt.Errorf("failed to delete module from database: %w", err)
	}

	// Remove proxy routes after deleting module
	if m.proxyManager != nil {
		if err := m.proxyManager.SyncListeners(ctx); err != nil {
			m.logger.Error("Failed to sync routes after deleting %s: %v", module.Name, err)
		}
	}

	// Remove module data directory on delete
	if err := os.RemoveAll(storage.ModuleDataDir(m.config.Storage.DataDir, moduleID)); err != nil {
		m.logger.Error("Failed to remove module data dir: %v", err)
	}

	m.logger.Info("Deleted module: %s", module.Name)
	return nil
}

// Returns current status from Docker
func (m *Manager) GetModuleStatus(ctx context.Context, moduleID string) (v1.ModuleStatus, error) {
	module, err := m.store.GetModule(ctx, moduleID)
	if err != nil {
		return v1.ModuleStatus_MODULE_STATUS_ERROR, err
	}
	return m.StatusForModule(ctx, module)
}

// Maps Docker container state to module status
func (m *Manager) StatusForModule(ctx context.Context, module *v1.Module) (v1.ModuleStatus, error) {
	if module.ContainerId == "" {
		return v1.ModuleStatus_MODULE_STATUS_STOPPED, nil
	}

	status, err := m.docker.GetContainerStatus(ctx, module.ContainerId)
	if err != nil {
		return v1.ModuleStatus_MODULE_STATUS_ERROR, err
	}

	switch status {
	case v1.ServerStatus_SERVER_STATUS_RUNNING:
		return v1.ModuleStatus_MODULE_STATUS_RUNNING, nil
	case v1.ServerStatus_SERVER_STATUS_STARTING:
		return v1.ModuleStatus_MODULE_STATUS_STARTING, nil
	case v1.ServerStatus_SERVER_STATUS_STOPPING:
		return v1.ModuleStatus_MODULE_STATUS_STOPPING, nil
	case v1.ServerStatus_SERVER_STATUS_STOPPED:
		return v1.ModuleStatus_MODULE_STATUS_STOPPED, nil
	case v1.ServerStatus_SERVER_STATUS_CREATING:
		return v1.ModuleStatus_MODULE_STATUS_CREATING, nil
	default:
		return v1.ModuleStatus_MODULE_STATUS_ERROR, nil
	}
}

// Finds an available port for a module
func (m *Manager) AllocateModulePort(ctx context.Context) (int, error) {
	return m.AllocateModulePortExcluding(ctx, v1.ModuleProtocol_MODULE_PROTOCOL_TCP, nil)
}

// Finds a free port within the module port range
func (m *Manager) AllocateModulePortExcluding(ctx context.Context, protocol v1.ModuleProtocol, exclude map[int]bool) (int, error) {
	return m.proxyManager.FindFreePort(ctx, proxy.FreePortOpts{
		Protocol: protocol,
		Start:    m.config.Module.PortRangeMin,
		End:      m.config.Module.PortRangeMax,
		Exclude:  exclude,
	})
}

// Reports whether manager is running
func (m *Manager) IsRunning() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.running
}
