package main

import (
	"context"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/discohaus/discopanel/internal/agent"
	"github.com/discohaus/discopanel/internal/alias"
	"github.com/discohaus/discopanel/internal/command"
	storage "github.com/discohaus/discopanel/internal/db"
	"github.com/discohaus/discopanel/internal/docker"
	"github.com/discohaus/discopanel/internal/lifecycle"
	"github.com/discohaus/discopanel/internal/memlimit"
	"github.com/discohaus/discopanel/internal/metrics"
	"github.com/discohaus/discopanel/internal/module"
	"github.com/discohaus/discopanel/internal/provisioner"
	"github.com/discohaus/discopanel/internal/proxy"
	"github.com/discohaus/discopanel/internal/rpc"
	"github.com/discohaus/discopanel/internal/scheduler"
	"github.com/discohaus/discopanel/pkg/config"
	"github.com/discohaus/discopanel/pkg/events"
	"github.com/discohaus/discopanel/pkg/hub"
	"github.com/discohaus/discopanel/pkg/indexers"
	"github.com/discohaus/discopanel/pkg/logger"
	v1 "github.com/discohaus/discopanel/pkg/proto/discopanel/v1"
)

func main() {
	var configPath = flag.String("config", "", "Path to config file, default locations searched when empty")
	flag.Parse()

	cfg, err := config.Load(*configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to load configuration: %v\n", err)
		os.Exit(1)
	}

	log := logger.NewWithConfig(&cfg.Logging)
	defer log.Close()
	indexers.SetLogger(log)

	// Apply Go heap memory limit
	limit, err := memlimit.Resolve(cfg.Server.MemoryLimit, memlimit.DefaultPaths())
	if err != nil {
		log.Fatal("Invalid server.memory_limit: %v", err)
	}
	memlimit.Apply(limit)
	switch {
	case limit.Source == memlimit.SourceNone:
		log.Info("Go memory limit not set, no cgroup memory limit found")
	case limit.Bytes == 0:
		log.Info("Go memory limit disabled by %s", limit.Source)
	default:
		log.Info("Go memory limit %d MiB from %s", limit.Bytes>>20, limit.Source)
	}

	dirs := []string{
		cfg.Storage.DataDir,
		cfg.Storage.BackupDir,
		cfg.Storage.TempDir,
	}
	for _, dir := range dirs {
		if err := os.MkdirAll(dir, 0755); err != nil {
			log.Fatal("Failed to create directory %s: %v", dir, err)
		}
	}

	// Load persistent install ID used for hub requests
	installID, err := hub.LoadInstallID(cfg.Storage.DataDir)
	if err != nil {
		log.Error("Hub features disabled, the install id could not be stored: %v", err)
	}
	if err := hub.Configure(hub.Settings{
		SupportBase:  cfg.Support.BaseURL,
		IndexBase:    cfg.Index.BaseURL,
		IndexEnabled: cfg.Index.Enabled,
		InstallID:    installID,
		TenantToken:  os.Getenv(config.TenantTokenEnv),
	}); err != nil {
		log.Fatal("Failed to configure the hub client: %v", err)
	}
	if !cfg.Index.Enabled {
		log.Info("Install %s, support %s, upstreams contacted directly", installID, hub.SupportBase())
	} else {
		log.Info("Install %s, support %s, upstreams through %s", installID, hub.SupportBase(), hub.IndexBase())
	}

	// Open SQLite store and run migrations
	store, err := storage.NewSQLiteStore(cfg)
	if err != nil {
		log.Fatal("Failed to initialize storage: %v", err)
	}
	defer store.Close()

	ctx := context.Background()

	dockerClient, err := docker.NewClient(cfg.Docker.Host, log, docker.ClientConfig{
		APIVersion:   cfg.Docker.Version,
		NetworkName:  cfg.Docker.NetworkName,
		RuntimeImage: cfg.Docker.RuntimeImage,
		DataDir:      cfg.Storage.DataDir,
		DNS:          cfg.Docker.DNS,
		Labels:       cfg.Docker.Labels,
		LogDriver:    cfg.Docker.LogDriver,
	})
	if err != nil {
		log.Fatal("Failed to initialize Docker client: %v", err)
	}
	defer dockerClient.Close()

	if err := dockerClient.EnsureNetwork(); err != nil {
		log.Error("Failed to ensure Docker network: %v", err)
	}

	// Remove untracked Docker containers on startup
	log.Info("Checking for orphaned containers...")
	servers, err := store.ListServers(ctx)
	if err != nil {
		log.Error("Failed to list servers for cleanup: %v", err)
	}
	modules, err := store.ListModules(ctx)
	if err != nil {
		log.Error("Failed to list modules for cleanup: %v", err)
	}

	trackedIDs := make(map[string]bool)
	for _, server := range servers {
		if server.ContainerId != "" {
			trackedIDs[server.ContainerId] = true
		}
	}
	for _, module := range modules {
		if module.ContainerId != "" {
			trackedIDs[module.ContainerId] = true
		}
	}

	if err := dockerClient.CleanupOrphanedContainers(ctx, trackedIDs, log); err != nil {
		log.Error("Failed to cleanup orphaned containers: %v", err)
	}

	proxyConfig, isNew, err := store.GetProxyConfig(ctx)
	if err != nil {
		log.Warn("Failed to load proxy config from database, using file config: %v", err)
	} else {
		if isNew {
			proxyConfig.Enabled = cfg.Proxy.Enabled
		} else {
			cfg.Proxy.Enabled = proxyConfig.Enabled
		}
		// Seed base domain from config when unset in DB
		seededBase := false
		if base := proxy.NormalizeHostname(cfg.Proxy.BaseURL); base != "" && proxyConfig.BaseUrl == "" {
			if proxy.ValidHostname(base) {
				proxyConfig.BaseUrl = base
				seededBase = true
			} else {
				log.Warn("Ignoring invalid proxy.base_url %q", cfg.Proxy.BaseURL)
			}
		}
		if isNew || seededBase {
			err = store.SaveProxyConfig(ctx, proxyConfig)
			if err != nil {
				log.Error("Failed to set proxy configs from startup configuration values: %v", err)
			}
		}

		log.Info("Loaded proxy configuration from database: enabled=%v, hostnames=%v",
			cfg.Proxy.Enabled, proxyConfig.Hostnames)
	}

	proxyManager, err := proxy.NewManager(store, dockerClient, cfg, log)
	if err != nil {
		log.Fatal("Failed to create proxy manager: %v", err)
	}

	// Resolve host.hostname aliases via proxy manager
	alias.SetHostnameSource(proxyManager.PanelHostname)

	// Serve panel HTTP on loopback behind proxy listener
	panelLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		log.Fatal("Failed to bind the panel backend: %v", err)
	}
	proxyManager.SetPanelBackend(panelLn.Addr().(*net.TCPAddr).Port)

	// Start proxy manager and panel listener
	if err := proxyManager.Start(); err != nil {
		log.Fatal("Failed to start proxy manager: %v", err)
	}
	defer proxyManager.Stop()

	sender := command.NewSender(store, dockerClient, cfg)
	eventBus := events.NewBus(log)

	// Records per-server lifecycle and action history
	rec := metrics.NewRecorder(store, log)

	// Collects panel-side server health metrics
	metricsCollector := metrics.NewCollector(store, dockerClient, cfg, eventBus, log, metrics.DefaultConfig())
	metricsCollector.SetRecorder(rec)
	dockerClient.SetHealthChecker(metricsCollector)
	metricsCollector.SetProxyTrafficSource(proxyManager.GetRouteStats)

	// Receives agent telemetry and sends console commands
	agentHub := agent.NewHub(metricsCollector, eventBus, rec, log)
	sender.SetAgent(agentHub)

	// Manages server start, stop, and pause transitions
	prov := provisioner.New(store, dockerClient, cfg, rec, log)
	lifecycleManager := lifecycle.NewManager(store, dockerClient, prov, sender, proxyManager, eventBus, cfg, rec, log)
	lifecycleManager.SetPlayerCounter(metricsCollector)

	// Let proxy handle paused pings and wake-on-connect
	proxyManager.SetServerGate(lifecycleManager)

	taskScheduler := scheduler.NewScheduler(store, dockerClient, sender, lifecycleManager, cfg, metricsCollector, rec, log, scheduler.Config{
		CheckInterval: time.Duration(cfg.Docker.SyncInterval) * time.Second, // Match container status monitor interval
	})

	if err := taskScheduler.Start(); err != nil {
		log.Error("Failed to start task scheduler: %v", err)
	}
	defer taskScheduler.Stop()

	// Module manager starts after RPC wires token minter
	moduleManager := module.NewManager(store, dockerClient, sender, cfg, proxyManager, log)

	// Subscribe managers to server lifecycle events
	eventBus.Subscribe(moduleManager.HandleServerEvent)
	eventBus.Subscribe(taskScheduler.HandleServerEvent)
	eventBus.Subscribe(lifecycleManager.HandleServerEvent)

	// Start metrics after all event consumers subscribe
	if err := metricsCollector.Start(); err != nil {
		log.Error("Failed to start metrics collector: %v", err)
	}
	defer metricsCollector.Stop()

	// Start autopause and autostop idle watcher
	lifecycleManager.StartIdleWatcher()
	defer lifecycleManager.StopIdleWatcher()

	rpcServer, err := rpc.NewServer(store, dockerClient, sender, cfg, proxyManager, taskScheduler, lifecycleManager, metricsCollector, moduleManager, eventBus, agentHub, prov, rec, log)
	if err != nil {
		log.Fatal("Failed to initialize RPC server: %v", err)
	}

	// Start modules after RPC wires token minter
	if err := moduleManager.Start(); err != nil {
		log.Error("Failed to start module manager: %v", err)
	}
	defer moduleManager.Stop()

	// Forward system and agent messages to server console
	if streamer := rpcServer.LogStreamer(); streamer != nil {
		prov.SetProgressSink(streamer.AddSystemEntry)
		agentHub.SetConsoleSink(streamer.AddSystemEntry)
		rec.SetConsoleSink(streamer.AddSystemEntry)
	}

	if key := rpcServer.RecoveryKey(); key != "" {
		fmt.Fprintf(os.Stderr, "\n=======================================================================\n")
		fmt.Fprintf(os.Stderr, "RECOVERY KEY (use to reset panel access if locked out)\n")
		fmt.Fprintf(os.Stderr, "%s\n", key)
		fmt.Fprintf(os.Stderr, "=======================================================================\n\n")
		keyPath := filepath.Join(cfg.Storage.DataDir, "recovery.key")
		if err := os.WriteFile(keyPath, []byte(key), 0600); err != nil {
			log.Error("Failed to write recovery key file: %v", err)
		}
	}

	// Auto-start enabled non-detached servers
	log.Info("Checking for servers with auto-start enabled...")
	autoStartServers, err := store.ListServers(ctx)
	if err != nil {
		log.Warn("Failed to auto-start server instances due to error: %v\n", err)
	}

	for i := range autoStartServers {
		if autoStartServers[i].AutoStart && !autoStartServers[i].Detached {
			server := autoStartServers[i]
			log.Info("Auto-starting server: %s", server.Name)
			go func() {
				// Wait briefly for startup wiring to finish
				time.Sleep(2 * time.Second)

				// Reattach log stream if container is already running
				if server.ContainerId != "" {
					if status, err := dockerClient.GetContainerStatus(ctx, server.ContainerId); err == nil &&
						(status == v1.ServerStatus_SERVER_STATUS_RUNNING || status == v1.ServerStatus_SERVER_STATUS_STARTING) {
						if err := rpcServer.StartLogStreaming(server.Id, server.ContainerId); err != nil {
							log.Error("Failed to start log streaming for running server %s: %v", server.Name, err)
						}
						if err := proxyManager.SyncServerRoutes(ctx, server); err != nil {
							log.Error("Failed to update proxy routes for %s: %v", server.Name, err)
						}
						return
					}
				}

				startCtx, cancel := context.WithTimeout(context.Background(), 2*time.Hour)
				defer cancel()
				if err := lifecycleManager.Start(metrics.WithTrace(metrics.WithSource(startCtx, "autostart")), server.Id); err != nil {
					log.Error("Failed to auto-start server %s: %v", server.Name, err)
					return
				}
				log.Info("Successfully auto-started server: %s", server.Name)
			}()
		}
	}

	// Clean expired sessions on startup and hourly
	if err := store.CleanExpiredSessions(ctx, time.Now().UTC()); err != nil {
		log.Error("Failed to clean expired sessions on startup: %v", err)
	}
	stopSessionCleanup := make(chan struct{})
	go func() {
		ticker := time.NewTicker(1 * time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				if err := store.CleanExpiredSessions(context.Background(), time.Now().UTC()); err != nil {
					log.Error("Failed to clean expired sessions: %v", err)
				}
			case <-stopSessionCleanup:
				return
			}
		}
	}()

	// Poll container and module status periodically
	stopMonitor := make(chan struct{})
	go func() {
		ticker := time.NewTicker(time.Duration(cfg.Docker.SyncInterval) * time.Second)
		defer ticker.Stop()

		for {
			select {
			case <-ticker.C:
				ctx := context.Background()
				servers, err := store.ListServers(ctx)
				if err != nil {
					continue
				}

				// Batch listener syncs once per tick
				needSync := false
				for _, server := range servers {
					if server.ContainerId == "" {
						continue
					}
					status, err := dockerClient.GetContainerStatus(ctx, server.ContainerId)
					if err != nil || server.Status == status {
						continue
					}
					server.Status = status
					if err := store.UpdateServerFields(ctx, server.Id, map[string]any{"status": status}); err != nil {
						log.Error("Failed to update server status: %v", err)
					}
					// Refresh proxy route when status changes
					if len(server.ProxyHostnames) > 0 {
						if err := proxyManager.UpdateServerRoute(server); err != nil {
							log.Error("Failed to update proxy route for %s: %v", server.Name, err)
						}
					}
					if proxy.HasProxyPorts(server.AdditionalPorts) {
						needSync = true
					}
				}

				// Sync routes if a module changes status
				modules, err := store.ListModules(ctx)
				if err == nil {
					for _, mod := range modules {
						if mod.ContainerId == "" {
							continue
						}
						status, serr := moduleManager.StatusForModule(ctx, mod)
						if serr != nil || mod.Status == status {
							continue
						}
						mod.Status = status
						if err := store.UpdateModule(ctx, mod); err != nil {
							log.Error("Failed to update module status: %v", err)
						}
						if proxy.HasProxyPorts(mod.Ports) {
							needSync = true
						}
					}
				}

				if needSync {
					if err := proxyManager.SyncListeners(ctx); err != nil {
						log.Error("Failed to sync proxy routes: %v", err)
					}
				}
			case <-stopMonitor:
				return
			}
		}
	}()

	// Omit body timeouts for long-lived agent streams
	srv := &http.Server{
		Handler:           rpcServer.Handler(),
		ReadHeaderTimeout: time.Duration(cfg.Server.ReadHeaderTimeout) * time.Second,
		IdleTimeout:       time.Duration(cfg.Server.IdleTimeout) * time.Second,
	}

	// Serve HTTP behind proxy panel listener
	go func() {
		log.Info("Starting DiscoPanel on %s:%s", cfg.Server.Host, cfg.Server.Port)
		if err := srv.Serve(panelLn); err != nil && err != http.ErrServerClosed {
			log.Fatal("Failed to start server: %v", err)
		}
	}()

	// Start diagnostics once HTTP server is listening
	rpcServer.Diagnostics().Start()
	defer rpcServer.Diagnostics().Stop()

	// Stop background OIDC discovery on shutdown
	defer rpcServer.OIDC().Stop()

	// Start telemetry loop with one-minute initial delay
	heartbeat := rpcServer.Telemetry()
	heartbeat.Start()
	switch {
	case heartbeat.ConfigDisabled():
		log.Info("Telemetry disabled by configuration, release checks use GitHub")
	case !heartbeat.Enabled():
		log.Info("Telemetry turned off in settings, release checks use GitHub")
	}

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, os.Interrupt, syscall.SIGTERM)
	<-quit

	log.Info("Shutting down server...")
	close(stopSessionCleanup)
	close(stopMonitor)
	heartbeat.Stop()

	// Shutdown timeout exceeds 60s world save window
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	// Stop managed servers in parallel
	log.Info("Checking for managed containers...")
	managedServers, lsErr := store.ListServers(ctx)
	if lsErr != nil {
		log.Error("Unable to list managed containers prior to shutdown: %v", lsErr)
	}

	var stopWG sync.WaitGroup
	for _, server := range managedServers {
		if server.Detached {
			log.Info("Skipping shutdown of detached server: %s", server.Name)
			continue
		}
		// Stop live containers even if DB status drifted
		if server.ContainerId == "" {
			continue
		}
		switch server.Status {
		case v1.ServerStatus_SERVER_STATUS_STOPPED, v1.ServerStatus_SERVER_STATUS_ERROR:
			continue
		}
		stopWG.Go(func() {
			log.Info("Stopping managed server: %s", server.Name)
			stopCtx, stopCancel := context.WithTimeout(metrics.WithTrace(metrics.WithSource(ctx, "system")), 90*time.Second)
			defer stopCancel()
			if err := lifecycleManager.Stop(stopCtx, server.Id); err != nil {
				log.Error("Failed to stop server %s: %v", server.Name, err)
			}
		})
	}
	stopWG.Wait()

	if err := srv.Shutdown(ctx); err != nil {
		log.Error("Server forced to shutdown: %v", err)
	}

	log.Info("Server stopped\n")
}
