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
var ErrBlockedAddress = errors.New("target address is blocked (loopback, private, special-use or metadata)")

// Cloud metadata IPs outside standard link-local ranges
var metadataAddrs = []netip.Addr{
	netip.MustParseAddr("fd00:ec2::254"),
	netip.MustParseAddr("100.100.100.200"),
}

// Shared space is also used by private networks such as Tailscale.
var sharedSpace = netip.MustParsePrefix("100.64.0.0/10")

// Never permit translation prefixes that could reach a blocked IPv4 destination.
var blockedPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),      // This network
	netip.MustParsePrefix("192.0.0.0/24"),   // IETF protocol assignments
	netip.MustParsePrefix("198.18.0.0/15"),  // Benchmarking
	netip.MustParsePrefix("240.0.0.0/4"),    // Reserved, including limited broadcast
	netip.MustParsePrefix("64:ff9b::/96"),   // NAT64
	netip.MustParsePrefix("64:ff9b:1::/48"), // Local-use NAT64
	netip.MustParsePrefix("100::/64"),       // Discard-only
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

type permissions struct {
	loopback bool
	private  bool
}

func permissionsFrom(ctx context.Context) permissions {
	loopback, _ := ctx.Value(loopbackKey{}).(bool)
	private, _ := ctx.Value(privateKey{}).(bool)
	return permissions{loopback, private}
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
	p := permissionsFrom(ctx)
	if BlockedWith(addr, p.loopback, p.private) {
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
	for _, prefix := range blockedPrefixes {
		if prefix.Contains(a) {
			return true
		}
	}
	if a.IsLoopback() {
		return !allowLoopback
	}
	if a.IsPrivate() || sharedSpace.Contains(a) {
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
		// Only targets that become reachable with private permission qualify.
		return Blocked(addr, false) && !BlockedWith(addr, false, true)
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

// A reused connection skips DialControl. Keep direct pools separate so a
// request can never borrow a connection opened with broader permissions.
type transport struct {
	direct  map[permissions]*http.Transport
	proxied *http.Transport
}

func (t *transport) RoundTrip(req *http.Request) (*http.Response, error) {
	p := permissionsFrom(req.Context())
	proxy, err := t.proxied.Proxy(req)
	if err == nil && proxy == nil {
		return t.direct[p].RoundTrip(req)
	}
	// The configured proxy resolves hostnames and enforces its own DNS policy.
	// Check literal destinations here, since the socket connects to the proxy.
	if err == nil {
		host := strings.TrimSuffix(req.URL.Hostname(), ".")
		if addr, parseErr := netip.ParseAddr(host); parseErr == nil && BlockedWith(addr, p.loopback, p.private) {
			err = ErrBlockedAddress
		}
	}
	if err != nil {
		if req.Body != nil {
			req.Body.Close()
		}
		return nil, err
	}
	return t.proxied.RoundTrip(req)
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
	guarded.DisableKeepAlives = !keepAlives
	proxied := guarded.Clone()
	proxied.Proxy = http.ProxyFromEnvironment
	guarded.Proxy = nil
	guarded.DialContext = (&net.Dialer{
		Timeout:        30 * time.Second,
		KeepAlive:      30 * time.Second,
		ControlContext: DialControl,
	}).DialContext
	return &transport{
		proxied: proxied,
		direct: map[permissions]*http.Transport{
			{}:                              guarded,
			{loopback: true}:                guarded.Clone(),
			{private: true}:                 guarded.Clone(),
			{loopback: true, private: true}: guarded.Clone(),
		},
	}
}
