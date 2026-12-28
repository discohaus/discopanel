package services

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/discohaus/discopanel/internal/auth"
	"github.com/discohaus/discopanel/internal/command"
	storage "github.com/discohaus/discopanel/internal/db"
	"github.com/discohaus/discopanel/internal/docker"
	"github.com/discohaus/discopanel/internal/lifecycle"
	"github.com/discohaus/discopanel/internal/metrics"
	"github.com/discohaus/discopanel/internal/module"
	"github.com/discohaus/discopanel/internal/provisioner"
	"github.com/discohaus/discopanel/internal/proxy"
	"github.com/discohaus/discopanel/internal/rbac"
	"github.com/discohaus/discopanel/pkg/config"
	"github.com/discohaus/discopanel/pkg/events"
	"github.com/discohaus/discopanel/pkg/files"
	"github.com/discohaus/discopanel/pkg/indexers"
	"github.com/discohaus/discopanel/pkg/logger"
	"github.com/discohaus/discopanel/pkg/minecraft"
	optionsv1 "github.com/discohaus/discopanel/pkg/proto/discopanel/options/v1"
	v1 "github.com/discohaus/discopanel/pkg/proto/discopanel/v1"
	"github.com/discohaus/discopanel/pkg/proto/discopanel/v1/discopanelv1connect"
	"github.com/discohaus/discopanel/pkg/protometa"
	"github.com/discohaus/discopanel/pkg/runtimespec"
	"github.com/discohaus/discopanel/pkg/transfer"
	utils "github.com/discohaus/discopanel/pkg/utils"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

var _ discopanelv1connect.ServerServiceHandler = (*ServerService)(nil)

// Max bytes read from latest.log for mclo.gs uploads
const maxMCLogsBytes = 10 << 20

// Max log lines accepted by mclo.gs in one upload
const maxMCLogsLines = 25000

// Log upload endpoint URL overridden in tests
var mcLogsUploadURL = "https://api.mclo.gs/1/log"

// Manages Minecraft server CRUD, lifecycle, logs, and metrics
type ServerService struct {
	store            *storage.Store
	docker           *docker.Client
	sender           *command.Sender
	config           *config.Config
	proxy            *proxy.Manager
	lifecycle        *lifecycle.Manager
	authManager      *auth.Manager
	enforcer         *rbac.Enforcer
	rec              *metrics.Recorder
	log              *logger.Logger
	logStreamer      *logger.LogStreamer
	metricsCollector *metrics.Collector
	moduleManager    *module.Manager
	bus              *events.Bus
	uploadManager    *transfer.UploadManager
	completion       *command.Completion

	// Cached base64 server favicons
	favicons minecraft.FaviconCache
}

// Normalizes additional ports and validates hostname routing rules
func normalizeAdditionalPorts(ports []*v1.NetworkPort, serverHostnames []string, proxyOn bool) ([]*v1.NetworkPort, error) {
	var out []*v1.NetworkPort
	for _, p := range ports {
		if p == nil {
			continue
		}
		if p.ContainerPort < 1 || p.ContainerPort > 65535 {
			return nil, fmt.Errorf("invalid container port %d", p.ContainerPort)
		}
		if p.HostPort < 1 || p.HostPort > 65535 {
			return nil, fmt.Errorf("invalid host port %d", p.HostPort)
		}
		if p.ProxyEnabled && !proxyOn {
			return nil, fmt.Errorf("proxy is disabled, port %s cannot be proxied", p.Name)
		}
		protocol := p.Protocol
		switch protocol {
		case v1.ModuleProtocol_MODULE_PROTOCOL_UNSPECIFIED:
			protocol = v1.ModuleProtocol_MODULE_PROTOCOL_TCP
		case v1.ModuleProtocol_MODULE_PROTOCOL_TCP, v1.ModuleProtocol_MODULE_PROTOCOL_UDP:
		case v1.ModuleProtocol_MODULE_PROTOCOL_HTTP, v1.ModuleProtocol_MODULE_PROTOCOL_MINECRAFT:
			// Hostname-routed protocols require proxy routing to be enabled
			if !p.ProxyEnabled {
				return nil, fmt.Errorf("port %s must enable the proxy to speak %s", p.Name, protometa.Name(protocol))
			}
		default:
			return nil, fmt.Errorf("invalid protocol %s", protometa.Name(protocol))
		}
		hostnames, err := proxy.NormalizeHostnames(p.Hostnames)
		if err != nil {
			return nil, fmt.Errorf("%w on port %s", err, p.Name)
		}
		normalized := &v1.NetworkPort{
			ContainerPort: p.ContainerPort,
			HostPort:      p.HostPort,
			Protocol:      protocol,
			Name:          p.Name,
			ProxyEnabled:  p.ProxyEnabled,
			Hostnames:     hostnames,
			CatchAll:      p.CatchAll,
		}
		if err := proxy.ValidatePortRouting(normalized, serverHostnames); err != nil {
			return nil, err
		}
		out = append(out, normalized)
	}
	return out, nil
}

// Allocates free host ports for zero-valued additional ports
func (s *ServerService) allocateAdditionalPorts(ctx context.Context, ports []*v1.NetworkPort) error {
	taken := make(map[int]bool)
	for _, p := range ports {
		if p != nil && p.HostPort > 0 {
			taken[int(p.HostPort)] = true
		}
	}
	for _, p := range ports {
		if p == nil || p.HostPort > 0 {
			continue
		}
		free, err := s.proxy.FindFreePort(ctx, proxy.FreePortOpts{
			Protocol: p.Protocol,
			Start:    s.config.Proxy.PortRangeMin,
			End:      65535,
			Exclude:  taken,
		})
		if err != nil {
			return err
		}
		p.HostPort = int32(free)
		taken[free] = true
	}
	return nil
}

// Reports whether both port lists match exactly
func networkPortsEqual(a, b []*v1.NetworkPort) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !proto.Equal(a[i], b[i]) {
			return false
		}
	}
	return true
}

// Creates a new server service
func NewServerService(store *storage.Store, docker *docker.Client, sender *command.Sender, config *config.Config, proxy *proxy.Manager, lifecycleManager *lifecycle.Manager, authManager *auth.Manager, enforcer *rbac.Enforcer, logStreamer *logger.LogStreamer, metricsCollector *metrics.Collector, moduleManager *module.Manager, bus *events.Bus, uploadManager *transfer.UploadManager, completion *command.Completion, rec *metrics.Recorder, log *logger.Logger) *ServerService {
	return &ServerService{
		store:            store,
		docker:           docker,
		sender:           sender,
		config:           config,
		proxy:            proxy,
		lifecycle:        lifecycleManager,
		authManager:      authManager,
		enforcer:         enforcer,
		rec:              rec,
		log:              log,
		logStreamer:      logStreamer,
		metricsCollector: metricsCollector,
		moduleManager:    moduleManager,
		bus:              bus,
		uploadManager:    uploadManager,
		completion:       completion,
	}
}

// Detaches context from cancellation while keeping context values
func detach(ctx context.Context) context.Context {
	return context.WithoutCancel(ctx)
}

// Loads a server or returns a Connect not found error
func getServer(ctx context.Context, store *storage.Store, id string) (*v1.Server, error) {
	server, err := store.GetServer(ctx, id)
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("server not found"))
	}
	return server, nil
}

// Runs a server lifecycle action asynchronously with a timeout
func (s *ServerService) runLifecycleAsync(ctx context.Context, server *v1.Server, timeout time.Duration, verb string, fn func(context.Context, string) error) {
	go func() {
		bgCtx, cancel := context.WithTimeout(detach(ctx), timeout)
		defer cancel()
		if err := fn(bgCtx, server.Id); err != nil {
			s.log.Error("Failed to %s server %s: %v", verb, server.Name, err)
		}
	}()
}

// Loads server properties or returns defaults on error
func (s *ServerService) serverPropertiesOrDefault(ctx context.Context, serverID string) *v1.ServerProperties {
	serverConfig, err := s.store.GetServerProperties(ctx, serverID)
	if err != nil {
		s.log.Error("Failed to get server config: %v", err)
		serverConfig = s.store.CreateDefaultServerProperties(serverID)
	}
	return serverConfig
}

// Converts used network ports into proto hints for clients
func usedPortsProto(ctx context.Context, pm *proxy.Manager) ([]*v1.UsedPort, error) {
	used, err := pm.UsedNetworkPorts(ctx)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	out := make([]*v1.UsedPort, 0, len(used))
	for _, p := range used {
		out = append(out, &v1.UsedPort{Port: p})
	}
	return out, nil
}

// Reads and caches server-icon.png as a data URI
func (s *ServerService) serverFavicon(server *v1.Server) string {
	return s.favicons.Get(server.Id, server.DataPath)
}

// Copies cached collector metrics onto server response fields
func (s *ServerService) applyMetrics(server *v1.Server) {
	if s.metricsCollector == nil {
		return
	}
	m := s.metricsCollector.GetMetrics(server.Id)
	if m == nil {
		return
	}
	server.MemoryUsage = int64(m.MemoryUsage)
	server.CpuPercent = m.CpuPercent
	server.CpuCores = int32(m.CpuCount)
	server.DiskUsage = m.DiskUsage
	server.DiskTotal = m.DiskTotal
	server.DiskUsed = m.DiskUsed
	server.WorldSize = m.WorldSize
	server.PlayersOnline = int32(m.PlayersOnline)
	server.Tps = m.Tps

	// SLP fields
	server.SlpAvailable = m.SlpAvailable
	server.SlpLatencyMs = m.SlpLatencyMs
	server.Motd = m.Motd
	server.ServerVersion = m.ServerVersion
	server.ProtocolVersion = int32(m.ProtocolVersion)
	server.PlayerSample = m.PlayerSample
	server.MaxPlayersSlp = int32(m.MaxPlayers)

	// Agent-sourced fields
	server.AgentConnected = m.AgentConnected
	server.Mspt = m.Mspt
	server.HeapUsedMb = m.HeapUsedMb
	server.HeapMaxMb = m.HeapMaxMb
	server.CpuThrottlePercent = m.CpuThrottlePercent
	server.ClassCount = int32(m.ClassCount)
}

// Lists servers the caller has permission to read
func (s *ServerService) ListServers(ctx context.Context, req *connect.Request[v1.ListServersRequest]) (*connect.Response[v1.ListServersResponse], error) {
	servers, err := s.store.ListServers(ctx)
	if err != nil {
		s.log.Error("Failed to list servers: %v", err)
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to list servers"))
	}

	servers, err = s.readableServers(ctx, servers)
	if err != nil {
		return nil, err
	}

	if err := s.store.HydrateProxyPorts(ctx, servers...); err != nil {
		s.log.Error("Failed to hydrate proxy ports: %v", err)
	}

	for _, server := range servers {
		// Load cached favicon even for lightweight polling calls
		server.Favicon = s.serverFavicon(server)

		// Skip live Docker status and metrics unless FullStats requested
		if server.ContainerId != "" && req.Msg.FullStats {
			status, err := s.docker.GetContainerStatus(ctx, server.ContainerId)
			if err == nil {
				server.Status = status
			}

			s.applyMetrics(server)
		}
	}

	protoServers := make([]*v1.Server, len(servers))
	for i, server := range servers {
		protoServers[i] = server.Redact()
	}

	return connect.NewResponse(&v1.ListServersResponse{
		Servers: protoServers,
	}), nil
}

// Filters servers to those the caller can read
func (s *ServerService) readableServers(ctx context.Context, servers []*v1.Server) ([]*v1.Server, error) {
	user := auth.GetUserFromContext(ctx)
	if user == nil {
		return nil, connect.NewError(connect.CodeUnauthenticated, fmt.Errorf("not authenticated"))
	}
	all, err := s.enforcer.Enforce(user.Roles, optionsv1.ResourceType_RESOURCE_TYPE_SERVERS, optionsv1.ActionType_ACTION_TYPE_READ, "*")
	if err != nil {
		s.log.Error("RBAC enforcement error: %v", err)
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	if all {
		return servers, nil
	}
	readable := make([]*v1.Server, 0, len(servers))
	for _, server := range servers {
		allowed, err := s.enforcer.Enforce(user.Roles, optionsv1.ResourceType_RESOURCE_TYPE_SERVERS, optionsv1.ActionType_ACTION_TYPE_READ, server.Id)
		if err != nil {
			s.log.Error("RBAC enforcement error: %v", err)
			return nil, connect.NewError(connect.CodeInternal, err)
		}
		if allowed {
			readable = append(readable, server)
		}
	}
	return readable, nil
}

// Returns a server with live Docker status and cached metrics
func (s *ServerService) GetServer(ctx context.Context, req *connect.Request[v1.GetServerRequest]) (*connect.Response[v1.GetServerResponse], error) {
	server, err := getServer(ctx, s.store, req.Msg.Id)
	if err != nil {
		return nil, err
	}

	if err := s.store.HydrateProxyPorts(ctx, server); err != nil {
		s.log.Error("Failed to hydrate proxy port: %v", err)
	}

	if server.ContainerId != "" {
		status, err := s.docker.GetContainerStatus(ctx, server.ContainerId)
		if err == nil {
			server.Status = status
		}
	}

	s.applyMetrics(server)
	server.Favicon = s.serverFavicon(server)

	return connect.NewResponse(&v1.GetServerResponse{
		Server: server.Redact(),
	}), nil
}

func (s *ServerService) CreateServer(ctx context.Context, req *connect.Request[v1.CreateServerRequest]) (*connect.Response[v1.CreateServerResponse], error) {
	msg := req.Msg

	modLoader := msg.ModLoader

	var modpack *v1.IndexedModpack
	if msg.ModpackId != "" {
		var err error
		modpack, err = s.store.GetIndexedModpack(ctx, msg.ModpackId)
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid modpack"))
		}

		loader, ok := modpackPlatformLoader(ctx, s.store, modpack)
		if !ok {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("unsupported modpack indexer %q", modpack.Indexer))
		}
		modLoader = loader

		if msg.McVersion == "" && len(modpack.GameVersions) > 0 {
			msg.McVersion = minecraft.FindMostRecentMinecraftVersion(modpack.GameVersions)
		}

		// Enforce minimum 4GB memory for modpack servers
		if msg.Memory < 4096 {
			msg.Memory = 4096
		}
	}

	if msg.Name == "" || msg.McVersion == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("name and MC version are required"))
	}

	proxyHostnames, err := proxy.NormalizeHostnames(msg.ProxyHostnames)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	proxyListenerID := msg.ProxyListenerId
	port := int(msg.Port)

	if len(proxyHostnames) > 0 {
		// Reject hostname routing while proxy is disabled
		if !s.proxy.Enabled() {
			return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("proxy is disabled"))
		}

		if proxyListenerID != "" {
			listener, err := s.store.GetProxyListener(ctx, proxyListenerID)
			if err != nil || !listener.Enabled {
				return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid or disabled proxy listener"))
			}
			port = int(listener.Port)
		} else {
			listeners, err := s.store.ListProxyListeners(ctx)
			if err != nil || len(listeners) == 0 {
				return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("no proxy listeners configured"))
			}

			var defaultListener *v1.ProxyListener
			for _, l := range listeners {
				if l.IsDefault && l.Enabled {
					defaultListener = l
					break
				}
			}
			if defaultListener == nil {
				for _, l := range listeners {
					if l.Enabled {
						defaultListener = l
						break
					}
				}
			}
			if defaultListener == nil {
				return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("no enabled proxy listeners available"))
			}
			proxyListenerID = defaultListener.Id
			port = int(defaultListener.Port)
		}
	} else {
		if port == 0 {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("port is required for non-proxy servers"))
		}
	}

	// Only pin explicit valid tags otherwise derive from Java version
	dockerImage := msg.DockerImage
	if !docker.IsValidRuntimeTag(dockerImage) {
		dockerImage = ""
	}

	// Resolve required Java major version from Mojang version metadata
	javaVersion, err := docker.RequiredJavaMajor(msg.McVersion)
	if err != nil {
		if errors.Is(err, minecraft.ErrVersionUnknown) {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
		return nil, connect.NewError(connect.CodeUnavailable, err)
	}

	if err := s.allocateAdditionalPorts(ctx, msg.AdditionalPorts); err != nil {
		return nil, connect.NewError(connect.CodeResourceExhausted, err)
	}
	additionalPorts, err := normalizeAdditionalPorts(msg.AdditionalPorts, proxyHostnames, s.proxy.Enabled())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	serverUUID := uuid.New().String()

	// Reserve server ports and hostnames until saved to DB
	proxyOn := s.proxy.Enabled()
	netOwner := proxy.NetOwner{Kind: proxy.OwnerServer, ID: serverUUID}
	var netReqs []proxy.NetRequest
	if len(proxyHostnames) > 0 {
		netReqs = proxy.ServerProxiedNetRequests(proxyHostnames, port, additionalPorts, proxyOn, false)
	} else {
		netReqs = proxy.ServerDirectNetRequests(port, additionalPorts, proxyOn)
	}
	netClaim, err := checkoutNetwork(ctx, s.proxy, s.log, netOwner, netReqs)
	if err != nil {
		return nil, err
	}
	defer netClaim.Release()
	serverDataDir := fmt.Sprintf("%s_%s", files.SanitizePathName(msg.Name), serverUUID)
	serverDataPath := filepath.Join(s.config.Storage.DataDir, "servers", serverDataDir)
	if err := validateServerDockerOverrides(ctx, s.authManager, msg.DockerOverrides, nil); err != nil {
		return nil, err
	}
	if err := validateBindSources(ctx, s.authManager, serverDataPath, msg.DockerOverrides.GetVolumes(), nil); err != nil {
		return nil, err
	}

	server := &v1.Server{
		Id:              serverUUID,
		Name:            msg.Name,
		Description:     msg.Description,
		ModLoader:       modLoader,
		McVersion:       msg.McVersion,
		Status:          v1.ServerStatus_SERVER_STATUS_CREATING,
		Port:            int32(port),
		ProxyHostnames:  proxyHostnames,
		ProxyListenerId: proxyListenerID,
		MaxPlayers:      msg.MaxPlayers,
		Memory:          msg.Memory,
		MemoryMin:       msg.MemoryMin,
		MemoryMax:       msg.MemoryMax,
		DataPath:        serverDataPath,
		JavaVersion:     int32(javaVersion),
		DockerImage:     dockerImage,
		AutoStart:       msg.AutoStart,
		Detached:        msg.Detached,
		AdditionalPorts: additionalPorts,
		DockerOverrides: msg.DockerOverrides,
	}

	if server.MaxPlayers == 0 {
		server.MaxPlayers = 20
	}
	if server.Memory == 0 {
		server.Memory = 4096
	}
	if server.ModLoader == v1.ModLoader_MOD_LOADER_UNSPECIFIED {
		server.ModLoader = v1.ModLoader_MOD_LOADER_VANILLA
	}

	if err := runtimespec.NormalizeServerMemory(server); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	// Proxied servers always use default Minecraft container port
	if len(server.ProxyHostnames) > 0 && proxyListenerID != "" {
		server.Port = int32(storage.MinecraftDefaultPort)
		if err := s.store.HydrateProxyPorts(ctx, server); err != nil {
			s.log.Error("Failed to hydrate proxy port: %v", err)
		}
	}

	if err := os.MkdirAll(server.DataPath, 0755); err != nil {
		s.log.Error("Failed to create data directory: %v", err)
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to create server directory"))
	}

	// Import world before inserting DB row so failures stay clean
	importedLevelName := ""
	if msg.WorldUploadSessionId != "" {
		levelName, err := s.importUploadedWorld(server, msg.WorldUploadSessionId)
		if err != nil {
			os.RemoveAll(server.DataPath)
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("world import failed: %w", err))
		}
		importedLevelName = levelName
	}

	if err := s.store.CreateServer(ctx, server); err != nil {
		s.log.Error("Failed to create server: %v", err)
		os.RemoveAll(server.DataPath)
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to create server"))
	}
	netClaim.Confirm()
	s.rec.Record(ctx, server.Id, v1.ServerActionKind_SERVER_ACTION_KIND_SERVER_CREATE, nil, "created the server")

	// Sync proxy routes and start auto-managed listener sockets
	syncRoutes(ctx, s.proxy, s.log, "after server create")

	serverConfig := s.serverPropertiesOrDefault(ctx, server.Id)
	if importedLevelName != "" {
		serverConfig.Level = &importedLevelName
	}

	// Sync heap sizing into read-only server properties
	runtimespec.SyncPropertiesMemory(serverConfig, server)

	if err := s.store.UpdateServerProperties(ctx, serverConfig); err != nil {
		s.log.Error("Failed to update server config with memory settings: %v", err)
	}

	if modpack != nil {
		if err := s.applyModpackSelection(ctx, server, serverConfig, modpack, msg.ModpackVersionId); err != nil {
			return nil, connect.NewError(connect.CodeInternal, err)
		}
		if err := s.store.UpdateServerProperties(ctx, serverConfig); err != nil {
			s.log.Error("Failed to update server config with modpack settings: %v", err)
		}
	}

	// Provisioning and container creation happen on first start
	if msg.StartImmediately {
		server.Status = v1.ServerStatus_SERVER_STATUS_PROVISIONING
		if err := s.store.UpdateServer(ctx, server); err != nil {
			s.log.Error("Failed to update server status: %v", err)
		}
		s.runLifecycleAsync(ctx, server, 2*time.Hour, "start newly created", s.lifecycle.Start)
	} else {
		server.Status = v1.ServerStatus_SERVER_STATUS_STOPPED
		if err := s.store.UpdateServer(ctx, server); err != nil {
			s.log.Error("Failed to update server status: %v", err)
		}
		s.log.Info("Server %s created but not started immediately", server.Id)
	}

	return connect.NewResponse(&v1.CreateServerResponse{
		Server: server.Redact(),
	}), nil
}

// Updates server settings and recreates container when required
func (s *ServerService) UpdateServer(ctx context.Context, req *connect.Request[v1.UpdateServerRequest]) (*connect.Response[v1.UpdateServerResponse], error) {
	msg := req.Msg

	server, err := getServer(ctx, s.store, msg.Id)
	if err != nil {
		return nil, err
	}

	needsRecreation := false
	originalMemory := server.Memory
	originalModLoader := server.ModLoader
	originalMCVersion := server.McVersion
	originalDockerImage := server.DockerImage

	if msg.Name != "" {
		server.Name = msg.Name
	}
	if msg.Description != "" {
		server.Description = msg.Description
	}
	if msg.Port != nil && int(*msg.Port) != int(server.Port) {
		newPort := int(*msg.Port)

		if len(server.ProxyHostnames) > 0 {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("cannot change port for proxy-enabled servers"))
		}

		if newPort < 1 || newPort > 65535 {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid port %d", newPort))
		}

		server.Port = int32(newPort)
		needsRecreation = true
	}
	if msg.MaxPlayers > 0 && msg.MaxPlayers != server.MaxPlayers {
		server.MaxPlayers = msg.MaxPlayers
		needsRecreation = true
	}
	if msg.Memory > 0 || msg.MemoryMin > 0 || msg.MemoryMax > 0 {
		originalMemoryMin := server.MemoryMin
		originalMemoryMax := server.MemoryMax
		if msg.Memory > 0 {
			server.Memory = msg.Memory
		}

		// Reset zeroed heap limits to normalized defaults
		server.MemoryMin = msg.MemoryMin
		server.MemoryMax = msg.MemoryMax
		if err := runtimespec.NormalizeServerMemory(server); err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}

		if server.Memory != originalMemory || server.MemoryMin != originalMemoryMin || server.MemoryMax != originalMemoryMax {
			needsRecreation = true
			if err := s.store.SyncServerPropertiesWithServer(ctx, server); err != nil {
				s.log.Error("Failed to sync server config memory: %v", err)
			}
		}
	}
	if msg.ModLoader != v1.ModLoader_MOD_LOADER_UNSPECIFIED && msg.ModLoader != originalModLoader {
		server.ModLoader = msg.ModLoader
		// Clear modpack link when switching away from pack loaders
		if minecraft.PackSourceFor(msg.ModLoader) == optionsv1.PackSource_PACK_SOURCE_UNSPECIFIED {
			server.ModpackId = ""
			clearModpackState(server)
		}
		needsRecreation = true
	}
	if msg.McVersion != "" && msg.McVersion != originalMCVersion {
		server.McVersion = msg.McVersion
		needsRecreation = true
	}
	if msg.DockerImage != "" && msg.DockerImage != originalDockerImage {
		if !docker.IsValidRuntimeTag(msg.DockerImage) {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("unknown runtime image tag %q", msg.DockerImage))
		}
		server.DockerImage = msg.DockerImage
		needsRecreation = true
	}
	if msg.AutoStart != nil {
		server.AutoStart = *msg.AutoStart
	}
	if msg.Detached != nil {
		server.Detached = *msg.Detached
	}

	if len(msg.AdditionalPorts) > 0 {
		if err := s.allocateAdditionalPorts(ctx, msg.AdditionalPorts); err != nil {
			return nil, connect.NewError(connect.CodeResourceExhausted, err)
		}
		additionalPorts, err := normalizeAdditionalPorts(msg.AdditionalPorts, server.ProxyHostnames, s.proxy.Enabled())
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
		if !networkPortsEqual(additionalPorts, server.AdditionalPorts) {
			server.AdditionalPorts = additionalPorts
			needsRecreation = true
		}
	} else if msg.ClearAdditionalPorts && len(server.AdditionalPorts) > 0 {
		server.AdditionalPorts = nil
		needsRecreation = true
	}

	if msg.DockerOverrides != nil {
		if err := validateServerDockerOverrides(ctx, s.authManager, msg.DockerOverrides, server.DockerOverrides); err != nil {
			return nil, err
		}
		if err := validateBindSources(ctx, s.authManager, server.DataPath, msg.DockerOverrides.GetVolumes(), server.DockerOverrides.GetVolumes()); err != nil {
			return nil, err
		}

		if !proto.Equal(server.DockerOverrides, msg.DockerOverrides) {
			server.DockerOverrides = msg.DockerOverrides
			needsRecreation = true
		}
	}

	if msg.ModpackId != "" {
		serverConfig := s.serverPropertiesOrDefault(ctx, server.Id)

		modpack, err := s.store.GetIndexedModpack(ctx, msg.ModpackId)
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid modpack"))
		}
		if err := s.applyModpackSelection(ctx, server, serverConfig, modpack, msg.ModpackVersionId); err != nil {
			return nil, connect.NewError(connect.CodeInternal, err)
		}
		needsRecreation = true

		if err := s.store.UpdateServerProperties(ctx, serverConfig); err != nil {
			s.log.Error("Failed to update server config with modpack settings: %v", err)
		}
	}

	// Reserve updated ports and hostnames until saved to DB
	proxyOn := s.proxy.Enabled()
	var netReqs []proxy.NetRequest
	if len(server.ProxyHostnames) > 0 {
		netReqs = proxy.PortNetRequests(server.AdditionalPorts, server.ProxyHostnames, proxyOn)
		if listener, lerr := s.store.GetProxyListener(ctx, server.ProxyListenerId); lerr == nil && listener != nil {
			netReqs = proxy.ServerProxiedNetRequests(server.ProxyHostnames, int(listener.Port), server.AdditionalPorts, proxyOn, server.ProxyCatchAll)
		}
	} else {
		netReqs = proxy.ServerDirectNetRequests(int(server.Port), server.AdditionalPorts, proxyOn)
	}
	netClaim, err := checkoutNetwork(ctx, s.proxy, s.log, proxy.NetOwner{Kind: proxy.OwnerServer, ID: server.Id}, netReqs)
	if err != nil {
		return nil, err
	}
	defer netClaim.Release()

	if err := s.store.UpdateServer(ctx, server); err != nil {
		s.log.Error("Failed to update server: %v", err)
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to update server"))
	}
	netClaim.Confirm()

	// Sync proxy routes with updated server ports and hostnames
	syncRoutes(ctx, s.proxy, s.log, "after server update")

	if needsRecreation {
		s.recreateAfterConfigChange(ctx, server)
	}

	if err := s.store.HydrateProxyPorts(ctx, server); err != nil {
		s.log.Error("Failed to hydrate proxy port: %v", err)
	}

	return connect.NewResponse(&v1.UpdateServerResponse{
		Server: server.Redact(),
	}), nil
}

// Configures server mod loader and properties for selected modpack
func (s *ServerService) applyModpackSelection(ctx context.Context, server *v1.Server, serverConfig *v1.ServerProperties, modpack *v1.IndexedModpack, versionID string) error {
	loader, ok := modpackPlatformLoader(ctx, s.store, modpack)
	if !ok {
		return fmt.Errorf("unsupported modpack indexer %q", modpack.Indexer)
	}
	server.ModLoader = loader
	if server.ModpackId != modpack.Id {
		server.ModpackId = modpack.Id
		clearModpackState(server)
	}

	// Clear previous modpack fields before applying new selection
	clearPackSelection(serverConfig)

	pinned := versionID != "" && versionID != "latest"
	switch indexers.PackSourceFor(modpack.Indexer) {
	case optionsv1.PackSource_PACK_SOURCE_ZIP:
		staged, err := s.stageManualModpack(ctx, server, modpack)
		if err != nil {
			return err
		}
		serverConfig.CfModpackZip = &staged
	case optionsv1.PackSource_PACK_SOURCE_CURSEFORGE:
		slug := modpack.Slug
		serverConfig.CfSlug = &slug
		if pinned {
			fileID := versionID
			serverConfig.CfFileId = &fileID
		}
	case optionsv1.PackSource_PACK_SOURCE_MODRINTH:
		project := modpack.IndexerId
		serverConfig.ModrinthModpack = &project
		if pinned {
			pin := versionID
			serverConfig.ModrinthVersion = &pin
		} else {
			versionType := "release"
			serverConfig.ModrinthModpackVersionType = &versionType
		}
		downloadDeps := "required"
		serverConfig.ModrinthDownloadDependencies = &downloadDeps
	default:
		return fmt.Errorf("unsupported modpack indexer %q", modpack.Indexer)
	}

	// Apply modpack logo as server icon unless user uploaded one
	s.adoptModpackIcon(ctx, server, modpack)
	s.rec.Record(ctx, server.Id, v1.ServerActionKind_SERVER_ACTION_KIND_MODPACK_SELECT, metrics.Attrs{"modpack": modpack.Name}, "selected modpack %s", modpack.Name)
	return nil
}

// Resets tracked modpack version and update notification fields
func clearModpackState(server *v1.Server) {
	server.ModpackVersionId = ""
	server.ModpackUpdateVersionId = ""
	server.ModpackUpdateVersionName = ""
	server.ModpackUpdateFileDate = nil
	server.ModpackUpdateDismissedId = ""
}

// Dismisses the advertised modpack update notification for a server
func (s *ServerService) DismissModpackUpdate(ctx context.Context, req *connect.Request[v1.DismissModpackUpdateRequest]) (*connect.Response[v1.DismissModpackUpdateResponse], error) {
	server, err := getServer(ctx, s.store, req.Msg.Id)
	if err != nil {
		return nil, err
	}
	versionID := req.Msg.VersionId
	if versionID == "" || versionID != server.ModpackUpdateVersionId {
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("no modpack update %q is advertised for this server", versionID))
	}
	if err := s.store.UpdateServerFields(ctx, server.Id, map[string]any{"modpack_update_dismissed_id": versionID}); err != nil {
		s.log.Error("Failed to dismiss modpack update: %v", err)
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to dismiss modpack update"))
	}
	server.ModpackUpdateDismissedId = versionID
	if err := s.store.HydrateProxyPorts(ctx, server); err != nil {
		s.log.Error("Failed to hydrate proxy port: %v", err)
	}
	s.applyMetrics(server)
	server.Favicon = s.serverFavicon(server)
	return connect.NewResponse(&v1.DismissModpackUpdateResponse{Server: server.Redact()}), nil
}

// Clears CurseForge and Modrinth pack selection properties
func clearPackSelection(cfg *v1.ServerProperties) {
	cfg.CfPageUrl = nil
	cfg.CfSlug = nil
	cfg.CfFileId = nil
	cfg.CfModpackZip = nil
	cfg.ModrinthModpack = nil
	cfg.ModrinthVersion = nil
}

// Copies a manually uploaded modpack archive into server data dir
func (s *ServerService) stageManualModpack(ctx context.Context, server *v1.Server, modpack *v1.IndexedModpack) (string, error) {
	packFiles, err := s.store.GetIndexedModpackFiles(ctx, modpack.Id)
	if err != nil || len(packFiles) == 0 {
		return "", fmt.Errorf("uploaded modpack has no archive")
	}
	src := packFiles[0].DownloadUrl
	ext := filepath.Ext(src)
	if ext == "" {
		ext = ".zip"
	}
	// Include modpack ID in filename so changes trigger reprovisioning
	staged := fmt.Sprintf("modpack-%s%s", modpack.Id, ext)
	if err := os.MkdirAll(server.DataPath, 0755); err != nil {
		return "", fmt.Errorf("failed to create server data dir: %w", err)
	}
	if err := files.CopyFile(src, filepath.Join(server.DataPath, staged)); err != nil {
		return "", fmt.Errorf("failed to stage modpack archive: %w", err)
	}
	return "/data/" + staged, nil
}

// Recreates container after config changes or removes stopped container
func (s *ServerService) recreateAfterConfigChange(ctx context.Context, server *v1.Server) {
	if server.ContainerId == "" {
		return
	}

	wasRunning := false
	if status, err := s.docker.GetContainerStatus(ctx, server.ContainerId); err == nil {
		switch status {
		case v1.ServerStatus_SERVER_STATUS_RUNNING, v1.ServerStatus_SERVER_STATUS_STARTING, v1.ServerStatus_SERVER_STATUS_UNHEALTHY, v1.ServerStatus_SERVER_STATUS_PAUSED:
			wasRunning = true
		}
	}

	// Recreate running servers through the full lifecycle manager
	if wasRunning {
		s.runLifecycleAsync(ctx, server, 2*time.Hour, "recreate", s.lifecycle.Recreate)
		return
	}

	if err := s.docker.RemoveContainer(ctx, server.ContainerId); err != nil {
		s.log.Debug("Failed to remove container after update (may not exist): %v", err)
	}
	server.ContainerId = ""
	server.Status = v1.ServerStatus_SERVER_STATUS_STOPPED
	if err := s.store.UpdateServer(ctx, server); err != nil {
		s.log.Error("Failed to update server after container removal: %v", err)
	}
	s.rec.Record(ctx, server.Id, v1.ServerActionKind_SERVER_ACTION_KIND_CONTAINER_REMOVE, nil, "removed the container so new settings apply on next start")
}

// Uses modpack logo as server icon unless custom icon uploaded
func (s *ServerService) adoptModpackIcon(ctx context.Context, server *v1.Server, modpack *v1.IndexedModpack) {
	if server.IconSource == v1.IconSource_ICON_SOURCE_UPLOAD || modpack.LogoUrl == "" {
		return
	}
	iconPNG, err := provisioner.FetchServerIcon(ctx, s.config.Server.UserAgent, modpack.LogoUrl)
	if err != nil {
		s.log.Warn("Modpack icon fetch failed for %s: %v", server.Name, err)
		return
	}
	if err := files.WriteFileUnder(server.DataPath, "server-icon.png", iconPNG, 0644); err != nil {
		s.log.Error("Failed to write modpack icon: %v", err)
		return
	}
	server.IconSource = v1.IconSource_ICON_SOURCE_MODPACK
}

// Converts an uploaded image into server-icon.png and refreshes routes
func (s *ServerService) UploadServerIcon(ctx context.Context, req *connect.Request[v1.UploadServerIconRequest]) (*connect.Response[v1.UploadServerIconResponse], error) {
	server, err := getServer(ctx, s.store, req.Msg.Id)
	if err != nil {
		return nil, err
	}
	if len(req.Msg.Image) == 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("image data is required"))
	}
	if len(req.Msg.Image) > provisioner.MaxIconBytes {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("image must be under %d MB", provisioner.MaxIconBytes>>20))
	}

	iconPNG, err := provisioner.ConvertServerIcon(req.Msg.Image)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	if err := files.WriteFileUnder(server.DataPath, "server-icon.png", iconPNG, 0644); err != nil {
		s.log.Error("Failed to write server icon: %v", err)
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to save icon"))
	}

	server.IconSource = v1.IconSource_ICON_SOURCE_UPLOAD
	if err := s.store.UpdateServer(ctx, server); err != nil {
		s.log.Error("Failed to persist icon source: %v", err)
	}
	s.rec.Record(ctx, server.Id, v1.ServerActionKind_SERVER_ACTION_KIND_ICON_UPLOAD, nil, "uploaded a server icon")

	// Refresh proxy routes so synthetic status reflects new icon
	if err := s.proxy.SyncServerRoutes(ctx, server); err != nil {
		s.log.Warn("Route refresh after icon upload failed: %v", err)
	}

	favicon := "data:image/png;base64," + base64.StdEncoding.EncodeToString(iconPNG)
	return connect.NewResponse(&v1.UploadServerIconResponse{
		Favicon: favicon,
	}), nil
}

// Deletes a server, its modules, container, data, and routes
func (s *ServerService) DeleteServer(ctx context.Context, req *connect.Request[v1.DeleteServerRequest]) (*connect.Response[v1.DeleteServerResponse], error) {
	server, err := getServer(ctx, s.store, req.Msg.Id)
	if err != nil {
		return nil, err
	}

	// Remove attached modules along with their containers and tokens
	if s.moduleManager != nil {
		modules, err := s.store.ListServerModules(ctx, server.Id)
		if err == nil {
			for _, mod := range modules {
				if err := s.moduleManager.DeleteModule(ctx, mod.Id); err != nil {
					s.log.Error("Failed to delete module %s: %v", mod.Id, err)
				}
			}
		}
	}

	if server.ContainerId != "" {
		if _, err := s.docker.StopContainer(ctx, server.ContainerId, 30); err != nil {
			s.log.Error("Failed to stop container: %v", err)
		}
		if err := s.docker.RemoveContainer(ctx, server.ContainerId); err != nil {
			s.log.Error("Failed to remove container: %v", err)
		}
	}

	if err := s.store.DeleteServer(ctx, req.Msg.Id); err != nil {
		s.log.Error("Failed to delete server: %v", err)
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to delete server"))
	}

	if err := os.RemoveAll(server.DataPath); err != nil {
		s.log.Error("Failed to delete server data: %v", err)
	}

	// Remove deleted server routes and stats from proxy
	syncRoutes(ctx, s.proxy, s.log, "after server delete")
	if s.proxy != nil {
		s.proxy.DropOwnerStats(server.Id)
	}

	return connect.NewResponse(&v1.DeleteServerResponse{}), nil
}

// Starts a server asynchronously including provisioning and container creation
func (s *ServerService) StartServer(ctx context.Context, req *connect.Request[v1.StartServerRequest]) (*connect.Response[v1.StartServerResponse], error) {
	server, err := getServer(ctx, s.store, req.Msg.Id)
	if err != nil {
		return nil, err
	}

	// Acquire startup lock before marking server as provisioning
	if err := s.lifecycle.BeginStart(server.Id); err != nil {
		// Treat duplicate start clicks as idempotent while starting
		if s.lifecycle.IsStarting(server.Id) {
			return connect.NewResponse(&v1.StartServerResponse{
				Status: v1.ServerStatus_SERVER_STATUS_PROVISIONING,
			}), nil
		}
		return nil, connect.NewError(connect.CodeFailedPrecondition, err)
	}

	if err := s.store.UpdateServerFields(ctx, server.Id, map[string]any{"status": v1.ServerStatus_SERVER_STATUS_PROVISIONING}); err != nil {
		s.log.Error("Failed to update server status: %v", err)
	}

	s.lifecycle.RunStartAsync(detach(ctx), server.Id)

	return connect.NewResponse(&v1.StartServerResponse{
		Status: v1.ServerStatus_SERVER_STATUS_PROVISIONING,
	}), nil
}

// Gracefully stops a server asynchronously
func (s *ServerService) StopServer(ctx context.Context, req *connect.Request[v1.StopServerRequest]) (*connect.Response[v1.StopServerResponse], error) {
	server, err := getServer(ctx, s.store, req.Msg.Id)
	if err != nil {
		return nil, err
	}

	if server.ContainerId == "" {
		if err := s.store.UpdateServerFields(ctx, server.Id, map[string]any{"status": v1.ServerStatus_SERVER_STATUS_STOPPED}); err != nil {
			s.log.Error("Failed to update server status: %v", err)
		}
		return connect.NewResponse(&v1.StopServerResponse{
			Status: v1.ServerStatus_SERVER_STATUS_STOPPED,
		}), nil
	}

	if err := s.store.UpdateServerFields(ctx, server.Id, map[string]any{"status": v1.ServerStatus_SERVER_STATUS_STOPPING}); err != nil {
		s.log.Error("Failed to update server status: %v", err)
	}

	s.runLifecycleAsync(ctx, server, 15*time.Minute, "stop", s.lifecycle.Stop)

	return connect.NewResponse(&v1.StopServerResponse{
		Status: v1.ServerStatus_SERVER_STATUS_STOPPING,
	}), nil
}

// Restarts a server asynchronously
func (s *ServerService) RestartServer(ctx context.Context, req *connect.Request[v1.RestartServerRequest]) (*connect.Response[v1.RestartServerResponse], error) {
	server, err := getServer(ctx, s.store, req.Msg.Id)
	if err != nil {
		return nil, err
	}

	s.runLifecycleAsync(ctx, server, 2*time.Hour, "restart", s.lifecycle.Restart)

	return connect.NewResponse(&v1.RestartServerResponse{
		Status: v1.ServerStatus_SERVER_STATUS_STARTING,
	}), nil
}

// Destroys and recreates the container from scratch
func (s *ServerService) RecreateServer(ctx context.Context, req *connect.Request[v1.RecreateServerRequest]) (*connect.Response[v1.RecreateServerResponse], error) {
	server, err := getServer(ctx, s.store, req.Msg.Id)
	if err != nil {
		return nil, err
	}

	s.runLifecycleAsync(ctx, server, 2*time.Hour, "recreate", s.lifecycle.Recreate)

	return connect.NewResponse(&v1.RecreateServerResponse{
		Status: v1.ServerStatus_SERVER_STATUS_CREATING,
	}), nil
}

// Sends a console command to a running server
func (s *ServerService) SendCommand(ctx context.Context, req *connect.Request[v1.SendCommandRequest]) (*connect.Response[v1.SendCommandResponse], error) {
	silent := false
	if req.Msg.Silent != nil {
		silent = *req.Msg.Silent
	}

	output, err := s.sender.Run(ctx, req.Msg.Id, req.Msg.Command, silent)
	switch {
	case errors.Is(err, command.ErrEmptyCommand):
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	case errors.Is(err, command.ErrServerNotFound):
		return nil, connect.NewError(connect.CodeNotFound, err)
	case errors.Is(err, command.ErrNoContainer), errors.Is(err, command.ErrNotRunning):
		return nil, connect.NewError(connect.CodeFailedPrecondition, err)
	case err != nil:
		s.log.Error("Failed to execute command: %v", err)
		return connect.NewResponse(&v1.SendCommandResponse{
			Success: false,
			Error:   err.Error(),
		}), nil
	}

	return connect.NewResponse(&v1.SendCommandResponse{
		Success: true,
		Output:  output,
	}), nil
}

// Predicts completions for a partially typed console command
func (s *ServerService) GetCommandCompletions(ctx context.Context, req *connect.Request[v1.GetCommandCompletionsRequest]) (*connect.Response[v1.GetCommandCompletionsResponse], error) {
	result, err := s.completion.GetCompletion(ctx, req.Msg.Id, req.Msg.Command, req.Msg.Cursor)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return nil, connect.NewError(connect.CodeCanceled, err)
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, connect.NewError(connect.CodeDeadlineExceeded, err)
		}
		s.log.Warn("Failed to get command completions for server %s: %v", req.Msg.Id, err)
		return nil, connect.NewError(connect.CodeInternal, err)
	}

	return connect.NewResponse(&v1.GetCommandCompletionsResponse{
		Tokens:       result.Tokens,
		ReplaceStart: result.ReplaceStart,
		ReplaceEnd:   result.ReplaceEnd,
		UsageHints:   result.UsageHints,
		Status:       result.Status,
	}), nil
}

// Reports whether the server's loader and version support completion
func (s *ServerService) IsCommandCompletionAvailable(ctx context.Context, req *connect.Request[v1.IsCommandCompletionAvailableRequest]) (*connect.Response[v1.IsCommandCompletionAvailableResponse], error) {
	available, err := s.completion.IsAvailable(ctx, req.Msg.Id)
	if err != nil {
		s.log.Warn("Failed to check command completion availability for server %s: %v", req.Msg.Id, err)
		return nil, connect.NewError(connect.CodeInternal, err)
	}

	return connect.NewResponse(&v1.IsCommandCompletionAvailableResponse{
		Available: available,
	}), nil
}

// Broadcasts a chat line in game under the given sender
func (s *ServerService) SendChat(ctx context.Context, req *connect.Request[v1.SendChatRequest]) (*connect.Response[v1.SendChatResponse], error) {
	err := s.sender.Chat(ctx, req.Msg.Id, req.Msg.Sender, req.Msg.Message)
	switch {
	case errors.Is(err, command.ErrEmptyMessage):
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	case errors.Is(err, command.ErrServerNotFound):
		return nil, connect.NewError(connect.CodeNotFound, err)
	case errors.Is(err, command.ErrNoContainer), errors.Is(err, command.ErrNotRunning):
		return nil, connect.NewError(connect.CodeFailedPrecondition, err)
	case err != nil:
		return nil, connect.NewError(connect.CodeUnavailable, err)
	}
	return connect.NewResponse(&v1.SendChatResponse{}), nil
}

// Reads the server's latest.log and uploads it to mclo.gs
func (s *ServerService) UploadToMCLogs(ctx context.Context, req *connect.Request[v1.UploadToMCLogsRequest]) (*connect.Response[v1.UploadToMCLogsResponse], error) {
	server, err := getServer(ctx, s.store, req.Msg.Id)
	if err != nil {
		return nil, err
	}

	content, size, err := readFileTailUnder(server.DataPath, filepath.Join("logs", "latest.log"), maxMCLogsBytes)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("log file not found"))
	}
	if err != nil {
		s.log.Error("Failed to read server log file: %v", err)
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to read log file"))
	}

	if size == 0 {
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("log file is empty"))
	}

	// Truncate to stay within the mclo.gs line limit
	content = lastLines(content, maxMCLogsLines)

	payload, _ := json.Marshal(map[string]string{
		"content": string(content),
		"source":  fmt.Sprintf("DiscoPanel-%s", server.Name),
	})

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, mcLogsUploadURL, bytes.NewReader(payload))
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to create request"))
	}
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := http.DefaultClient.Do(httpReq)
	if err != nil {
		s.log.Error("Failed to upload to mclo.gs: %v", err)
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to upload to mclo.gs"))
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to read mclo.gs response"))
	}

	var result struct {
		Success bool   `json:"success"`
		URL     string `json:"url"`
		Error   string `json:"error"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to parse mclo.gs response"))
	}

	if !result.Success {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("mclo.gs error: %s", result.Error))
	}

	return connect.NewResponse(&v1.UploadToMCLogsResponse{
		Url: result.URL,
	}), nil
}

// Returns recent structured console logs for a server
func (s *ServerService) GetServerLogs(ctx context.Context, req *connect.Request[v1.GetServerLogsRequest]) (*connect.Response[v1.GetServerLogsResponse], error) {
	tail := int(req.Msg.Tail)
	if tail <= 0 {
		tail = 100
	}

	server, err := getServer(ctx, s.store, req.Msg.Id)
	if err != nil {
		return nil, err
	}

	var protoLogs []*v1.LogEntry
	if s.logStreamer != nil {
		// Attach log stream automatically if not already following
		if server.ContainerId != "" {
			if err := s.logStreamer.StartStreaming(server.Id, server.ContainerId); err != nil {
				s.log.Warn("Failed to start log streaming for server %s: %v", server.Id, err)
			}
		}
		protoLogs = s.logStreamer.GetLogs(server.Id, tail)
	}

	return connect.NewResponse(&v1.GetServerLogsResponse{
		Logs:  protoLogs,
		Total: int32(len(protoLogs)),
	}), nil
}

// Clears buffered console logs for a server
func (s *ServerService) ClearServerLogs(ctx context.Context, req *connect.Request[v1.ClearServerLogsRequest]) (*connect.Response[v1.ClearServerLogsResponse], error) {
	server, err := getServer(ctx, s.store, req.Msg.Id)
	if err != nil {
		return nil, err
	}

	if s.logStreamer != nil {
		s.logStreamer.ClearLogs(server.Id)
	}

	return connect.NewResponse(&v1.ClearServerLogsResponse{}), nil
}

// Finds the next unused server port with free RCON port
func (s *ServerService) GetNextAvailablePort(ctx context.Context, req *connect.Request[v1.GetNextAvailablePortRequest]) (*connect.Response[v1.GetNextAvailablePortResponse], error) {
	// Ensure both game port and RCON offset port are unused
	nextPort, err := s.proxy.FindFreePort(ctx, proxy.FreePortOpts{
		Protocol:   v1.ModuleProtocol_MODULE_PROTOCOL_TCP,
		Start:      s.config.Proxy.PortRangeMin,
		End:        65535,
		RconShadow: true,
	})
	if err != nil {
		return nil, connect.NewError(connect.CodeResourceExhausted, err)
	}

	// Fetch used ports snapshot for UI port hints
	usedPorts, err := usedPortsProto(ctx, s.proxy)
	if err != nil {
		return nil, err
	}

	return connect.NewResponse(&v1.GetNextAvailablePortResponse{
		Port:      int32(nextPort),
		UsedPorts: usedPorts,
	}), nil
}

// Reports host physical memory and per-server reservations
func (s *ServerService) GetHostMemory(ctx context.Context, req *connect.Request[v1.GetHostMemoryRequest]) (*connect.Response[v1.GetHostMemoryResponse], error) {
	var totalMB int64
	if s.docker != nil {
		if dockerClient := s.docker.GetDockerClient(); dockerClient != nil {
			if info, err := dockerClient.Info(ctx); err == nil {
				totalMB = info.MemTotal / 1024 / 1024
			} else {
				s.log.Error("Failed to read docker host info: %v", err)
			}
		}
	}

	servers, err := s.store.ListServers(ctx)
	if err != nil {
		s.log.Error("Failed to list servers: %v", err)
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to get host memory"))
	}

	allocations := make([]*v1.ServerMemoryAllocation, 0, len(servers))
	for _, server := range servers {
		allocations = append(allocations, &v1.ServerMemoryAllocation{
			ServerId:   server.Id,
			ServerName: server.Name,
			Memory:     int32(server.Memory),
		})
	}

	return connect.NewResponse(&v1.GetHostMemoryResponse{
		TotalMb:     totalMB,
		Allocations: allocations,
	}), nil
}

// Ranges longer than this return bucketed averages
const rawHistoryWindow = 6 * time.Hour

// Returns stored metrics samples for one server's charts
func (s *ServerService) GetServerMetricsHistory(ctx context.Context, req *connect.Request[v1.GetServerMetricsHistoryRequest]) (*connect.Response[v1.GetServerMetricsHistoryResponse], error) {
	if _, err := s.store.GetServer(ctx, req.Msg.Id); err != nil {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("server not found"))
	}

	to := time.Now()
	if req.Msg.To != nil {
		to = req.Msg.To.AsTime()
	}
	from := to.Add(-time.Hour)
	if req.Msg.From != nil {
		from = req.Msg.From.AsTime()
	}
	if !from.Before(to) {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("from must be before to"))
	}

	resolution := int(req.Msg.Resolution)
	if resolution == 0 && to.Sub(from) > rawHistoryWindow {
		resolution = 300
	}

	rawSeconds := 0
	if s.metricsCollector != nil {
		rawSeconds = s.metricsCollector.HistorySampleSeconds()
	}
	samples, err := s.store.GetMetricsHistory(ctx, req.Msg.Id, from, to, resolution, rawSeconds)
	if err != nil {
		s.log.Error("Failed to load metrics history for %s: %v", req.Msg.Id, err)
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to load metrics history"))
	}

	return connect.NewResponse(&v1.GetServerMetricsHistoryResponse{
		Samples:    samples,
		Resolution: int32(resolution),
	}), nil
}

// Returns stored performance findings published by the doctor module
func (s *ServerService) GetServerPerformanceReport(ctx context.Context, req *connect.Request[v1.GetServerPerformanceReportRequest]) (*connect.Response[v1.GetServerPerformanceReportResponse], error) {
	server, err := getServer(ctx, s.store, req.Msg.Id)
	if err != nil {
		return nil, err
	}

	var agentConnected bool
	if s.metricsCollector != nil {
		if m := s.metricsCollector.GetMetrics(server.Id); m != nil {
			agentConnected = m.AgentConnected
		}
	}

	rows, err := s.store.GetFindingDismissals(ctx, server.Id)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to load dismissals: %w", err))
	}
	dismissals := make(map[string]*v1.FindingDismissal, len(rows))
	for _, d := range rows {
		dismissals[d.FindingId] = d
	}

	findings := runtimespec.ReadFindings(server.DataPath)
	for _, f := range findings {
		d, ok := dismissals[f.GetId()]
		f.Dismissed = ok && d.ContentHash == utils.FindingHash(f)
	}

	return connect.NewResponse(&v1.GetServerPerformanceReportResponse{
		Findings:       findings,
		AgentConnected: agentConnected,
	}), nil
}

// Dismisses or restores a performance finding for its current hash
func (s *ServerService) DismissPerformanceFinding(ctx context.Context, req *connect.Request[v1.DismissPerformanceFindingRequest]) (*connect.Response[v1.DismissPerformanceFindingResponse], error) {
	server, err := getServer(ctx, s.store, req.Msg.Id)
	if err != nil {
		return nil, err
	}
	if req.Msg.Restore {
		if err := s.store.DeleteFindingDismissal(ctx, server.Id, req.Msg.FindingId); err != nil {
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to restore finding: %w", err))
		}
		return connect.NewResponse(&v1.DismissPerformanceFindingResponse{}), nil
	}

	for _, f := range runtimespec.ReadFindings(server.DataPath) {
		if f.GetId() != req.Msg.FindingId {
			continue
		}
		dismissal := &v1.FindingDismissal{
			ServerId:    server.Id,
			FindingId:   f.GetId(),
			ContentHash: utils.FindingHash(f),
			DismissedAt: timestamppb.Now(),
		}
		if err := s.store.UpsertFindingDismissal(ctx, dismissal); err != nil {
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to dismiss finding: %w", err))
		}
		return connect.NewResponse(&v1.DismissPerformanceFindingResponse{}), nil
	}
	return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("finding not found"))
}

// Returns the activity ledger for one server
func (s *ServerService) GetServerActions(ctx context.Context, req *connect.Request[v1.GetServerActionsRequest]) (*connect.Response[v1.GetServerActionsResponse], error) {
	if _, err := s.store.GetServer(ctx, req.Msg.Id); err != nil {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("server not found"))
	}
	rows, err := s.store.GetServerActions(ctx, req.Msg.Id, uint(req.Msg.AfterId))
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to load actions: %w", err))
	}
	return connect.NewResponse(&v1.GetServerActionsResponse{Actions: rows}), nil
}

// Validates Docker overrides and gates privileged fields behind admin
func validateServerDockerOverrides(ctx context.Context, am *auth.Manager, next, prev *v1.DockerOverrides) error {
	if err := validateOverrideLabels(next); err != nil {
		return err
	}
	if err := validateLogDriver(next.GetLogDriver()); err != nil {
		return err
	}
	if err := validateHostOverrides(ctx, am, next, prev); err != nil {
		return err
	}
	if err := requireAdminChange(ctx, am, next.GetLogDriver() != prev.GetLogDriver(), "log_driver override"); err != nil {
		return err
	}
	if err := requireAdminChange(ctx, am, !maps.Equal(next.GetLabels(), prev.GetLabels()), "docker labels override"); err != nil {
		return err
	}
	if err := requireAdminChange(ctx, am, rootEnvOverridesChanged(next.GetEnvironment(), prev.GetEnvironment()), "root UID or GID environment override"); err != nil {
		return err
	}
	return nil
}

// Rejects unknown non-empty container log drivers
func validateLogDriver(driver string) error {
	if driver == "" || docker.IsValidLogDriver(driver) {
		return nil
	}
	return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("unsupported log driver %q", driver))
}

// Reports whether root UID or GID env entries changed
func rootEnvOverridesChanged(next, prev map[string]string) bool {
	return !maps.Equal(rootEnvOverrides(next), rootEnvOverrides(prev))
}

// Collects UID and GID env entries targeting root
func rootEnvOverrides(env map[string]string) map[string]string {
	var out map[string]string
	for k, v := range env {
		key := strings.TrimSpace(k)
		if !strings.EqualFold(key, "UID") && !strings.EqualFold(key, "GID") {
			continue
		}
		if isRootEnvValue(v) {
			if out == nil {
				out = make(map[string]string)
			}
			out[k] = v
		}
	}
	return out
}

// Reports whether an env value disables non-root privilege drop
func isRootEnvValue(raw string) bool {
	val := strings.TrimSpace(raw)
	if val == "" {
		return false
	}
	for _, part := range strings.Split(val, ":") {
		p := strings.TrimSpace(part)
		if strings.EqualFold(p, "root") {
			return true
		}
		if n, err := strconv.Atoi(p); err == nil && n <= 0 {
			return true
		}
	}
	return false
}

// Reads up to maxBytes from EOF inside baseDir safely
func readFileTailUnder(baseDir, rel string, maxBytes int64) ([]byte, int64, error) {
	file, info, err := files.OpenFileUnder(baseDir, rel)
	if err != nil {
		return nil, 0, err
	}
	defer file.Close()

	if !info.Mode().IsRegular() {
		return nil, 0, fmt.Errorf("file is not regular")
	}

	readSize := info.Size()
	var offset int64
	if readSize > maxBytes {
		offset = readSize - maxBytes
		readSize = maxBytes
	}
	buf := make([]byte, readSize)
	n, err := file.ReadAt(buf, offset)
	if err != nil && err != io.EOF {
		return nil, 0, err
	}
	content := buf[:n]

	// Drop partial leading line when seeking past file start
	if offset > 0 {
		if i := bytes.IndexByte(content, '\n'); i >= 0 {
			content = content[i+1:]
		}
	}
	return content, info.Size(), nil
}
