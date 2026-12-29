package netguard

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"sync/atomic"
	"testing"
)

func TestBlocked(t *testing.T) {
	always := []string{"169.254.169.254", "fe80::1", "0.0.0.0", "::", "224.0.0.1", "ff02::1", "fd00:ec2::254", "100.100.100.200", "::ffff:169.254.169.254"}
	loopback := []string{"127.0.0.1", "127.8.9.1", "::1", "::ffff:127.0.0.1"}
	private := []string{"192.168.1.1", "10.0.0.1", "172.17.0.1", "fc00::1", "fd12:3456::1", "::ffff:172.17.0.1"}
	allowed := []string{"8.8.8.8", "2606:4700::1111"}
	for _, s := range always {
		addr := netip.MustParseAddr(s)
		if !BlockedWith(addr, false, false) || !BlockedWith(addr, true, true) {
			t.Errorf("%s should always be blocked", s)
		}
	}
	for _, s := range loopback {
		addr := netip.MustParseAddr(s)
		if !BlockedWith(addr, false, false) || !BlockedWith(addr, false, true) {
			t.Errorf("%s should be blocked without the loopback permission", s)
		}
		if BlockedWith(addr, true, false) {
			t.Errorf("%s should be allowed with the loopback permission", s)
		}
	}
	for _, s := range private {
		addr := netip.MustParseAddr(s)
		if !Blocked(addr, false) || !Blocked(addr, true) {
			t.Errorf("%s should be blocked without private permission", s)
		}
		if BlockedWith(addr, false, true) {
			t.Errorf("%s should be allowed with private permission", s)
		}
	}
	for _, s := range allowed {
		if Blocked(netip.MustParseAddr(s), false) {
			t.Errorf("%s should be allowed", s)
		}
	}
}

func TestSpecialUseAddresses(t *testing.T) {
	for _, tc := range []struct {
		addresses                   []string
		blocked, blockedWithPrivate bool
	}{
		{[]string{"100.64.0.0", "100.64.0.1", "100.127.255.255"}, true, false},
		{[]string{"100.100.100.200", "0.1.2.3", "192.0.0.0", "192.0.0.255"}, true, true},
		{[]string{"198.18.0.0", "198.19.255.255", "240.0.0.0", "255.255.255.255"}, true, true},
		{[]string{"64:ff9b::127.0.0.1", "64:ff9b::ffff:ffff", "64:ff9b:1::1", "64:ff9b:1:ffff::1"}, true, true},
		{[]string{"100::", "100::ffff:ffff:ffff:ffff", "100::1%eth0"}, true, true},
		{[]string{"100.63.255.255", "100.128.0.0", "192.0.1.0", "198.17.255.255", "198.20.0.0", "64:ff9b:2::1"}, false, false},
	} {
		for _, raw := range tc.addresses {
			addr := netip.MustParseAddr(raw)
			addrs := []netip.Addr{addr}
			if addr.Is4() {
				addrs = append(addrs, netip.AddrFrom16(addr.As16()))
			}
			for _, a := range addrs {
				for _, loopback := range []bool{false, true} {
					for private, want := range map[bool]bool{false: tc.blocked, true: tc.blockedWithPrivate} {
						if got := BlockedWith(a, loopback, private); got != want {
							t.Errorf("BlockedWith(%s, %t, %t) = %t, want %t", a, loopback, private, got, want)
						}
					}
				}
			}
		}
	}
}

func TestTargetsLoopback(t *testing.T) {
	yes := []string{"http://localhost/x", "http://LOCALHOST:8080", "http://app.localhost/", "http://127.0.0.1:2375/", "http://[::1]:80/", "http://127.1.2.3"}
	no := []string{"https://discord.com/x", "http://192.168.1.4/", "http://localhost.example.com/", "http://0.0.0.0/", "not a url", ""}
	if own, err := os.Hostname(); err == nil && own != "" {
		yes = append(yes, "http://"+own+":8123/api/webhook")
	}
	for _, u := range yes {
		if !TargetsLoopback(u) {
			t.Errorf("%q should count as loopback", u)
		}
	}
	for _, u := range no {
		if TargetsLoopback(u) {
			t.Errorf("%q should not count as loopback", u)
		}
	}
}

func TestTargetsPrivate(t *testing.T) {
	yes := []string{
		"http://100.64.0.1/hook",
		"http://[::ffff:100.64.0.1]/hook",
		"http://172.17.0.1:8080/hook",
		"http://10.0.0.1/hook",
		"http://192.168.1.1:8123/api/webhook",
		"http://[fd12:3456::1]:8080/hook",
		"http://ntfy/topic",
		"http://homeassistant.local:8123/hook",
		"http://host.docker.internal:8080/hook",
	}
	no := []string{
		"https://discord.com/api/webhooks/1/abc",
		"http://172.17.0.1.nip.io/hook",
		"http://8.8.8.8/hook",
		"http://localhost:8080/hook",
		"http://127.0.0.1:8080/hook",
		"http://100.100.100.200/latest",
		"http://[::ffff:100.100.100.200]/latest",
		"http://[64:ff9b::10.0.0.1]/hook",
		"http://169.254.169.254/latest",
		"http://[fd00:ec2::254]/latest",
		"not a url",
		"",
	}
	for _, u := range yes {
		if !TargetsPrivate(u) || !TargetsPrivateOrLoopback(u) {
			t.Errorf("%q should count as private", u)
		}
	}
	for _, u := range no {
		if TargetsPrivate(u) {
			t.Errorf("%q should not count as private", u)
		}
	}
}

func TestDialControlHonoursContext(t *testing.T) {
	if err := DialControl(context.Background(), "tcp", "127.0.0.1:2375", nil); err == nil {
		t.Error("loopback dial without permission must fail")
	}
	if err := DialControl(WithLoopback(context.Background(), true), "tcp", "127.0.0.1:2375", nil); err != nil {
		t.Errorf("loopback dial with permission failed: %v", err)
	}
	for _, addr := range []string{"172.17.0.1:80", "10.0.0.1:80", "192.168.1.1:80", "[fd12:3456::1]:80"} {
		if err := DialControl(context.Background(), "tcp", addr, nil); err == nil {
			t.Errorf("private dial %s without permission must fail", addr)
		}
		if err := DialControl(WithLoopback(context.Background(), true), "tcp", addr, nil); err == nil {
			t.Errorf("private dial %s with only loopback permission must fail", addr)
		}
		if err := DialControl(WithAllowPrivate(context.Background()), "tcp", addr, nil); err != nil {
			t.Errorf("private dial %s with permission failed: %v", addr, err)
		}
	}
	both := WithAllowPrivate(WithLoopback(context.Background(), true))
	if err := DialControl(both, "tcp", "169.254.169.254:80", nil); err == nil {
		t.Error("metadata dial must fail even with all permissions")
	}
	if err := DialControl(both, "tcp", "[fd00:ec2::254]:80", nil); err == nil {
		t.Error("ipv6 metadata dial must fail even with private permission")
	}
	if err := DialControl(context.Background(), "tcp", "[2606:4700::1111]:443", nil); err != nil {
		t.Errorf("public dial failed: %v", err)
	}
}

func TestSharedSpacePolicy(t *testing.T) {
	ctxForURL := func(raw string) context.Context {
		ctx := WithLoopback(context.Background(), TargetsLoopback(raw))
		return WithPrivate(ctx, TargetsPrivate(raw))
	}

	// Public hostnames (including Tailscale MagicDNS) never receive private permission.
	for _, raw := range []string{"https://box.tailnet.ts.net/hook", "https://box.tailnet.ts.net./hook"} {
		if TargetsPrivate(raw) || TargetsPrivateOrLoopback(raw) {
			t.Errorf("%q must not gain private or loopback permission", raw)
		}
		ctx := ctxForURL(raw)
		for _, dialAddr := range []string{"100.64.0.1:443", "[::ffff:100.64.0.1]:443", "100.100.100.200:80"} {
			if err := DialControl(ctx, "tcp", dialAddr, nil); !errors.Is(err, ErrBlockedAddress) {
				t.Errorf("%q dialing %s: got %v, want ErrBlockedAddress", raw, dialAddr, err)
			}
		}
	}
	if err := DialControl(WithLoopback(context.Background(), true), "tcp", "100.64.0.1:80", nil); !errors.Is(err, ErrBlockedAddress) {
		t.Errorf("loopback-only context dialing 100.64.0.1:80: got %v, want ErrBlockedAddress", err)
	}

	// Explicit shared-space IP literals and reserved local hostnames require admin
	// gating (TargetsPrivateOrLoopback) and receive private dial permission,
	// while still refusing the cloud metadata IP inside 100.64.0.0/10.
	for _, raw := range []string{
		"http://100.64.0.1/hook",
		"http://[::ffff:100.64.0.1]/hook",
		"http://service.internal/hook",
		"http://ntfy/hook",
	} {
		if !TargetsPrivate(raw) || !TargetsPrivateOrLoopback(raw) {
			t.Errorf("%q should require private permission", raw)
		}
		ctx := ctxForURL(raw)
		for _, dialAddr := range []string{"100.64.0.1:80", "[::ffff:100.64.0.1]:80"} {
			if err := DialControl(ctx, "tcp", dialAddr, nil); err != nil {
				t.Errorf("%q dialing %s failed: %v", raw, dialAddr, err)
			}
		}
		for _, metaAddr := range []string{"100.100.100.200:80", "[::ffff:100.100.100.200]:80"} {
			if err := DialControl(ctx, "tcp", metaAddr, nil); !errors.Is(err, ErrBlockedAddress) {
				t.Errorf("%q dialing metadata %s: got %v, want ErrBlockedAddress", raw, metaAddr, err)
			}
		}
	}

	// The Alibaba Cloud metadata address inside 100.64.0.0/10 never qualifies as
	// private and stays blocked even when both permissions are set.
	allPerms := WithAllowPrivate(WithLoopback(context.Background(), true))
	for _, raw := range []string{"http://100.100.100.200/latest", "http://[::ffff:100.100.100.200]/latest"} {
		if TargetsPrivate(raw) || TargetsPrivateOrLoopback(raw) {
			t.Errorf("metadata URL %q must not qualify as private or loopback", raw)
		}
		for _, metaAddr := range []string{"100.100.100.200:80", "[::ffff:100.100.100.200]:80"} {
			if err := DialControl(ctxForURL(raw), "tcp", metaAddr, nil); !errors.Is(err, ErrBlockedAddress) {
				t.Errorf("metadata URL %q dialing %s: got %v, want ErrBlockedAddress", raw, metaAddr, err)
			}
			if err := DialControl(allPerms, "tcp", metaAddr, nil); !errors.Is(err, ErrBlockedAddress) {
				t.Errorf("all-perms dialing metadata %s: got %v, want ErrBlockedAddress", metaAddr, err)
			}
		}
	}
}

func TestKeepAliveCannotReuseLoopbackPermission(t *testing.T) {
	var hits atomic.Int32
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer local.Close()
	client := &http.Client{Transport: NewTransport(true)}
	req, err := http.NewRequestWithContext(WithLoopback(t.Context(), true), http.MethodGet, local.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp, err = client.Get(local.URL); err == nil {
		resp.Body.Close()
		t.Fatal("unprivileged request reused a privileged connection")
	} else if !errors.Is(err, ErrBlockedAddress) || hits.Load() != 1 {
		t.Fatalf("second request: err=%v hits=%d", err, hits.Load())
	}
}

func TestProxyChecksRedirectDestinations(t *testing.T) {
	var hits atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if !r.Close {
			t.Error("proxy received a keep-alive request")
		}
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "http://[::ffff:100.64.0.1]/private", http.StatusFound)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer proxy.Close()

	tr := NewTransport(false).(*transport)
	proxyURL, err := url.Parse(proxy.URL)
	if err != nil {
		t.Fatal(err)
	}
	tr.proxied.Proxy = http.ProxyURL(proxyURL)
	client := &http.Client{Transport: tr}
	for _, target := range []string{"http://public.example/redirect", "http://169.254.169.254/", "http://[64:ff9b::1]/"} {
		resp, err := client.Get(target)
		if err == nil {
			resp.Body.Close()
		}
		if !errors.Is(err, ErrBlockedAddress) {
			t.Errorf("%s: want blocked, got %v", target, err)
		}
	}
	if hits.Load() != 1 {
		t.Fatalf("only the public redirector should reach the proxy, got %d requests", hits.Load())
	}
	req, err := http.NewRequestWithContext(WithAllowPrivate(t.Context()), http.MethodGet, "http://100.64.0.1/", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if hits.Load() != 2 {
		t.Fatal("private request did not reach the configured proxy")
	}
}
