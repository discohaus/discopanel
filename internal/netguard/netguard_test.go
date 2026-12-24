package netguard

import (
	"context"
	"net/netip"
	"os"
	"testing"
)

func TestBlocked(t *testing.T) {
	always := []string{"169.254.169.254", "fe80::1", "0.0.0.0", "::", "224.0.0.1", "ff02::1", "fd00:ec2::254", "100.100.100.200", "::ffff:169.254.169.254"}
	loopback := []string{"127.0.0.1", "127.8.9.1", "::1", "::ffff:127.0.0.1"}
	private := []string{"192.168.1.1", "10.0.0.1", "172.17.0.1", "fc00::1", "fd12:3456::1", "::ffff:172.17.0.1"}
	allowed := []string{"8.8.8.8", "2606:4700::1111", "100.64.0.1"}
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
