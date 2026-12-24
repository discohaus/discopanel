// Blocks SSRF dials to internal, link-local, and metadata addresses
package netguard

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"syscall"
	"time"
)

// Context key permitting requests to loopback addresses
type loopbackKey struct{}

// Context key permitting requests to private network addresses
type privateKey struct{}

// Returned when dialing a blocked address
var ErrBlockedAddress = errors.New("target address is blocked (loopback, private, link-local or metadata)")

// Cloud metadata IPs outside standard link-local ranges
var metadataAddrs = []netip.Addr{
	netip.MustParseAddr("fd00:ec2::254"),
	netip.MustParseAddr("100.100.100.200"),
}

// Hostname suffixes reserved for local or internal networks
var privateHostSuffixes = []string{
	".local",
	".internal",
	".lan",
	".home.arpa",
	".localdomain",
	".home",
	".intranet",
	".corp",
	".private",
}

// Sets whether the request context may dial loopback
func WithLoopback(ctx context.Context, allow bool) context.Context {
	return context.WithValue(ctx, loopbackKey{}, allow)
}

// Sets whether the request context may dial private addresses
func WithPrivate(ctx context.Context, allow bool) context.Context {
	return context.WithValue(ctx, privateKey{}, allow)
}

// Permits dialing private network addresses for this context
func WithAllowPrivate(ctx context.Context) context.Context {
	return WithPrivate(ctx, true)
}

// Checks resolved IP addresses before opening outgoing sockets
func DialControl(ctx context.Context, _, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return fmt.Errorf("guarded dial: %w", err)
	}
	allowLoopback, _ := ctx.Value(loopbackKey{}).(bool)
	allowPrivate, _ := ctx.Value(privateKey{}).(bool)
	if BlockedWith(addr, allowLoopback, allowPrivate) {
		return ErrBlockedAddress
	}
	return nil
}

// Reports whether an IP address is blocked for SSRF
func Blocked(a netip.Addr, allowLoopback bool) bool {
	return BlockedWith(a, allowLoopback, false)
}

// Reports whether an IP is blocked given dial permissions
func BlockedWith(a netip.Addr, allowLoopback, allowPrivate bool) bool {
	a = a.Unmap().WithZone("")
	if !a.IsValid() {
		return true
	}
	if a.IsLinkLocalUnicast() || a.IsLinkLocalMulticast() || a.IsMulticast() || a.IsUnspecified() {
		return true
	}
	// Check metadata IPs before private ranges like ULA
	for _, m := range metadataAddrs {
		if a == m {
			return true
		}
	}
	if a.IsLoopback() {
		return !allowLoopback
	}
	if a.IsPrivate() {
		return !allowPrivate
	}
	return false
}

// Reports whether a URL explicitly targets localhost or loopback
func TargetsLoopback(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return false
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if host == "" {
		return false
	}
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	// Hostname often resolves to a loopback address
	if own, err := os.Hostname(); err == nil && strings.EqualFold(host, own) {
		return true
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	return addr.Unmap().IsLoopback()
}

// Reports whether a URL targets a private network host
func TargetsPrivate(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return false
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if host == "" {
		return false
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		addr = addr.Unmap().WithZone("")
		for _, m := range metadataAddrs {
			if addr == m {
				return false
			}
		}
		return addr.IsPrivate()
	}
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return false
	}
	// Single-label hosts resolve only through local DNS
	if !strings.Contains(host, ".") {
		return true
	}
	for _, suffix := range privateHostSuffixes {
		if strings.HasSuffix(host, suffix) {
			return true
		}
	}
	return false
}

// Reports whether a URL targets a private or loopback host
func TargetsPrivateOrLoopback(raw string) bool {
	return TargetsLoopback(raw) || TargetsPrivate(raw)
}

// Uses default transport when an HTTP proxy is configured
type transport struct {
	guarded http.RoundTripper
}

func (t *transport) RoundTrip(req *http.Request) (*http.Response, error) {
	if proxy, err := http.ProxyFromEnvironment(req); err == nil && proxy != nil {
		return http.DefaultTransport.RoundTrip(req)
	}
	return t.guarded.RoundTrip(req)
}

// Returns an HTTP transport that validates dialed IP addresses
func NewTransport(keepAlives bool) http.RoundTripper {
	guarded := &http.Transport{
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: time.Second,
	}
	if base, ok := http.DefaultTransport.(*http.Transport); ok {
		guarded = base.Clone()
	}
	guarded.Proxy = nil
	guarded.DialContext = (&net.Dialer{
		Timeout:        30 * time.Second,
		KeepAlive:      30 * time.Second,
		ControlContext: DialControl,
	}).DialContext
	guarded.DisableKeepAlives = !keepAlives
	return &transport{guarded: guarded}
}
