package proxy

import (
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

// Cache TTL for detected LAN IP
const ipCacheTTL = 5 * time.Minute

// Cache TTL for detected public IP
const publicIPTTL = 30 * time.Minute

// Cooldown between failed public IP lookups
const publicRetryDelay = time.Minute

// Wildcard DNS domain used for automatic hostnames
const defaultBaseSuffix = "sslip.io"

// External endpoints returning caller public IPv4
var publicIPEndpoints = []string{
	"https://api.ipify.org",
	"https://checkip.amazonaws.com",
	"https://icanhazip.com",
}

// Queries external services for the public IPv4 address
func detectPublicIPv4(ctx context.Context) (string, bool) {
	client := &http.Client{Timeout: 3 * time.Second}
	for _, endpoint := range publicIPEndpoints {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			continue
		}
		resp, err := client.Do(req)
		if err != nil {
			continue
		}
		body, rerr := io.ReadAll(io.LimitReader(resp.Body, 64))
		resp.Body.Close()
		if rerr != nil || resp.StatusCode != http.StatusOK {
			continue
		}
		ip := net.ParseIP(strings.TrimSpace(string(body)))
		if ip == nil || ip.To4() == nil {
			continue
		}
		return ip.To4().String(), true
	}
	return "", false
}

// Formats an IPv4 address as a wildcard DNS domain
func instantBase(suffix, ip string) string {
	if suffix == "" || ip == "" {
		return ""
	}
	return strings.ReplaceAll(ip, ".", "-") + "." + suffix
}

// Reads the default gateway from the kernel route table
func detectGatewayIPv4() (string, bool) {
	data, err := os.ReadFile("/proc/net/route")
	if err != nil {
		return "", false
	}
	lines := strings.Split(string(data), "\n")
	for _, line := range lines[1:] {
		fields := strings.Fields(line)
		if len(fields) < 3 || fields[1] != "00000000" {
			continue
		}
		raw, err := strconv.ParseUint(fields[2], 16, 32)
		if err != nil || raw == 0 {
			continue
		}
		// Kernel route table stores IPv4 addresses little-endian
		ip := net.IPv4(byte(raw), byte(raw>>8), byte(raw>>16), byte(raw>>24))
		return ip.String(), true
	}
	return "", false
}

// Detects the host primary outbound LAN IPv4 address
func detectOutboundIPv4() (string, bool) {
	// UDP dial resolves outbound interface without sending packets
	if conn, err := net.Dial("udp4", "1.1.1.1:53"); err == nil {
		defer conn.Close()
		if addr, ok := conn.LocalAddr().(*net.UDPAddr); ok && addr.IP.To4() != nil {
			return addr.IP.To4().String(), true
		}
	}

	// Fall back to interface scan without default route
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return "", false
	}
	for _, addr := range addrs {
		ipNet, ok := addr.(*net.IPNet)
		if !ok {
			continue
		}
		ip := ipNet.IP.To4()
		if ip == nil || !ip.IsGlobalUnicast() {
			continue
		}
		return ip.String(), true
	}
	return "", false
}

// Returns the configured base domain
func (m *Manager) BaseURL() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.baseURL
}

// Returns configured base domain or live wildcard DNS fallback
func (m *Manager) EffectiveBaseURL() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.baseURL != "" {
		return m.baseURL
	}
	if ip, ok := m.lanIPLocked(); ok {
		return instantBase(defaultBaseSuffix, ip)
	}
	return ""
}

// Returns configured or cached public IPv4 address
func (m *Manager) publicIPLocked() string {
	if m.appCfg != nil {
		if ip := net.ParseIP(m.appCfg.Proxy.PublicIp); ip != nil && ip.To4() != nil {
			return ip.To4().String()
		}
	}
	// Trigger async public IP refresh when cache expires
	if time.Since(m.publicAt) > publicIPTTL && time.Since(m.publicTried) > publicRetryDelay {
		m.publicTried = time.Now()
		go m.refreshPublicIP()
	}
	return m.publicIP
}

// Refreshes cached public IP asynchronously
func (m *Manager) refreshPublicIP() {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	ip, ok := detectPublicIPv4(ctx)
	if !ok {
		return
	}
	m.mu.Lock()
	m.publicIP = ip
	m.publicAt = time.Now()
	m.mu.Unlock()
}

// Returns cached outbound LAN IPv4 address
func (m *Manager) lanIPLocked() (string, bool) {
	if m.detectedIP == "" || time.Since(m.detectedAt) > ipCacheTTL {
		ip, ok := detectOutboundIPv4()
		if !ok {
			return "", false
		}
		m.detectedIP = ip
		m.detectedAt = time.Now()
	}
	return m.detectedIP, true
}

// Returns detected LAN, public, and gateway IPv4 addresses
func (m *Manager) NetworkAddresses() (string, string, string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	lan, _ := m.lanIPLocked()
	public := m.publicIPLocked()
	if m.gatewayIP == "" || time.Since(m.gatewayAt) > ipCacheTTL {
		if ip, ok := detectGatewayIPv4(); ok {
			m.gatewayIP = ip
			m.gatewayAt = time.Now()
		}
	}
	return lan, public, m.gatewayIP
}

// Returns configured panel hostnames
func (m *Manager) PanelHostnames() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.panelNames...)
}

// Returns the primary configured panel hostname
func (m *Manager) PanelHostname() string {
	m.mu.Lock()
	names := m.panelNames
	m.mu.Unlock()
	if len(names) > 0 {
		return names[0]
	}
	if ip, ok := detectOutboundIPv4(); ok {
		return ip
	}
	if name, err := os.Hostname(); err == nil {
		return name
	}
	return ""
}
