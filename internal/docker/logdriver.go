package docker

import (
	"context"
	"strings"
	"time"

	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/container"
)

// Default log driver for Docker
const defaultLogDriver = "local"

// Default log driver for Podman
const podmanLogDriver = "json-file"

// Cooldown between failed engine detection probes
const logDriverRetry = 30 * time.Second

// Safe Docker and Podman container log drivers
var allowedLogDrivers = map[string]bool{
	"local":     true,
	"json-file": true,
	"journald":  true,
	"syslog":    true,
	"none":      true,
	"gelf":      true,
	"fluentd":   true,
	"awslogs":   true,
	"splunk":    true,
	"gcplogs":   true,
	"etwlogs":   true,
	"loki":      true,
}

// Reports whether driver is a known safe log driver
func IsValidLogDriver(driver string) bool {
	return allowedLogDrivers[driver]
}

// Builds container log config with rotation options when supported
func buildLogConfig(driver string) container.LogConfig {
	cfg := container.LogConfig{Type: driver}
	if driver == "local" || driver == "json-file" {
		cfg.Config = map[string]string{"max-size": "10m", "max-file": "3"}
	}
	return cfg
}

// Returns default log driver for containers
func (c *Client) DefaultLogDriver() string {
	if c.config.LogDriver != "" {
		return c.config.LogDriver
	}
	c.logDriverMu.Lock()
	defer c.logDriverMu.Unlock()
	if c.autoLogDriver != "" {
		return c.autoLogDriver
	}
	// Back off probing when the daemon is unreachable
	if c.docker == nil || time.Now().Before(c.logDriverRetryAt) {
		return defaultLogDriver
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	v, err := c.docker.ServerVersion(ctx)
	if err != nil {
		c.logDriverRetryAt = time.Now().Add(logDriverRetry)
		return defaultLogDriver
	}
	c.autoLogDriver = logDriverFor(v)
	return c.autoLogDriver
}

// Picks default log driver from daemon version info
func logDriverFor(v types.Version) string {
	if isPodman(v) {
		return podmanLogDriver
	}
	return defaultLogDriver
}

// Reports whether the engine identifies itself as Podman
func isPodman(v types.Version) bool {
	if strings.Contains(strings.ToLower(v.Platform.Name), "podman") {
		return true
	}
	for _, comp := range v.Components {
		if strings.Contains(strings.ToLower(comp.Name), "podman") {
			return true
		}
	}
	return false
}
