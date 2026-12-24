package metrics

import (
	"context"
	"errors"
	"io/fs"
	"slices"
	"sync"
	"time"

	storage "github.com/discohaus/discopanel/internal/db"
	"github.com/discohaus/discopanel/internal/docker"
	"github.com/discohaus/discopanel/pkg/config"
	"github.com/discohaus/discopanel/pkg/events"
	"github.com/discohaus/discopanel/pkg/files"
	"github.com/discohaus/discopanel/pkg/logger"
	"github.com/discohaus/discopanel/pkg/minecraft"
	agentv1 "github.com/discohaus/discopanel/pkg/proto/discopanel/agent/v1"
	v1 "github.com/discohaus/discopanel/pkg/proto/discopanel/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type ServerMetrics struct {
	ServerID      string
	CpuPercent    float64
	CpuCount      int
	MemoryUsage   float64 // MB
	DiskUsage     int64   // Bytes (total server data)
	DiskTotal     int64   // Bytes (volume total)
	DiskUsed      int64   // Bytes (volume used, all data)
	WorldSize     int64   // Bytes (world directory only)
	PlayersOnline int
	Tps           float64
	LastUpdated   time.Time

	// SLP fields
	SlpAvailable    bool
	SlpLatencyMs    int64
	Motd            string
	ServerVersion   string
	ProtocolVersion int
	PlayerSample    []string
	MaxPlayers      int
	SLPLastUpdated  time.Time

	// Agent-sourced metrics preferred over SLP when fresh
	AgentConnected     bool
	AgentJvmActive     bool      // True when javaagent sends JVM metrics
	AgentReady         bool      // True after agent reports server ready
	AgentTickUpdated   time.Time // Last TPS and MSPT sample time
	AgentRosterUpdated time.Time // Last agent roster update time
	AgentProcUpdated   time.Time // Last agent process sample time
	Mspt               float64   // Mean ms per tick
	MsptMax            float64   // Worst tick in the sample window
	HeapUsedMb         float64
	HeapMaxMb          float64
	ThreadCount        int
	ClassCount         int
	CpuQuotaCores      float64 // Cgroup CPU quota where zero means unlimited
	CpuThrottlePercent float64 // Percent of CFS periods throttled
	GCPauseCount       int64   // Pauses in the last sample window
	GCPauseTotalMs     float64
	GCPauseMaxMs       float64
	GCLogWindowAt      time.Time // Last gc.log sample timestamp
	StartupSeconds     float64
	HostTHPMode        string // Host transparent hugepage mode
	PSIAvailable       bool   // True when cgroup pressure stall info is available
	PSICpuSome         float64
	PSIMemSome         float64
	PSIMemFull         float64
	PSIIoSome          float64

	// Last process exit details from agent
	LastExitCode       int
	LastExitCrashed    bool
	LastExitOomKilled  bool
	LastExitBootFailed bool // True when runtime killed a hung startup
	LastExitWasReady   bool // Server reached ready before this exit
	LastExitedAt       time.Time
	LastExitExcerpt    string              // Beginning of crash report for display
	LastExitFatal      *agentv1.FatalError // Structured crash diagnosis from runtime

	// Active proxied connections
	ProxyActiveConns int64

	// Pauses disk sampling until server starts again
	DataPathMissing bool
}

// Converts current metrics into a history sample
func (m *ServerMetrics) Sample(serverID string) *v1.MetricsSample {
	// Omit heap and GC stats when agent is disconnected
	var heapUsed float64
	var gcCount int64
	var gcTotalMs, gcMaxMs float64
	if m.AgentConnected {
		heapUsed = m.HeapUsedMb
		gcCount, gcTotalMs, gcMaxMs = m.GCPauseCount, m.GCPauseTotalMs, m.GCPauseMaxMs
	}
	return &v1.MetricsSample{
		ServerId:         serverID,
		Timestamp:        timestamppb.Now(),
		Tps:              m.Tps,
		Mspt:             m.Mspt,
		Players:          int32(m.PlayersOnline),
		CpuPercent:       m.CpuPercent,
		MemoryMb:         m.MemoryUsage,
		HeapUsedMb:       heapUsed,
		DiskBytes:        m.DiskUsage,
		ProxyActiveConns: m.ProxyActiveConns,
		GcPauseCount:     gcCount,
		GcPauseTotalMs:   gcTotalMs,
		GcPauseMaxMs:     gcMaxMs,
	}
}

// Returns a deep copy safe for lock-free reading
func (m *ServerMetrics) snapshot() *ServerMetrics {
	if m == nil {
		return nil
	}
	cp := *m
	cp.PlayerSample = slices.Clone(m.PlayerSample)
	return &cp
}

// Cached usage sample for one module container
type ModuleStats struct {
	CpuPercent  float64
	MemoryUsage float64
	LastUpdated time.Time
}

// Max age for preferring agent stats over Docker
const agentProcFreshFor = 45 * time.Second

// Reports whether agent player roster is fresh
func (m *ServerMetrics) agentRosterFresh() bool {
	return m != nil && m.AgentConnected && time.Since(m.AgentRosterUpdated) < 90*time.Second
}

// Reports whether a connected agent confirms server is ready
func (m *ServerMetrics) agentHealthProof() bool {
	return m != nil && m.AgentConnected && m.AgentReady
}

// Configuration for metrics collector
type CollectorConfig struct {
	StatsInterval          time.Duration // Default 5s
	EventsInterval         time.Duration // Default 10s
	DiskInterval           time.Duration // Default 60s
	SLPInterval            time.Duration // Default 15s
	SLPTimeout             time.Duration // Default 5s
	SLPEnabled             bool          // Default true
	HistoryInterval        time.Duration // Default 30s
	ModpackVersionInterval time.Duration // Default 6h

	// Panel-side health thresholds using SLP pings
	HealthStartupGrace  time.Duration // Grace period before marking starting server unhealthy
	HealthFailThreshold int           // Consecutive failed pings before marking server unhealthy
}

// Returns default collector configuration
func DefaultConfig() CollectorConfig {
	return CollectorConfig{
		StatsInterval:          5 * time.Second,
		EventsInterval:         10 * time.Second,
		DiskInterval:           60 * time.Second,
		SLPInterval:            15 * time.Second,
		SLPTimeout:             5 * time.Second,
		SLPEnabled:             true,
		HistoryInterval:        30 * time.Second,
		ModpackVersionInterval: 6 * time.Hour,
		HealthStartupGrace:     15 * time.Minute,
		HealthFailThreshold:    3,
	}
}

// Fills unset config fields with their defaults
func (cc CollectorConfig) withDefaults() CollectorConfig {
	def := DefaultConfig()
	if cc.StatsInterval <= 0 {
		cc.StatsInterval = def.StatsInterval
	}
	if cc.EventsInterval <= 0 {
		cc.EventsInterval = def.EventsInterval
	}
	if cc.DiskInterval <= 0 {
		cc.DiskInterval = def.DiskInterval
	}
	if cc.SLPInterval <= 0 {
		cc.SLPInterval = def.SLPInterval
	}
	if cc.SLPTimeout <= 0 {
		cc.SLPTimeout = def.SLPTimeout
	}
	if cc.HistoryInterval <= 0 {
		cc.HistoryInterval = def.HistoryInterval
	}
	if cc.ModpackVersionInterval <= 0 {
		cc.ModpackVersionInterval = def.ModpackVersionInterval
	}
	if cc.HealthStartupGrace <= 0 {
		cc.HealthStartupGrace = def.HealthStartupGrace
	}
	if cc.HealthFailThreshold <= 0 {
		cc.HealthFailThreshold = def.HealthFailThreshold
	}
	return cc
}

// Tracks SLP results for one container run
type containerHealth struct {
	startedAt        time.Time
	everHealthy      bool
	consecutiveFails int
}

// Previous derived health state for one server
type lifecycleState struct {
	healthy bool // True when server was last seen running
}

// Collects server metrics in the background
type Collector struct {
	store  *storage.Store
	docker *docker.Client
	config *config.Config
	log    *logger.Logger
	bus    *events.Bus
	rec    *Recorder

	metrics map[string]*ServerMetrics
	mu      sync.RWMutex

	// Tracks prior health state for lifecycle events
	lifecycle   map[string]lifecycleState
	lifecycleMu sync.Mutex

	// Per-container SLP health state
	health   map[string]*containerHealth
	healthMu sync.Mutex

	// Container IDs belonging to Minecraft servers
	serverContainers   map[string]bool
	serverContainersMu sync.Mutex

	// Cached module container stats by module ID
	moduleStats   map[string]*ModuleStats
	moduleStatsMu sync.RWMutex

	// Previous proxy traffic counters for delta calculation
	proxyTraffic    func() map[string]*v1.ProxyRoute
	lastProxyTotals map[string]*v1.ProxyRoute

	running  bool
	stopChan chan struct{}
	wg       sync.WaitGroup

	collectorConfig CollectorConfig
}

// Sets activity recorder for modpack update notices
func (c *Collector) SetRecorder(rec *Recorder) {
	c.rec = rec
}

// Sets callback providing live proxy traffic counters
func (c *Collector) SetProxyTrafficSource(fn func() map[string]*v1.ProxyRoute) {
	c.proxyTraffic = fn
}

// Creates a new metrics collector
func NewCollector(store *storage.Store, docker *docker.Client, cfg *config.Config, bus *events.Bus, log *logger.Logger, collectorCfg CollectorConfig) *Collector {
	cc := collectorCfg.withDefaults()

	return &Collector{
		store:           store,
		docker:          docker,
		config:          cfg,
		bus:             bus,
		log:             log,
		metrics:         make(map[string]*ServerMetrics),
		lifecycle:       make(map[string]lifecycleState),
		health:          make(map[string]*containerHealth),
		moduleStats:     make(map[string]*ModuleStats),
		collectorConfig: cc,
	}
}

// Starts background metrics collection
func (c *Collector) Start() error {
	c.mu.Lock()
	if c.running {
		c.mu.Unlock()
		return nil
	}
	c.running = true
	c.stopChan = make(chan struct{})
	c.mu.Unlock()

	c.log.Info("Starting metrics collector")

	initCtx, initCancel := context.WithTimeout(context.Background(), 10*time.Second)
	c.refreshServerContainers(initCtx)
	initCancel()

	// Refresh disk usage on server start and stop
	if c.bus != nil {
		c.bus.Subscribe(c.onLifecycleEvent)
	}

	loopCount := 5 // Stats, disk, lifecycle, history, and modpack version loops
	if c.collectorConfig.SLPEnabled {
		loopCount += 1
	}
	c.wg.Add(loopCount)
	go c.loop(c.collectorConfig.StatsInterval, c.collectDockerStats)
	go c.loop(c.collectorConfig.DiskInterval, c.collectDiskUsage)
	eventsInterval := c.collectorConfig.EventsInterval
	if eventsInterval <= 0 {
		eventsInterval = 10 * time.Second
	}
	// Initial pass records baseline without emitting events
	go c.loop(eventsInterval, c.detectLifecycleEvents)
	go c.collectHistoryLoop()
	go c.collectModpackVersionsLoop()
	if c.collectorConfig.SLPEnabled {
		go c.loop(c.collectorConfig.SLPInterval, c.collectSLPData)
	}

	return nil
}

// Runs fn now then on every tick until stop
func (c *Collector) loop(interval time.Duration, fn func()) {
	defer c.wg.Done()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	fn()
	for {
		select {
		case <-ticker.C:
			fn()
		case <-c.stopChan:
			return
		}
	}
}

// Stops background metrics collection
func (c *Collector) Stop() {
	c.mu.Lock()
	if !c.running {
		c.mu.Unlock()
		return
	}
	c.running = false
	close(c.stopChan)
	c.mu.Unlock()

	c.wg.Wait()
	c.log.Info("Metrics collector stopped")
}

// Returns a snapshot copy of metrics for one server
func (c *Collector) GetMetrics(serverID string) *ServerMetrics {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.metrics[serverID].snapshot()
}

// Returns snapshot copies of all server metrics
func (c *Collector) GetAllMetrics() map[string]*ServerMetrics {
	c.mu.RLock()
	defer c.mu.RUnlock()

	result := make(map[string]*ServerMetrics, len(c.metrics))
	for id, m := range c.metrics {
		result[id] = m.snapshot()
	}
	return result
}

// Returns cached stats copy for one module
func (c *Collector) GetModuleStats(moduleID string) *ModuleStats {
	c.moduleStatsMu.RLock()
	defer c.moduleStatsMu.RUnlock()
	s, ok := c.moduleStats[moduleID]
	if !ok {
		return nil
	}
	cp := *s
	return &cp
}

// Refreshes the set of server container IDs
func (c *Collector) refreshServerContainers(ctx context.Context) {
	servers, err := c.store.ListServers(ctx)
	if err != nil {
		return
	}
	c.setServerContainers(servers)
}

func (c *Collector) setServerContainers(servers []*v1.Server) {
	ids := make(map[string]bool, len(servers))
	for _, server := range servers {
		if server.ContainerId != "" {
			ids[server.ContainerId] = true
		}
	}
	c.serverContainersMu.Lock()
	c.serverContainers = ids
	c.serverContainersMu.Unlock()
}

func (c *Collector) isServerContainer(containerID string) bool {
	c.serverContainersMu.Lock()
	defer c.serverContainersMu.Unlock()
	return c.serverContainers[containerID]
}

// Collects CPU and memory stats from Docker
func (c *Collector) collectDockerStats() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	servers, err := c.store.ListServers(ctx)
	if err != nil {
		c.log.Debug("Metrics collector: failed to list servers: %v", err)
		return
	}
	c.setServerContainers(servers)

	var traffic map[string]*v1.ProxyRoute
	if c.proxyTraffic != nil {
		traffic = c.proxyTraffic()
	}

	for _, server := range servers {
		if server.ContainerId == "" {
			continue
		}

		// Keep last sample on transient Docker errors
		status, err := c.docker.GetContainerStatus(ctx, server.ContainerId)
		if err != nil {
			continue
		}
		// Zero out live stats for stopped containers
		if status != v1.ServerStatus_SERVER_STATUS_RUNNING && status != v1.ServerStatus_SERVER_STATUS_UNHEALTHY && status != v1.ServerStatus_SERVER_STATUS_STARTING {
			c.updateMetrics(server.Id, func(m *ServerMetrics) {
				m.CpuPercent = 0
				m.MemoryUsage = 0
				m.Tps = 0
				m.Mspt = 0
				m.MsptMax = 0
				m.HeapUsedMb = 0
				m.HeapMaxMb = 0
				m.PlayersOnline = 0
				m.PlayerSample = nil
			})
			continue
		}

		// Skip Docker stats when agent metrics are fresh
		if m := c.GetMetrics(server.Id); m != nil && time.Since(m.AgentProcUpdated) <= agentProcFreshFor {
			c.updateMetrics(server.Id, func(m *ServerMetrics) {
				m.ProxyActiveConns = traffic[server.Id].GetActiveConnections()
				m.LastUpdated = time.Now()
			})
			continue
		}

		stats, err := c.docker.GetContainerStats(ctx, server.ContainerId)
		if err != nil {
			c.log.Debug("Metrics collector: failed to get stats for %s: %v", server.Id, err)
			continue
		}

		c.updateMetrics(server.Id, func(m *ServerMetrics) {
			// Recheck under lock in case agent metrics arrived
			if time.Since(m.AgentProcUpdated) > agentProcFreshFor {
				m.CpuPercent = stats.CpuPercent
				m.MemoryUsage = stats.MemoryUsage
			}
			m.CpuCount = stats.CpuCount
			m.ProxyActiveConns = traffic[server.Id].GetActiveConnections()
			m.LastUpdated = time.Now()
		})
	}

	c.collectModuleStats(ctx)
}

// Samples module container usage in parallel
func (c *Collector) collectModuleStats(ctx context.Context) {
	modules, err := c.store.ListModules(ctx)
	if err != nil {
		c.log.Debug("Metrics collector: failed to list modules: %v", err)
		return
	}

	fresh := make(map[string]*ModuleStats, len(modules))
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, mod := range modules {
		if mod.ContainerId == "" {
			continue
		}
		wg.Add(1)
		go func(moduleID, containerID string) {
			defer wg.Done()
			status, err := c.docker.GetContainerStatus(ctx, containerID)
			if err != nil || status != v1.ServerStatus_SERVER_STATUS_RUNNING {
				return
			}
			stats, err := c.docker.GetContainerStats(ctx, containerID)
			if err != nil {
				return
			}
			mu.Lock()
			fresh[moduleID] = &ModuleStats{
				CpuPercent:  stats.CpuPercent,
				MemoryUsage: stats.MemoryUsage,
				LastUpdated: time.Now(),
			}
			mu.Unlock()
		}(mod.Id, mod.ContainerId)
	}
	wg.Wait()

	c.moduleStatsMu.Lock()
	c.moduleStats = fresh
	c.moduleStatsMu.Unlock()
}

// Collects disk usage for server worlds
func (c *Collector) collectDiskUsage() {
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	servers, err := c.store.ListServers(ctx)
	if err != nil {
		c.log.Debug("Metrics collector: failed to list servers: %v", err)
		return
	}

	for _, server := range servers {
		if c.dataPathMissing(server.Id) {
			continue
		}
		c.sampleDiskUsage(server.Id, server.DataPath)
	}
}

func (c *Collector) dataPathMissing(serverID string) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	m := c.metrics[serverID]
	return m != nil && m.DataPathMissing
}

// Calculates disk and world size for one server
func (c *Collector) sampleDiskUsage(serverID, dataPath string) {
	if dataPath == "" {
		return
	}

	diskTotal, diskUsed, err := files.GetDiskSpace(dataPath)
	if errors.Is(err, fs.ErrNotExist) {
		c.log.Warn("Metrics collector: server %s data path %s is missing, disk sampling paused until next start", serverID, dataPath)
		c.updateMetrics(serverID, func(m *ServerMetrics) {
			m.DataPathMissing = true
		})
		return
	}
	if err != nil {
		c.log.Debug("Metrics collector: failed to get disk space: %v", err)
		diskTotal, diskUsed = 0, 0
	}

	totalSize, err := files.CalculateDirSize(dataPath)
	if err != nil {
		return
	}

	// Treat missing world directory as zero world size
	var totalWorldSize int64
	if worldPaths, err := files.FindWorldDirs(dataPath); err == nil {
		for _, worldPath := range worldPaths {
			size, err := files.CalculateDirSize(worldPath)
			if err != nil {
				continue
			}
			totalWorldSize += size
		}
	}

	c.updateMetrics(serverID, func(m *ServerMetrics) {
		m.DiskUsage = totalSize
		m.DiskTotal = diskTotal
		m.DiskUsed = diskUsed
		m.WorldSize = totalWorldSize
		m.DataPathMissing = false
		m.LastUpdated = time.Now()
	})
}

// Refreshes disk usage promptly after provisioning and world saves
func (c *Collector) onLifecycleEvent(ctx context.Context, e events.Event) {
	switch e.Type {
	case v1.TriggeredEventType_TRIGGERED_EVENT_TYPE_SERVER_START,
		v1.TriggeredEventType_TRIGGERED_EVENT_TYPE_SERVER_STOP,
		v1.TriggeredEventType_TRIGGERED_EVENT_TYPE_SERVER_RESTART:
	default:
		return
	}
	go func() {
		lookupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		server, err := c.store.GetServer(lookupCtx, e.ServerId)
		if err != nil {
			return
		}
		c.sampleDiskUsage(server.Id, server.DataPath)
		// Recheck modpack version after server start
		if e.Type == v1.TriggeredEventType_TRIGGERED_EVENT_TYPE_SERVER_START {
			c.checkModpackVersion(lookupCtx, server, nil)
		}
	}()
}

// Updates metrics for a server
func (c *Collector) updateMetrics(serverID string, update func(*ServerMetrics)) {
	c.mu.Lock()
	defer c.mu.Unlock()

	metrics, exists := c.metrics[serverID]
	if !exists {
		metrics = &ServerMetrics{ServerID: serverID}
		c.metrics[serverID] = metrics
	}
	update(metrics)
}

// Removes metrics for a server on delete
func (c *Collector) RemoveMetrics(serverID string) {
	c.mu.Lock()
	delete(c.metrics, serverID)
	c.mu.Unlock()
	c.clearLifecycle(serverID)
}

// Updates container health state from one SLP check
func (c *Collector) recordHealth(containerID string, startedAt time.Time, ok bool) {
	c.healthMu.Lock()
	defer c.healthMu.Unlock()

	h := c.health[containerID]
	// Reset health history when container start time changes
	if h == nil || !h.startedAt.Equal(startedAt) {
		h = &containerHealth{startedAt: startedAt}
		c.health[containerID] = h
	}
	if !ok {
		h.consecutiveFails++
		return
	}
	h.everHealthy = true
	h.consecutiveFails = 0
}

func (c *Collector) clearHealth(containerID string) {
	c.healthMu.Lock()
	delete(c.health, containerID)
	c.healthMu.Unlock()
}

// Implements docker.HealthChecker using the SLP ping record
func (c *Collector) ContainerHealth(containerID string, startedAt time.Time) v1.ServerStatus {
	// Skip SLP health checks for module containers
	if !c.isServerContainer(containerID) {
		return v1.ServerStatus_SERVER_STATUS_UNSPECIFIED
	}
	c.healthMu.Lock()
	h := c.health[containerID]
	var record containerHealth
	if h != nil {
		record = *h
	}
	c.healthMu.Unlock()

	grace := c.collectorConfig.HealthStartupGrace
	threshold := c.collectorConfig.HealthFailThreshold

	// No ping recorded yet for this container run
	if h == nil || !record.startedAt.Equal(startedAt) {
		if time.Since(startedAt) < grace {
			return v1.ServerStatus_SERVER_STATUS_STARTING
		}
		// Assume long-running container without data is healthy
		return v1.ServerStatus_SERVER_STATUS_UNSPECIFIED
	}

	if record.everHealthy {
		if record.consecutiveFails >= threshold {
			return v1.ServerStatus_SERVER_STATUS_UNHEALTHY
		}
		return v1.ServerStatus_SERVER_STATUS_RUNNING
	}

	// Never answered a ping this run
	if time.Since(startedAt) >= grace {
		return v1.ServerStatus_SERVER_STATUS_UNHEALTHY
	}
	return v1.ServerStatus_SERVER_STATUS_STARTING
}

// Implements lifecycle.PlayerCounter from agent roster or fresh SLP
func (c *Collector) PlayersOnline(serverID string) (int, bool) {
	m := c.GetMetrics(serverID)
	if m == nil {
		return 0, false
	}
	if m.agentRosterFresh() {
		return m.PlayersOnline, true
	}
	if m.SlpAvailable && time.Since(m.SLPLastUpdated) < 2*c.collectorConfig.SLPInterval {
		return m.PlayersOnline, true
	}
	return 0, false
}

func (c *Collector) collectSLPData() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	servers, err := c.store.ListServers(ctx)
	if err != nil {
		c.log.Debug("Metrics collector SLP: failed to list servers: %v", err)
		return
	}

	slpClient := minecraft.NewSLPClient(c.collectorConfig.SLPTimeout)

	// Drop health records for removed containers
	live := make(map[string]bool, len(servers))
	for _, server := range servers {
		if server.ContainerId != "" {
			live[server.ContainerId] = true
		}
	}
	c.healthMu.Lock()
	for id := range c.health {
		if !live[id] {
			delete(c.health, id)
		}
	}
	c.healthMu.Unlock()

	for _, server := range servers {
		if server.ContainerId == "" {
			continue
		}

		// Throttle SLP pings when agent reports health and roster
		if m := c.GetMetrics(server.Id); m.agentHealthProof() && m.agentRosterFresh() &&
			time.Since(m.SLPLastUpdated) < 4*c.collectorConfig.SLPInterval {
			continue
		}

		// Read raw Docker state to avoid circular health lookup
		info, err := c.docker.GetContainerRunInfo(ctx, server.ContainerId)
		if err != nil || !info.Running || info.Paused {
			c.clearHealth(server.ContainerId)
			c.updateMetrics(server.Id, func(m *ServerMetrics) {
				m.SlpAvailable = false
			})
			continue
		}

		containerIP, err := c.docker.ContainerIP(ctx, server.ContainerId)
		if err != nil {
			c.log.Debug("Metrics collector SLP: failed to get container IP for %s: %v", server.Id, err)
			// Fall back to agent readiness when container IP fails
			c.recordHealth(server.ContainerId, info.StartedAt, c.GetMetrics(server.Id).agentHealthProof())
			c.updateMetrics(server.Id, func(m *ServerMetrics) {
				m.SlpAvailable = false
			})
			continue
		}

		slpCtx, slpCancel := context.WithTimeout(ctx, c.collectorConfig.SLPTimeout)
		port := int(server.Port)
		if len(server.ProxyHostnames) > 0 || port == 0 {
			port = docker.DefaultMinecraftPort // Proxied servers listen on default Minecraft port
		}
		result, err := slpClient.Ping(slpCtx, containerIP, port)
		slpCancel()

		if err != nil {
			c.log.Debug("Metrics collector SLP: failed to ping %s (%s:%d): %v", server.Id, containerIP, port, err)
			// Keep healthy if agent is ready despite failed SLP
			c.recordHealth(server.ContainerId, info.StartedAt, c.GetMetrics(server.Id).agentHealthProof())
			c.updateMetrics(server.Id, func(m *ServerMetrics) {
				m.SlpAvailable = false
			})
			continue
		}

		c.recordHealth(server.ContainerId, info.StartedAt, true)

		// Do not overwrite fresh agent player counts with SLP
		c.updateMetrics(server.Id, func(m *ServerMetrics) {
			m.SlpAvailable = true
			m.SlpLatencyMs = result.LatencyMs
			m.Motd = result.Motd
			m.ServerVersion = result.Version.Name
			m.ProtocolVersion = result.Version.Protocol
			if !m.agentRosterFresh() {
				m.PlayerSample = result.PlayerNames
				m.PlayersOnline = result.Players.Online
			}
			m.MaxPlayers = result.Players.Max
			m.SLPLastUpdated = time.Now()
			m.LastUpdated = time.Now()
		})
	}
}

// Emits health events when container status transitions
func (c *Collector) detectLifecycleEvents() {
	if c.bus == nil {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	servers, err := c.store.ListServers(ctx)
	if err != nil {
		c.log.Debug("Metrics collector lifecycle: failed to list servers: %v", err)
		return
	}

	for _, server := range servers {
		if server.ContainerId == "" {
			c.clearLifecycle(server.Id)
			continue
		}

		status, err := c.docker.GetContainerStatus(ctx, server.ContainerId)
		if err != nil {
			c.clearLifecycle(server.Id)
			continue
		}

		// Clear baseline for stopped containers so restarts reseed
		alive := status == v1.ServerStatus_SERVER_STATUS_RUNNING || status == v1.ServerStatus_SERVER_STATUS_UNHEALTHY || status == v1.ServerStatus_SERVER_STATUS_STARTING
		if !alive {
			c.clearLifecycle(server.Id)
			continue
		}

		healthy := status == v1.ServerStatus_SERVER_STATUS_RUNNING

		prev, seen := c.getLifecycle(server.Id)
		if seen && healthy && !prev.healthy {
			c.emit(ctx, v1.TriggeredEventType_TRIGGERED_EVENT_TYPE_SERVER_HEALTHY, server.Id, nil)
		}
		c.setLifecycle(server.Id, lifecycleState{healthy: healthy})
	}
}

// Emits a derived lifecycle event with optional data
func (c *Collector) emit(ctx context.Context, t v1.TriggeredEventType, serverID string, data map[string]string) {
	if c.bus == nil {
		return
	}
	c.bus.Emit(ctx, events.Event{Type: t, ServerId: serverID, Data: data})
}

func (c *Collector) getLifecycle(serverID string) (lifecycleState, bool) {
	c.lifecycleMu.Lock()
	defer c.lifecycleMu.Unlock()
	st, ok := c.lifecycle[serverID]
	return st, ok
}

func (c *Collector) setLifecycle(serverID string, st lifecycleState) {
	c.lifecycleMu.Lock()
	defer c.lifecycleMu.Unlock()
	c.lifecycle[serverID] = st
}

func (c *Collector) clearLifecycle(serverID string) {
	c.lifecycleMu.Lock()
	defer c.lifecycleMu.Unlock()
	delete(c.lifecycle, serverID)
}
