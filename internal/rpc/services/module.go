package services

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/discohaus/discopanel/internal/alias"
	"github.com/discohaus/discopanel/internal/auth"
	storage "github.com/discohaus/discopanel/internal/db"
	"github.com/discohaus/discopanel/internal/docker"
	"github.com/discohaus/discopanel/internal/metrics"
	"github.com/discohaus/discopanel/internal/module"
	"github.com/discohaus/discopanel/internal/proxy"
	"github.com/discohaus/discopanel/pkg/config"
	"github.com/discohaus/discopanel/pkg/files"
	"github.com/discohaus/discopanel/pkg/logger"
	optionsv1 "github.com/discohaus/discopanel/pkg/proto/discopanel/options/v1"
	v1 "github.com/discohaus/discopanel/pkg/proto/discopanel/v1"
	"github.com/discohaus/discopanel/pkg/proto/discopanel/v1/discopanelv1connect"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

var _ discopanelv1connect.ModuleServiceHandler = (*ModuleService)(nil)

// Manages sidecar modules, templates, and runtime overrides
type ModuleService struct {
	store            *storage.Store
	docker           *docker.Client
	moduleManager    *module.Manager
	proxyManager     *proxy.Manager
	authManager      *auth.Manager
	config           *config.Config
	metricsCollector *metrics.Collector
	rec              *metrics.Recorder
	log              *logger.Logger
	logStreamer      *logger.LogStreamer
}

func NewModuleService(
	store *storage.Store,
	docker *docker.Client,
	moduleManager *module.Manager,
	proxyManager *proxy.Manager,
	authManager *auth.Manager,
	cfg *config.Config,
	logStreamer *logger.LogStreamer,
	metricsCollector *metrics.Collector,
	rec *metrics.Recorder,
	log *logger.Logger,
) *ModuleService {
	return &ModuleService{
		store:            store,
		docker:           docker,
		moduleManager:    moduleManager,
		proxyManager:     proxyManager,
		authManager:      authManager,
		config:           cfg,
		logStreamer:      logStreamer,
		metricsCollector: metricsCollector,
		rec:              rec,
		log:              log,
	}
}

// Copies cached collector usage onto module response fields
func (s *ModuleService) applyModuleStats(m *v1.Module) {
	if s.metricsCollector == nil || m.ContainerId == "" || m.Status != v1.ModuleStatus_MODULE_STATUS_RUNNING {
		return
	}
	stats := s.metricsCollector.GetModuleStats(m.Id)
	if stats == nil {
		return
	}
	m.CpuPercent = stats.CpuPercent
	m.MemoryUsage = stats.MemoryUsage
}

// Resolves username for a module creator ID
func (s *ModuleService) resolveCreatedByUsername(ctx context.Context, userID string) string {
	if userID == "" {
		return ""
	}
	user, err := s.store.GetUser(ctx, userID)
	if err != nil {
		return ""
	}
	return user.Username
}

// Loads a module or returns a Connect not found error
func getModule(ctx context.Context, store *storage.Store, id string) (*v1.Module, error) {
	if id == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("module ID is required"))
	}
	module, err := store.GetModule(ctx, id)
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("module not found"))
	}
	return module, nil
}

// Loads a template or returns a Connect not found error
func getModuleTemplate(ctx context.Context, store *storage.Store, id string) (*v1.ModuleTemplate, error) {
	if id == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("template ID is required"))
	}
	template, err := store.GetModuleTemplate(ctx, id)
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("template not found"))
	}
	return template, nil
}

// Populates module display fields and clears nested template
func (s *ModuleService) hydrateModule(ctx context.Context, m *v1.Module, server *v1.Server, template *v1.ModuleTemplate) {
	m.Template = nil
	if server == nil && m.ServerId != "" {
		if srv, err := s.store.GetServer(ctx, m.ServerId); err == nil {
			server = srv
		}
	}
	if server != nil {
		m.ServerName = server.Name
		m.ServerProxyHostnames = server.ProxyHostnames
	}
	if template == nil {
		if t, err := s.store.GetModuleTemplate(ctx, m.TemplateId); err == nil {
			template = t
		}
	}
	if template != nil {
		m.TemplateName = template.Name
	}
	m.CreatedByUsername = s.resolveCreatedByUsername(ctx, m.CreatedByUserId)
}

// Template operations

func (s *ModuleService) ListModuleTemplates(ctx context.Context, req *connect.Request[v1.ListModuleTemplatesRequest]) (*connect.Response[v1.ListModuleTemplatesResponse], error) {
	templates, err := s.store.ListModuleTemplates(ctx)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to list templates: %w", err))
	}

	msg := req.Msg
	var protoTemplates []*v1.ModuleTemplate
	for _, t := range templates {
		if msg.Type != nil && *msg.Type != v1.ModuleTemplateType_MODULE_TEMPLATE_TYPE_UNSPECIFIED {
			if t.Type != *msg.Type {
				continue
			}
		}
		if msg.Category != nil && *msg.Category != "" && t.Category != *msg.Category {
			continue
		}
		protoTemplates = append(protoTemplates, t)
	}

	return connect.NewResponse(&v1.ListModuleTemplatesResponse{
		Templates: protoTemplates,
	}), nil
}

func (s *ModuleService) GetModuleTemplate(ctx context.Context, req *connect.Request[v1.GetModuleTemplateRequest]) (*connect.Response[v1.GetModuleTemplateResponse], error) {
	template, err := getModuleTemplate(ctx, s.store, req.Msg.Id)
	if err != nil {
		return nil, err
	}

	return connect.NewResponse(&v1.GetModuleTemplateResponse{
		Template: template,
	}), nil
}

func (s *ModuleService) CreateModuleTemplate(ctx context.Context, req *connect.Request[v1.CreateModuleTemplateRequest]) (*connect.Response[v1.CreateModuleTemplateResponse], error) {
	msg := req.Msg
	if msg.Name == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("name is required"))
	}
	if msg.DockerImage == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("docker_image is required"))
	}

	if _, err := s.store.GetModuleTemplateByName(ctx, msg.Name); err == nil {
		return nil, connect.NewError(connect.CodeAlreadyExists, errors.New("template with this name already exists"))
	}

	if err := module.ValidateConfigFieldDefs(msg.ConfigFields); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	if err := module.ValidateHTTPPath(msg.HealthCheckPath); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid health_check_path: %w", err))
	}
	if err := module.ValidateHTTPPath(msg.Metadata["status_path"]); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid status_path: %w", err))
	}
	if err := validateTemplatePorts(msg.Ports); err != nil {
		return nil, err
	}
	if err := validateBindSources(ctx, s.authManager, "", msg.DefaultVolumes, nil); err != nil {
		return nil, err
	}
	if err := requireAdminChange(ctx, s.authManager, msg.DockerImage != "", "docker_image"); err != nil {
		return nil, err
	}
	if err := requireAdminChange(ctx, s.authManager, msg.Metadata["module_role"] != "", "module_role metadata"); err != nil {
		return nil, err
	}
	if err := requireAdminChange(ctx, s.authManager,
		len(msg.DefaultSecurityOpt) > 0 || msg.DefaultCmd != "" || msg.DefaultInitCommand != "" || msg.DefaultUid != "" || msg.DefaultGid != "",
		"security_opt, command, init_command, uid and gid defaults"); err != nil {
		return nil, err
	}
	if err := requireAdminChange(ctx, s.authManager, hasNewExecHook(msg.DefaultHooks, nil), "exec event hooks"); err != nil {
		return nil, err
	}

	template := &v1.ModuleTemplate{
		Id:                      uuid.New().String(),
		Name:                    msg.Name,
		Description:             msg.Description,
		Type:                    v1.ModuleTemplateType_MODULE_TEMPLATE_TYPE_CUSTOM,
		DockerImage:             msg.DockerImage,
		ConfigFields:            msg.ConfigFields,
		DefaultEnv:              msg.DefaultEnv,
		DefaultVolumes:          msg.DefaultVolumes,
		HealthCheckPath:         msg.HealthCheckPath,
		HealthCheckPort:         msg.HealthCheckPort,
		RequiresServer:          msg.RequiresServer,
		SupportsProxy:           msg.SupportsProxy,
		Icon:                    msg.Icon,
		Category:                msg.Category,
		Documentation:           msg.Documentation,
		Ports:                   msg.Ports,
		SuggestedDependencies:   msg.SuggestedDependencies,
		DefaultHooks:            msg.DefaultHooks,
		Metadata:                msg.Metadata,
		DefaultCmd:              msg.DefaultCmd,
		DefaultAccessUrls:       msg.DefaultAccessUrls,
		DefaultUid:              msg.DefaultUid,
		DefaultGid:              msg.DefaultGid,
		DefaultInitCommand:      msg.DefaultInitCommand,
		DefaultInitCommandDelay: msg.DefaultInitCommandDelay,
		DefaultRestartAfterInit: msg.DefaultRestartAfterInit,
		DefaultSecurityOpt:      msg.DefaultSecurityOpt,
		CertMountPath:           msg.CertMountPath,
	}

	if err := s.store.CreateModuleTemplate(ctx, template); err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to create template: %w", err))
	}

	return connect.NewResponse(&v1.CreateModuleTemplateResponse{
		Template: template,
	}), nil
}

func (s *ModuleService) UpdateModuleTemplate(ctx context.Context, req *connect.Request[v1.UpdateModuleTemplateRequest]) (*connect.Response[v1.UpdateModuleTemplateResponse], error) {
	msg := req.Msg
	template, err := getModuleTemplate(ctx, s.store, msg.Id)
	if err != nil {
		return nil, err
	}

	// Prevent modifying built-in templates
	if template.Type == v1.ModuleTemplateType_MODULE_TEMPLATE_TYPE_BUILTIN {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("cannot modify built-in template"))
	}

	if msg.Name != nil {
		template.Name = *msg.Name
	}
	if msg.Description != nil {
		template.Description = *msg.Description
	}
	if msg.DockerImage != nil {
		if err := requireAdminChange(ctx, s.authManager, *msg.DockerImage != template.DockerImage, "docker_image"); err != nil {
			return nil, err
		}
		template.DockerImage = *msg.DockerImage
	}
	if len(msg.ConfigFields) > 0 {
		if err := module.ValidateConfigFieldDefs(msg.ConfigFields); err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
		template.ConfigFields = msg.ConfigFields
	}
	if msg.DefaultEnv != nil {
		template.DefaultEnv = msg.DefaultEnv
	}
	if msg.DefaultVolumes != nil {
		if err := validateBindSources(ctx, s.authManager, "", msg.DefaultVolumes, template.DefaultVolumes); err != nil {
			return nil, err
		}
		template.DefaultVolumes = msg.DefaultVolumes
	}
	if msg.HealthCheckPath != nil {
		if err := module.ValidateHTTPPath(*msg.HealthCheckPath); err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid health_check_path: %w", err))
		}
		template.HealthCheckPath = *msg.HealthCheckPath
	}
	if msg.HealthCheckPort != nil {
		template.HealthCheckPort = *msg.HealthCheckPort
	}
	if msg.RequiresServer != nil {
		template.RequiresServer = *msg.RequiresServer
	}
	if msg.SupportsProxy != nil {
		template.SupportsProxy = *msg.SupportsProxy
	}
	if msg.Icon != nil {
		template.Icon = *msg.Icon
	}
	if msg.Category != nil {
		template.Category = *msg.Category
	}
	if msg.Documentation != nil {
		template.Documentation = *msg.Documentation
	}
	if msg.CertMountPath != nil {
		template.CertMountPath = *msg.CertMountPath
	}
	if len(msg.Ports) > 0 {
		if err := validateTemplatePorts(msg.Ports); err != nil {
			return nil, err
		}
		template.Ports = msg.Ports
	}
	if len(msg.SuggestedDependencies) > 0 {
		template.SuggestedDependencies = msg.SuggestedDependencies
	}
	if len(msg.DefaultHooks) > 0 {
		if err := requireAdminChange(ctx, s.authManager, hasNewExecHook(msg.DefaultHooks, template.DefaultHooks), "exec event hooks"); err != nil {
			return nil, err
		}
		template.DefaultHooks = msg.DefaultHooks
	}
	if len(msg.Metadata) > 0 {
		if err := module.ValidateHTTPPath(msg.Metadata["status_path"]); err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid status_path: %w", err))
		}
		if err := requireAdminChange(ctx, s.authManager, msg.Metadata["module_role"] != template.Metadata["module_role"], "module_role metadata"); err != nil {
			return nil, err
		}
		template.Metadata = msg.Metadata
	}
	if msg.DefaultCmd != nil {
		if err := requireAdminChange(ctx, s.authManager, *msg.DefaultCmd != template.DefaultCmd, "command default"); err != nil {
			return nil, err
		}
		template.DefaultCmd = *msg.DefaultCmd
	}
	if len(msg.DefaultAccessUrls) > 0 {
		template.DefaultAccessUrls = msg.DefaultAccessUrls
	}
	if msg.DefaultUid != nil {
		if err := requireAdminChange(ctx, s.authManager, *msg.DefaultUid != template.DefaultUid, "uid default"); err != nil {
			return nil, err
		}
		template.DefaultUid = *msg.DefaultUid
	}
	if msg.DefaultGid != nil {
		if err := requireAdminChange(ctx, s.authManager, *msg.DefaultGid != template.DefaultGid, "gid default"); err != nil {
			return nil, err
		}
		template.DefaultGid = *msg.DefaultGid
	}
	if msg.DefaultInitCommand != nil {
		if err := requireAdminChange(ctx, s.authManager, *msg.DefaultInitCommand != template.DefaultInitCommand, "init_command default"); err != nil {
			return nil, err
		}
		template.DefaultInitCommand = *msg.DefaultInitCommand
	}
	if msg.DefaultInitCommandDelay != nil {
		template.DefaultInitCommandDelay = *msg.DefaultInitCommandDelay
	}
	if msg.DefaultRestartAfterInit != nil {
		template.DefaultRestartAfterInit = *msg.DefaultRestartAfterInit
	}
	if len(msg.DefaultSecurityOpt) > 0 {
		if err := requireAdminChange(ctx, s.authManager, !slices.Equal(msg.DefaultSecurityOpt, template.DefaultSecurityOpt), "security_opt default"); err != nil {
			return nil, err
		}
		template.DefaultSecurityOpt = msg.DefaultSecurityOpt
	}

	if err := s.store.UpdateModuleTemplate(ctx, template); err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to update template: %w", err))
	}

	return connect.NewResponse(&v1.UpdateModuleTemplateResponse{
		Template: template,
	}), nil
}

func (s *ModuleService) DeleteModuleTemplate(ctx context.Context, req *connect.Request[v1.DeleteModuleTemplateRequest]) (*connect.Response[v1.DeleteModuleTemplateResponse], error) {
	msg := req.Msg
	template, err := getModuleTemplate(ctx, s.store, msg.Id)
	if err != nil {
		return nil, err
	}

	// Prevent deleting built-in templates
	if template.Type == v1.ModuleTemplateType_MODULE_TEMPLATE_TYPE_BUILTIN {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("cannot delete built-in template"))
	}

	if err := s.store.DeleteModuleTemplate(ctx, msg.Id); err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to delete template: %w", err))
	}

	return connect.NewResponse(&v1.DeleteModuleTemplateResponse{}), nil
}

// Module operations

func (s *ModuleService) ListModules(ctx context.Context, req *connect.Request[v1.ListModulesRequest]) (*connect.Response[v1.ListModulesResponse], error) {
	msg := req.Msg

	var modules []*v1.Module
	var err error

	if msg.ServerId != nil && *msg.ServerId != "" {
		modules, err = s.store.ListServerModules(ctx, *msg.ServerId)
	} else if msg.TemplateId != nil && *msg.TemplateId != "" {
		modules, err = s.store.ListModulesByTemplate(ctx, *msg.TemplateId)
	} else {
		modules, err = s.store.ListModules(ctx)
	}

	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to list modules: %w", err))
	}

	servers, err := s.store.ListServers(ctx)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to list servers: %w", err))
	}
	serversByID := make(map[string]*v1.Server, len(servers))
	for _, srv := range servers {
		serversByID[srv.Id] = srv
	}
	templates, err := s.store.ListModuleTemplates(ctx)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to list templates: %w", err))
	}
	templateNames := make(map[string]string, len(templates))
	for _, t := range templates {
		templateNames[t.Id] = t.Name
	}
	usernames := map[string]string{}

	fullStats := msg.FullStats != nil && *msg.FullStats
	if fullStats {
		// Query live Docker state instead of stored status
		var wg sync.WaitGroup
		for _, m := range modules {
			if m.ContainerId == "" {
				continue
			}
			wg.Add(1)
			go func(mod *v1.Module) {
				defer wg.Done()
				if actualStatus, err := s.moduleManager.StatusForModule(ctx, mod); err == nil {
					mod.Status = actualStatus
				}
			}(m)
		}
		wg.Wait()
	}
	var protoModules []*v1.Module
	for _, m := range modules {
		if m.ContainerId == "" && m.Status == v1.ModuleStatus_MODULE_STATUS_CREATING && time.Since(m.UpdatedAt.AsTime()) > 30*time.Second {
			m.Status = v1.ModuleStatus_MODULE_STATUS_ERROR
		}
		if fullStats {
			s.applyModuleStats(m)
		}

		serverName := ""
		var serverProxyHostnames []string
		if srv := serversByID[m.ServerId]; srv != nil {
			serverName = srv.Name
			serverProxyHostnames = srv.ProxyHostnames
		}
		if _, ok := usernames[m.CreatedByUserId]; !ok {
			usernames[m.CreatedByUserId] = s.resolveCreatedByUsername(ctx, m.CreatedByUserId)
		}
		m.Template = nil
		m.ServerName = serverName
		m.TemplateName = templateNames[m.TemplateId]
		m.ServerProxyHostnames = serverProxyHostnames
		m.CreatedByUsername = usernames[m.CreatedByUserId]
		protoModules = append(protoModules, m.Redact())
	}

	return connect.NewResponse(&v1.ListModulesResponse{
		Modules: protoModules,
	}), nil
}

func (s *ModuleService) GetModule(ctx context.Context, req *connect.Request[v1.GetModuleRequest]) (*connect.Response[v1.GetModuleResponse], error) {
	module, err := getModule(ctx, s.store, req.Msg.Id)
	if err != nil {
		return nil, err
	}

	// Refresh module status from Docker if changed
	if module.ContainerId != "" {
		actualStatus, err := s.moduleManager.StatusForModule(ctx, module)
		if err == nil && actualStatus != module.Status {
			module.Status = actualStatus
			s.store.UpdateModule(ctx, module)
		}
	}

	s.applyModuleStats(module)

	s.hydrateModule(ctx, module, nil, nil)
	return connect.NewResponse(&v1.GetModuleResponse{
		Module: module.Redact(),
	}), nil
}

// Rejects proxied module ports while proxy is disabled
func (s *ModuleService) rejectProxiedPortsWhileDisabled(ports []*v1.NetworkPort) error {
	if s.proxyManager.Enabled() {
		return nil
	}
	for _, port := range ports {
		if port != nil && port.ProxyEnabled {
			return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("proxy is disabled, port %s cannot be proxied", port.Name))
		}
	}
	return nil
}

// Validates and normalizes hostname overrides on module ports
func normalizeModulePorts(ports []*v1.NetworkPort, fallbackHostnames []string) error {
	for _, port := range ports {
		if port == nil {
			continue
		}
		hostnames, err := proxy.NormalizeHostnames(port.Hostnames)
		if err != nil {
			return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("%w on port %s", err, port.Name))
		}
		if len(hostnames) == 0 {
			port.Hostnames = nil
		} else {
			switch port.Protocol {
			case v1.ModuleProtocol_MODULE_PROTOCOL_HTTP, v1.ModuleProtocol_MODULE_PROTOCOL_MINECRAFT:
			default:
				return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("hostnames only apply to http and minecraft ports, not %s", port.Name))
			}
			port.Hostnames = hostnames
		}
		if err := proxy.ValidatePortRouting(port, fallbackHostnames); err != nil {
			return connect.NewError(connect.CodeInvalidArgument, err)
		}
	}
	return nil
}

// Rejects invalid catch-all flags on template port definitions
func validateTemplatePorts(ports []*v1.NetworkPort) error {
	for _, port := range ports {
		if port == nil {
			continue
		}
		if port.CatchAll && port.Protocol != v1.ModuleProtocol_MODULE_PROTOCOL_HTTP {
			return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("catch all only applies to http ports, not %s", port.Name))
		}
	}
	return nil
}

func (s *ModuleService) CreateModule(ctx context.Context, req *connect.Request[v1.CreateModuleRequest]) (*connect.Response[v1.CreateModuleResponse], error) {
	msg := req.Msg
	if msg.Name == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("name is required"))
	}
	if msg.ServerId == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("server_id is required"))
	}
	if msg.TemplateId == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("template_id is required"))
	}

	server, err := getServer(ctx, s.store, msg.ServerId)
	if err != nil {
		return nil, err
	}

	template, err := getModuleTemplate(ctx, s.store, msg.TemplateId)
	if err != nil {
		return nil, err
	}

	// Global templates run panel-wide and cannot attach to servers
	if template.Global {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("this module runs panel wide and cannot attach to a server"))
	}

	// Reject certificates when template defines no cert mount path
	certPem := strings.TrimSpace(msg.CertPem)
	keyPem := strings.TrimSpace(msg.KeyPem)
	if err := validateModuleCert(template, certPem, keyPem); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	if err := validateBindSources(ctx, s.authManager, server.DataPath, msg.VolumeOverrides, template.DefaultVolumes); err != nil {
		return nil, err
	}
	if err := requireAdminChange(ctx, s.authManager, msg.CmdOverride != "", "command override"); err != nil {
		return nil, err
	}
	if err := requireAdminChange(ctx, s.authManager, msg.InitCommand != "" && msg.InitCommand != template.DefaultInitCommand, "init_command"); err != nil {
		return nil, err
	}
	if err := requireAdminChange(ctx, s.authManager, msg.Uid != "" && msg.Uid != template.DefaultUid, "uid"); err != nil {
		return nil, err
	}
	if err := requireAdminChange(ctx, s.authManager, msg.Gid != "" && msg.Gid != template.DefaultGid, "gid"); err != nil {
		return nil, err
	}
	if err := requireAdminChange(ctx, s.authManager, msg.LogDriver != "", "log_driver"); err != nil {
		return nil, err
	}
	if err := requireAdminChange(ctx, s.authManager, hasNewExecHook(msg.EventHooks, template.DefaultHooks), "exec event hooks"); err != nil {
		return nil, err
	}

	ports := msg.Ports
	if len(ports) == 0 {
		ports = template.Ports
	}

	moduleID := uuid.New().String()

	// Reserve module ports until database record is saved
	netClaim, err := s.preparePorts(ctx, moduleID, ports, server.ProxyHostnames)
	if err != nil {
		return nil, err
	}
	defer netClaim.Release()

	module := &v1.Module{
		Id:                    moduleID,
		Name:                  msg.Name,
		ServerId:              msg.ServerId,
		TemplateId:            msg.TemplateId,
		Status:                v1.ModuleStatus_MODULE_STATUS_STOPPED,
		EnvOverrides:          msg.EnvOverrides,
		VolumeOverrides:       msg.VolumeOverrides,
		Memory:                msg.Memory,
		CpuLimit:              msg.CpuLimit,
		AutoStart:             msg.AutoStart,
		FollowServerLifecycle: msg.FollowServerLifecycle,
		Detached:              msg.Detached,
		Ports:                 ports,
		Dependencies:          msg.Dependencies,
		HealthCheckInterval:   msg.HealthCheckInterval,
		HealthCheckTimeout:    msg.HealthCheckTimeout,
		HealthCheckRetries:    msg.HealthCheckRetries,
		EventHooks:            msg.EventHooks,
		Metadata:              msg.Metadata,
		CmdOverride:           msg.CmdOverride,
		AccessUrls:            msg.AccessUrls,
		Uid:                   msg.Uid,
		Gid:                   msg.Gid,
		InitCommand:           msg.InitCommand,
		InitCommandDelay:      msg.InitCommandDelay,
		RestartAfterInit:      msg.RestartAfterInit,
		CertPem:               certPem,
		KeyPem:                keyPem,
		LogDriver:             msg.LogDriver,
	}

	// Record creator so manager can mint scoped module tokens
	if user := auth.GetUserFromContext(ctx); user != nil {
		module.CreatedByUserId = user.Id
	}

	if len(module.AccessUrls) == 0 {
		module.AccessUrls = template.DefaultAccessUrls
	}

	if module.Memory == 0 {
		if template.DefaultMemory > 0 {
			module.Memory = template.DefaultMemory
		} else {
			module.Memory = 512
		}
	}

	if module.Uid == "" && template.DefaultUid != "" {
		module.Uid = template.DefaultUid
	}
	if module.Gid == "" && template.DefaultGid != "" {
		module.Gid = template.DefaultGid
	}
	if module.InitCommand == "" && template.DefaultInitCommand != "" {
		module.InitCommand = template.DefaultInitCommand
	}
	if module.InitCommandDelay == 0 && template.DefaultInitCommandDelay > 0 {
		module.InitCommandDelay = template.DefaultInitCommandDelay
	}
	if !module.RestartAfterInit && template.DefaultRestartAfterInit {
		module.RestartAfterInit = template.DefaultRestartAfterInit
	}

	// Fill missing env from config field defaults
	for _, field := range template.ConfigFields {
		if field == nil || field.Env == "" || field.DefaultValue == "" {
			continue
		}
		if module.EnvOverrides == nil {
			module.EnvOverrides = make(map[string]string)
		}
		if _, ok := module.EnvOverrides[field.Env]; !ok {
			module.EnvOverrides[field.Env] = field.DefaultValue
		}
	}

	// Validate module configuration before saving to database
	if err := s.moduleManager.GateModuleConfig(ctx, module, template); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	if err := s.store.CreateModule(ctx, module); err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to create module: %w", err))
	}
	netClaim.Confirm()

	// Sync proxy routes and start auto-managed listener sockets
	syncRoutes(ctx, s.proxyManager, s.log, "after module create")
	s.rec.Record(ctx, module.ServerId, v1.ServerActionKind_SERVER_ACTION_KIND_MODULE_CREATE, metrics.Attrs{"module": module.Name, "template": template.Name}, "created module %s", module.Name)

	bgCtx := detach(ctx)
	go func() {
		if err := s.moduleManager.CreateAndStartModule(bgCtx, module.Id, msg.StartImmediately); err != nil {
			s.log.Error("Failed to create module container: %v", err)
		}
	}()

	s.hydrateModule(ctx, module, server, template)
	return connect.NewResponse(&v1.CreateModuleResponse{
		Module: module.Redact(),
	}), nil
}

func (s *ModuleService) UpdateModule(ctx context.Context, req *connect.Request[v1.UpdateModuleRequest]) (*connect.Response[v1.UpdateModuleResponse], error) {
	msg := req.Msg
	module, err := getModule(ctx, s.store, msg.Id)
	if err != nil {
		return nil, err
	}

	if msg.Name != nil {
		module.Name = *msg.Name
	}
	if msg.EnvOverrides != nil {
		module.EnvOverrides = msg.EnvOverrides
	}
	if msg.VolumeOverrides != nil {
		dataPath := ""
		if module.ServerId != "" {
			if server, err := s.store.GetServer(ctx, module.ServerId); err == nil {
				dataPath = server.DataPath
			}
		}
		if err := validateBindSources(ctx, s.authManager, dataPath, msg.VolumeOverrides, module.VolumeOverrides); err != nil {
			return nil, err
		}
		module.VolumeOverrides = msg.VolumeOverrides
	}
	if msg.Memory != nil {
		module.Memory = *msg.Memory
	}
	if msg.CpuLimit != nil {
		module.CpuLimit = *msg.CpuLimit
	}
	if msg.AutoStart != nil {
		module.AutoStart = *msg.AutoStart
	}
	if msg.FollowServerLifecycle != nil {
		module.FollowServerLifecycle = *msg.FollowServerLifecycle
	}
	if msg.Detached != nil {
		module.Detached = *msg.Detached
	}
	var netClaim *proxy.NetClaim
	if len(msg.Ports) > 0 {
		// Global modules have no parent server hostnames
		var hostnames []string
		if module.ServerId != "" {
			server, err := s.store.GetServer(ctx, module.ServerId)
			if err != nil {
				return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to get server: %w", err))
			}
			hostnames = server.ProxyHostnames
		}

		// Reserve updated ports until database record is saved
		claim, err := s.preparePorts(ctx, module.Id, msg.Ports, hostnames)
		if err != nil {
			return nil, err
		}
		netClaim = claim
		defer netClaim.Release()

		module.Ports = msg.Ports
	} else if msg.ClearPorts {
		module.Ports = nil
	}
	if len(msg.Dependencies) > 0 {
		module.Dependencies = msg.Dependencies
	}
	if msg.HealthCheckInterval != nil {
		module.HealthCheckInterval = *msg.HealthCheckInterval
	}
	if msg.HealthCheckTimeout != nil {
		module.HealthCheckTimeout = *msg.HealthCheckTimeout
	}
	if msg.HealthCheckRetries != nil {
		module.HealthCheckRetries = *msg.HealthCheckRetries
	}
	if len(msg.EventHooks) > 0 {
		if err := requireAdminChange(ctx, s.authManager, hasNewExecHook(msg.EventHooks, module.EventHooks), "exec event hooks"); err != nil {
			return nil, err
		}
		module.EventHooks = msg.EventHooks
	}
	if len(msg.Metadata) > 0 {
		module.Metadata = msg.Metadata
	}
	if msg.CmdOverride != nil {
		if err := requireAdminChange(ctx, s.authManager, *msg.CmdOverride != module.CmdOverride, "command override"); err != nil {
			return nil, err
		}
		module.CmdOverride = *msg.CmdOverride
	}
	if len(msg.AccessUrls) > 0 {
		module.AccessUrls = msg.AccessUrls
	}
	if msg.Uid != nil {
		if err := requireAdminChange(ctx, s.authManager, *msg.Uid != module.Uid, "uid"); err != nil {
			return nil, err
		}
		module.Uid = *msg.Uid
	}
	if msg.Gid != nil {
		if err := requireAdminChange(ctx, s.authManager, *msg.Gid != module.Gid, "gid"); err != nil {
			return nil, err
		}
		module.Gid = *msg.Gid
	}
	if msg.InitCommand != nil {
		if err := requireAdminChange(ctx, s.authManager, *msg.InitCommand != module.InitCommand, "init_command"); err != nil {
			return nil, err
		}
		module.InitCommand = *msg.InitCommand
	}
	if msg.InitCommandDelay != nil {
		module.InitCommandDelay = *msg.InitCommandDelay
	}
	if msg.RestartAfterInit != nil {
		module.RestartAfterInit = *msg.RestartAfterInit
	}
	if msg.LogDriver != nil {
		if err := requireAdminChange(ctx, s.authManager, *msg.LogDriver != module.LogDriver, "log_driver"); err != nil {
			return nil, err
		}
		module.LogDriver = *msg.LogDriver
	}

	template, err := getModuleTemplate(ctx, s.store, module.TemplateId)
	if err != nil {
		return nil, err
	}

	// Reject certificates when template defines no cert mount path
	if msg.CertPem != nil || msg.KeyPem != nil {
		certPem := strings.TrimSpace(msg.GetCertPem())
		keyPem := strings.TrimSpace(msg.GetKeyPem())
		if err := validateModuleCert(template, certPem, keyPem); err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
		module.CertPem = certPem
		module.KeyPem = keyPem
	}

	// Validate merged module configuration before saving to database
	if err := s.moduleManager.GateModuleConfig(ctx, module, template); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	if err := s.store.UpdateModule(ctx, module); err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to update module: %w", err))
	}
	netClaim.Confirm()

	// Sync proxy routes with updated module ports
	syncRoutes(ctx, s.proxyManager, s.log, "after module update")

	// Recreate container if configuration hash changed
	if needsRecreate, err := s.moduleManager.NeedsRecreate(ctx, module.Id); err == nil && needsRecreate {
		go func() {
			bgCtx := context.Background()
			if err := s.moduleManager.RecreateModule(bgCtx, module.Id); err != nil {
				s.log.Error("Failed to recreate module container: %v", err)
			}
		}()
	}

	s.hydrateModule(ctx, module, nil, template)
	return connect.NewResponse(&v1.UpdateModuleResponse{
		Module: module.Redact(),
	}), nil
}

func (s *ModuleService) DeleteModule(ctx context.Context, req *connect.Request[v1.DeleteModuleRequest]) (*connect.Response[v1.DeleteModuleResponse], error) {
	msg := req.Msg
	if msg.Id == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("module ID is required"))
	}
	module, _ := s.store.GetModule(ctx, msg.Id)

	// Prevent deleting global system modules
	if module != nil && module.ServerId == "" {
		if template, terr := s.store.GetModuleTemplate(ctx, module.TemplateId); terr == nil &&
			template.Type == v1.ModuleTemplateType_MODULE_TEMPLATE_TYPE_BUILTIN {
			return nil, connect.NewError(connect.CodeFailedPrecondition,
				fmt.Errorf("system module %s can only be disabled", module.Name))
		}
	}

	if err := s.moduleManager.DeleteModule(ctx, msg.Id); err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to delete module: %w", err))
	}
	if s.proxyManager != nil {
		s.proxyManager.DropOwnerStats(msg.Id)
	}
	if module != nil {
		s.rec.Record(ctx, module.ServerId, v1.ServerActionKind_SERVER_ACTION_KIND_MODULE_DELETE, metrics.Attrs{"module": module.Name}, "deleted module %s", module.Name)
	}

	return connect.NewResponse(&v1.DeleteModuleResponse{}), nil
}

// Lifecycle operations

func (s *ModuleService) StartModule(ctx context.Context, req *connect.Request[v1.StartModuleRequest]) (*connect.Response[v1.StartModuleResponse], error) {
	msg := req.Msg
	module, err := getModule(ctx, s.store, msg.Id)
	if err != nil {
		return nil, err
	}

	// If no container exists, create one first
	if module.ContainerId == "" {
		if err := s.moduleManager.CreateAndStartModule(ctx, msg.Id, true); err != nil {
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to create and start module: %w", err))
		}
	} else {
		if err := s.moduleManager.StartModule(ctx, msg.Id); err != nil {
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to start module: %w", err))
		}
	}

	s.rec.Record(ctx, module.ServerId, v1.ServerActionKind_SERVER_ACTION_KIND_MODULE_START, metrics.Attrs{"module": module.Name}, "started module %s", module.Name)

	return connect.NewResponse(&v1.StartModuleResponse{
		Status: s.moduleStatus(ctx, msg.Id),
	}), nil
}

func (s *ModuleService) StopModule(ctx context.Context, req *connect.Request[v1.StopModuleRequest]) (*connect.Response[v1.StopModuleResponse], error) {
	status, err := s.moduleOp(ctx, req.Msg.Id, "stop", "stopped", v1.ServerActionKind_SERVER_ACTION_KIND_MODULE_STOP, s.moduleManager.StopModule)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&v1.StopModuleResponse{Status: status}), nil
}

func (s *ModuleService) RestartModule(ctx context.Context, req *connect.Request[v1.RestartModuleRequest]) (*connect.Response[v1.RestartModuleResponse], error) {
	status, err := s.moduleOp(ctx, req.Msg.Id, "restart", "restarted", v1.ServerActionKind_SERVER_ACTION_KIND_MODULE_RESTART, s.moduleManager.RestartModule)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&v1.RestartModuleResponse{Status: status}), nil
}

func (s *ModuleService) RecreateModule(ctx context.Context, req *connect.Request[v1.RecreateModuleRequest]) (*connect.Response[v1.RecreateModuleResponse], error) {
	status, err := s.moduleOp(ctx, req.Msg.Id, "recreate", "", v1.ServerActionKind_SERVER_ACTION_KIND_UNSPECIFIED, s.moduleManager.RecreateModule)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&v1.RecreateModuleResponse{Status: status}), nil
}

// Returns current stored status for module lifecycle responses
func (s *ModuleService) moduleStatus(ctx context.Context, id string) v1.ModuleStatus {
	if module, err := s.store.GetModule(ctx, id); err == nil {
		return module.Status
	}
	return v1.ModuleStatus_MODULE_STATUS_UNSPECIFIED
}

// Runs a module lifecycle operation and returns updated status
func (s *ModuleService) moduleOp(ctx context.Context, id, verb, past string, kind v1.ServerActionKind, run func(context.Context, string) error) (v1.ModuleStatus, error) {
	module, err := getModule(ctx, s.store, id)
	if err != nil {
		return v1.ModuleStatus_MODULE_STATUS_UNSPECIFIED, err
	}
	if err := run(ctx, id); err != nil {
		return v1.ModuleStatus_MODULE_STATUS_UNSPECIFIED, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to %s module: %w", verb, err))
	}
	if kind != v1.ServerActionKind_SERVER_ACTION_KIND_UNSPECIFIED {
		s.rec.Record(ctx, module.ServerId, kind, metrics.Attrs{"module": module.Name}, "%s module %s", past, module.Name)
	}
	return s.moduleStatus(ctx, id), nil
}

// Logs and status

func (s *ModuleService) GetModuleLogs(ctx context.Context, req *connect.Request[v1.GetModuleLogsRequest]) (*connect.Response[v1.GetModuleLogsResponse], error) {
	msg := req.Msg
	module, err := getModule(ctx, s.store, msg.Id)
	if err != nil {
		return nil, err
	}

	tail := msg.Tail
	if tail <= 0 {
		tail = 100
	}

	// Get structured log entries from the log streamer if available
	var protoLogs []*v1.LogEntry
	if s.logStreamer != nil {
		if module.ContainerId != "" {
			if err := s.logStreamer.StartStreaming(module.Id, module.ContainerId); err != nil {
				s.log.Warn("Failed to start log streaming for module %s: %v", module.Id, err)
			}
		}
		protoLogs = s.logStreamer.GetLogs(module.Id, int(tail))
	}

	return connect.NewResponse(&v1.GetModuleLogsResponse{
		Logs:  protoLogs,
		Total: int32(len(protoLogs)),
	}), nil
}

func (s *ModuleService) GetNextAvailableModulePort(ctx context.Context, req *connect.Request[v1.GetNextAvailableModulePortRequest]) (*connect.Response[v1.GetNextAvailableModulePortResponse], error) {
	port, err := s.moduleManager.AllocateModulePort(ctx)
	if err != nil {
		return nil, connect.NewError(connect.CodeResourceExhausted, err)
	}

	// Fetch used ports snapshot for UI port hints
	protoUsedPorts, err := usedPortsProto(ctx, s.proxyManager)
	if err != nil {
		return nil, err
	}

	return connect.NewResponse(&v1.GetNextAvailableModulePortResponse{
		Port:      int32(port),
		UsedPorts: protoUsedPorts,
	}), nil
}

// Builds alias resolution context for module configuration RPCs
func (s *ModuleService) aliasContext(ctx context.Context, serverID, moduleID *string, withSiblings bool) *alias.Context {
	aliasCtx := alias.NewContext()
	aliasCtx.Config = s.config

	if serverID != nil && *serverID != "" {
		if server, err := s.store.GetServer(ctx, *serverID); err == nil {
			s.store.HydrateProxyPorts(ctx, server)
			aliasCtx.Server = server
			// Also get server config for server.config.* aliases
			if serverConfig, err := s.store.GetServerProperties(ctx, *serverID); err == nil {
				aliasCtx.ServerProperties = serverConfig
			}
		}
	}

	if moduleID != nil && *moduleID != "" {
		if mod, err := s.store.GetModule(ctx, *moduleID); err == nil {
			aliasCtx.Module = mod
			if !withSiblings {
				return aliasCtx
			}
			if siblings, err := s.store.ListServerModules(ctx, mod.ServerId); err == nil {
				aliasCtx.Modules = make(map[string]*v1.Module, len(siblings))
				for _, sib := range siblings {
					aliasCtx.Modules[sib.Name] = sib
				}
			}
		}
	}
	return aliasCtx
}

// Returns all available aliases for module and template config
func (s *ModuleService) GetAvailableAliases(ctx context.Context, req *connect.Request[v1.GetAvailableAliasesRequest]) (*connect.Response[v1.GetAvailableAliasesResponse], error) {
	aliasCtx := s.aliasContext(ctx, req.Msg.ServerId, req.Msg.ModuleId, false)
	return connect.NewResponse(&v1.GetAvailableAliasesResponse{
		Aliases: alias.GetAvailableAliases(aliasCtx),
	}), nil
}

// Returns available aliases with resolved values for given context
func (s *ModuleService) GetResolvedAliases(ctx context.Context, req *connect.Request[v1.GetResolvedAliasesRequest]) (*connect.Response[v1.GetResolvedAliasesResponse], error) {
	aliasCtx := s.aliasContext(ctx, req.Msg.ServerId, req.Msg.ModuleId, true)
	return connect.NewResponse(&v1.GetResolvedAliasesResponse{Aliases: alias.GetResolvedAliases(aliasCtx)}), nil
}

// Runtime input prompts

// JSON payload format for module health port prompts
type modulePromptWire struct {
	ID          string `json:"id"`
	Title       string `json:"title"`
	Message     string `json:"message"`
	Kind        string `json:"kind"`
	Placeholder string `json:"placeholder"`
	Options     []struct {
		Value string `json:"value"`
		Label string `json:"label"`
	} `json:"options"`
	CreatedAt time.Time `json:"created_at"`
}

// Maps sidecar prompt kind string to config field type
func promptKind(kind string) v1.ModuleConfigFieldType {
	switch kind {
	case "password":
		return v1.ModuleConfigFieldType_MODULE_CONFIG_FIELD_TYPE_PASSWORD
	case "select":
		return v1.ModuleConfigFieldType_MODULE_CONFIG_FIELD_TYPE_SELECT
	default:
		return v1.ModuleConfigFieldType_MODULE_CONFIG_FIELD_TYPE_STRING
	}
}

// Returns an HTTP client that refuses redirects
func noRedirectClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// Resolves base HTTP URL for a module health port
func (s *ModuleService) moduleHTTPBase(ctx context.Context, module *v1.Module) (string, error) {
	if module.ContainerId == "" {
		return "", errors.New("module is not running")
	}
	template, err := s.store.GetModuleTemplate(ctx, module.TemplateId)
	if err != nil {
		return "", errors.New("template not found")
	}
	port := template.HealthCheckPort
	if port == 0 && len(module.Ports) > 0 {
		port = module.Ports[0].ContainerPort
	}
	if port == 0 {
		return "", errors.New("module has no health port")
	}
	ip, err := s.docker.ContainerIP(ctx, module.ContainerId)
	if err != nil {
		return "", err
	}
	return "http://" + net.JoinHostPort(ip, strconv.Itoa(int(port))), nil
}

// Fetches pending input prompt from a running module
func (s *ModuleService) fetchModulePrompt(ctx context.Context, module *v1.Module) (*v1.ModulePrompt, error) {
	base, err := s.moduleHTTPBase(ctx, module)
	if err != nil {
		// Return nil when module is stopped or lacks endpoint
		return nil, nil
	}

	client := noRedirectClient(5 * time.Second)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/prompt", nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(httpReq)
	if err != nil {
		// Treat missing prompt endpoint as no pending prompt
		return nil, nil
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, nil
	}

	var wire modulePromptWire
	if err := json.NewDecoder(resp.Body).Decode(&wire); err != nil {
		return nil, fmt.Errorf("decode prompt: %w", err)
	}

	prompt := &v1.ModulePrompt{
		Id:          wire.ID,
		Title:       wire.Title,
		Message:     wire.Message,
		Kind:        promptKind(wire.Kind),
		Placeholder: wire.Placeholder,
		CreatedAt:   timestamppb.New(wire.CreatedAt),
	}
	for _, o := range wire.Options {
		prompt.Options = append(prompt.Options, &v1.ModuleConfigOption{Value: o.Value, Label: o.Label})
	}
	return prompt, nil
}

func (s *ModuleService) GetModulePrompt(ctx context.Context, req *connect.Request[v1.GetModulePromptRequest]) (*connect.Response[v1.GetModulePromptResponse], error) {
	module, err := getModule(ctx, s.store, req.Msg.Id)
	if err != nil {
		return nil, err
	}

	prompt, err := s.fetchModulePrompt(ctx, module)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	if prompt == nil {
		return connect.NewResponse(&v1.GetModulePromptResponse{Pending: false}), nil
	}
	return connect.NewResponse(&v1.GetModulePromptResponse{Pending: true, Prompt: prompt}), nil
}

func (s *ModuleService) ListModulePrompts(ctx context.Context, req *connect.Request[v1.ListModulePromptsRequest]) (*connect.Response[v1.ListModulePromptsResponse], error) {
	msg := req.Msg

	var modules []*v1.Module
	var err error
	if msg.ServerId != nil && *msg.ServerId != "" {
		modules, err = s.store.ListServerModules(ctx, *msg.ServerId)
	} else {
		modules, err = s.store.ListModules(ctx)
	}
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to list modules: %w", err))
	}

	var mu sync.Mutex
	var wg sync.WaitGroup
	pending := []*v1.PendingModulePrompt{}
	for _, mod := range modules {
		if mod.ContainerId == "" {
			continue
		}
		// Only probe modules whose template supports input prompts
		template, terr := s.store.GetModuleTemplate(ctx, mod.TemplateId)
		if terr != nil || template.Metadata["supports_prompts"] != "true" {
			continue
		}
		wg.Add(1)
		go func(m *v1.Module) {
			defer wg.Done()
			prompt, perr := s.fetchModulePrompt(ctx, m)
			if perr != nil || prompt == nil {
				return
			}
			mu.Lock()
			pending = append(pending, &v1.PendingModulePrompt{
				ModuleId:   m.Id,
				ModuleName: m.Name,
				Prompt:     prompt,
			})
			mu.Unlock()
		}(mod)
	}
	wg.Wait()

	// Sort prompts by module ID for stable UI ordering
	sort.Slice(pending, func(i, j int) bool { return pending[i].ModuleId < pending[j].ModuleId })
	return connect.NewResponse(&v1.ListModulePromptsResponse{Prompts: pending}), nil
}

// Formats a decoded JSON snapshot value as a string
func snapshotValue(v any) string {
	switch val := v.(type) {
	case nil:
		return ""
	case string:
		return val
	case bool:
		return strconv.FormatBool(val)
	case json.Number:
		return val.String()
	default:
		raw, err := json.Marshal(val)
		if err != nil {
			return fmt.Sprintf("%v", val)
		}
		return string(raw)
	}
}

func (s *ModuleService) GetModuleStatusSnapshot(ctx context.Context, req *connect.Request[v1.GetModuleStatusSnapshotRequest]) (*connect.Response[v1.GetModuleStatusSnapshotResponse], error) {
	mod, err := getModule(ctx, s.store, req.Msg.Id)
	if err != nil {
		return nil, err
	}

	unavailable := connect.NewResponse(&v1.GetModuleStatusSnapshotResponse{Available: false})

	// Only probe templates that declare a valid status path
	template, err := s.store.GetModuleTemplate(ctx, mod.TemplateId)
	if err != nil || template.Metadata["status_path"] == "" {
		return unavailable, nil
	}
	statusPath := template.Metadata["status_path"]
	if err := module.ValidateHTTPPath(statusPath); err != nil {
		return unavailable, nil
	}
	base, err := s.moduleHTTPBase(ctx, mod)
	if err != nil {
		return unavailable, nil
	}

	client := noRedirectClient(5 * time.Second)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, base+statusPath, nil)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	resp, err := client.Do(httpReq)
	if err != nil {
		return unavailable, nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return unavailable, nil
	}

	// Preserve 64-bit integer precision for SteamID64 values
	decoder := json.NewDecoder(resp.Body)
	decoder.UseNumber()
	var wire map[string]any
	if err := decoder.Decode(&wire); err != nil {
		return unavailable, nil
	}

	fields := make(map[string]string, len(wire))
	for key, value := range wire {
		fields[key] = snapshotValue(value)
	}
	return connect.NewResponse(&v1.GetModuleStatusSnapshotResponse{Available: true, Fields: fields}), nil
}

func (s *ModuleService) AnswerModulePrompt(ctx context.Context, req *connect.Request[v1.AnswerModulePromptRequest]) (*connect.Response[v1.AnswerModulePromptResponse], error) {
	msg := req.Msg
	if msg.Id == "" || msg.PromptId == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("module ID and prompt ID are required"))
	}
	module, err := getModule(ctx, s.store, msg.Id)
	if err != nil {
		return nil, err
	}

	base, err := s.moduleHTTPBase(ctx, module)
	if err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err)
	}

	body, err := json.Marshal(map[string]string{"id": msg.PromptId, "value": msg.Value})
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	client := noRedirectClient(5 * time.Second)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/prompt", bytes.NewReader(body))
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(httpReq)
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("module unreachable: %w", err))
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusConflict {
		return nil, connect.NewError(connect.CodeAborted, errors.New("prompt is no longer waiting for this answer"))
	}
	if resp.StatusCode != http.StatusOK {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("module rejected answer: %d", resp.StatusCode))
	}
	return connect.NewResponse(&v1.AnswerModulePromptResponse{Accepted: true}), nil
}

// Reports whether a relative path stays inside its root
func staysInside(rel string) bool {
	r := filepath.Clean(rel)
	return r != ".." && !strings.HasPrefix(r, ".."+string(filepath.Separator))
}

// Rejects non-admin bind mounts outside the server directory
func validateBindSources(ctx context.Context, am *auth.Manager, dataPath string, vols, prev []*v1.VolumeMount) error {
	// Allow arbitrary bind paths for admins with settings write
	if am.Can(ctx, optionsv1.ResourceType_RESOURCE_TYPE_SETTINGS, optionsv1.ActionType_ACTION_TYPE_UPDATE) {
		return nil
	}
	return checkBindSources(dataPath, vols, prev)
}

// Enforces non-admin bind mount restrictions on changed volumes
func checkBindSources(dataPath string, vols, prev []*v1.VolumeMount) error {
	for _, vol := range vols {
		if vol == nil || vol.Source == "" || storedVolume(vol, prev) {
			continue
		}
		src := vol.Source
		// Reject named Docker volumes for non-admin users
		if docker.IsNamedVolume(vol) {
			return connect.NewError(connect.CodePermissionDenied,
				fmt.Errorf("named volume %q needs administrator rights", src))
		}
		if strings.Contains(src, "{{") {
			ok := false
			for _, alias := range docker.JailedSourceAliases {
				rest, found := strings.CutPrefix(src, alias)
				if !found {
					continue
				}
				if rest == "" || (strings.HasPrefix(rest, "/") && !strings.Contains(rest, "{{") &&
					staysInside(strings.TrimPrefix(rest, "/"))) {
					ok = true
				}
				break
			}
			if !ok {
				return connect.NewError(connect.CodePermissionDenied,
					fmt.Errorf("bind source %q needs administrator rights, use a data path alias instead", src))
			}
			continue
		}
		if dataPath == "" {
			return connect.NewError(connect.CodePermissionDenied,
				fmt.Errorf("bind source %q needs administrator rights, use a data path alias instead", src))
		}
		absData, err := filepath.Abs(dataPath)
		if err != nil {
			return connect.NewError(connect.CodeInternal, errors.New("failed to resolve server directory"))
		}
		clean := filepath.Clean(src)
		inside := filepath.IsAbs(src) && files.Within(absData, clean)
		// Reject symlinks escaping outside the server data directory
		if rel, rerr := filepath.Rel(absData, clean); inside && (rerr != nil || files.LinkEscapes(absData, rel)) {
			inside = false
		}
		if !inside {
			return connect.NewError(connect.CodePermissionDenied,
				fmt.Errorf("bind source %q sits outside the server directory and needs administrator rights", src))
		}
	}
	return nil
}

// Reports whether an identical volume mount is already stored
func storedVolume(vol *v1.VolumeMount, prev []*v1.VolumeMount) bool {
	for _, p := range prev {
		if proto.Equal(p, vol) {
			return true
		}
	}
	return false
}

// Requires admin permission for host-reaching container configuration changes
func requireAdminChange(ctx context.Context, am *auth.Manager, changed bool, what string) error {
	if !changed || am.Can(ctx, optionsv1.ResourceType_RESOURCE_TYPE_SETTINGS, optionsv1.ActionType_ACTION_TYPE_UPDATE) {
		return nil
	}
	return connect.NewError(connect.CodePermissionDenied, fmt.Errorf("%s needs administrator rights", what))
}

// Reports whether hooks add or change an exec action
func hasNewExecHook(next, prev []*v1.ModuleEventHook) bool {
	for _, hook := range next {
		if hook == nil || hook.Action != v1.ModuleEventAction_MODULE_EVENT_ACTION_EXEC {
			continue
		}
		matched := false
		for _, old := range prev {
			if proto.Equal(old, hook) {
				matched = true
				break
			}
		}
		if !matched {
			return true
		}
	}
	return false
}

// Extracts host-reaching fields from Docker overrides for comparison
func hostOverrides(o *v1.DockerOverrides) *v1.DockerOverrides {
	return &v1.DockerOverrides{
		NetworkMode: o.GetNetworkMode(),
		CapAdd:      o.GetCapAdd(),
		Devices:     o.GetDevices(),
		Privileged:  o.GetPrivileged(),
		SecurityOpt: o.GetSecurityOpt(),
		User:        o.GetUser(),
		Entrypoint:  o.GetEntrypoint(),
		Command:     o.GetCommand(),
		LogDriver:   o.GetLogDriver(),
	}
}

// Rejects user Docker labels in the reserved discopanel namespace
func validateOverrideLabels(overrides *v1.DockerOverrides) error {
	for key := range overrides.GetLabels() {
		if strings.HasPrefix(key, "discopanel.") {
			return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("docker label keys cannot start with 'discopanel.', namespace reserved for internal management"))
		}
	}
	return nil
}

// Reports whether two Docker overrides have identical host-reaching fields
func hostOverridesEqual(a, b *v1.DockerOverrides) bool {
	return proto.Equal(hostOverrides(a), hostOverrides(b))
}

// Requires admin permission to change host-reaching Docker overrides
func validateHostOverrides(ctx context.Context, am *auth.Manager, next, prev *v1.DockerOverrides) error {
	labelsChanged := !maps.Equal(next.GetLabels(), prev.GetLabels())
	return requireAdminChange(ctx, am, !hostOverridesEqual(next, prev) || labelsChanged,
		"privileged, cap_add, devices, security_opt, network_mode, entrypoint, command, user, log_driver and label overrides")
}

// Validates module TLS certificate pair and template mount support
func validateModuleCert(template *v1.ModuleTemplate, certPem, keyPem string) error {
	if certPem == "" && keyPem == "" {
		return nil
	}
	if template.CertMountPath == "" {
		return errors.New("this module does not accept certificates")
	}
	if (certPem == "") != (keyPem == "") {
		return errors.New("certificate and key are both required")
	}
	if _, err := tls.X509KeyPair([]byte(certPem), []byte(keyPem)); err != nil {
		return fmt.Errorf("certificate rejected: %w", err)
	}
	return nil
}

// Allocates free host ports for zero-valued module port entries
func (s *ModuleService) allocateModulePorts(ctx context.Context, ports []*v1.NetworkPort) error {
	allocated := make(map[int]bool)
	for _, port := range ports {
		if port == nil || port.ContainerPort == 0 || port.HostPort > 0 {
			continue
		}
		free, err := s.moduleManager.AllocateModulePortExcluding(ctx, port.Protocol, allocated)
		if err != nil {
			return connect.NewError(connect.CodeResourceExhausted, fmt.Errorf("failed to allocate port: %w", err))
		}
		port.HostPort = int32(free)
		allocated[free] = true
	}
	return nil
}

// Validates, allocates, and reserves ports for a module
func (s *ModuleService) preparePorts(ctx context.Context, moduleID string, ports []*v1.NetworkPort, serverHostnames []string) (*proxy.NetClaim, error) {
	if err := s.rejectProxiedPortsWhileDisabled(ports); err != nil {
		return nil, err
	}
	if err := s.allocateModulePorts(ctx, ports); err != nil {
		return nil, err
	}
	// Global modules and bare servers inherit panel hostnames
	fallback := s.proxyManager.ModuleFallbackNames(ctx, serverHostnames)
	if err := normalizeModulePorts(ports, fallback); err != nil {
		return nil, err
	}
	netReqs := s.proxyManager.ModuleNetRequests(ctx, &v1.Module{Id: moduleID, Ports: ports}, fallback)
	return checkoutNetwork(ctx, s.proxyManager, s.log, proxy.NetOwner{Kind: proxy.OwnerModule, ID: moduleID}, netReqs)
}
