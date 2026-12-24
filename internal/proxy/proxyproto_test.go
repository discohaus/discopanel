package proxy

import (
	"io"
	"net"
	"testing"
	"time"
)

// Verifies bare IPs and CIDRs parse while malformed entries fail
func TestParseTrustedProxies(t *testing.T) {
	got, err := NormalizeTrustedProxies([]string{" 172.19.0.2 ", "::1", "10.0.0.1/8", "fd00::/8", "172.19.0.2/32"})
	if err != nil {
		t.Fatalf("unexpected parse error: %v", err)
	}
	want := []string{"172.19.0.2/32", "::1/128", "10.0.0.0/8", "fd00::/8"}
	if len(got) != len(want) {
		t.Fatalf("normalized len = %d, want %d (%v)", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("entry %d = %q, want %q", i, got[i], want[i])
		}
	}

	for _, bad := range []string{"", "   ", "010.0.0.1", ":::", "10.0.0.0/33", "fd00::/129", "fe80::1%eth0", "not-an-ip"} {
		if _, err := ParseTrustedProxies([]string{bad}); err == nil {
			t.Errorf("expected error for invalid entry %q", bad)
		}
	}
}

// Rejects empty trusted proxy lists to block open IP spoofing
func TestWrapIngressListener_RejectsEmptyTrusted(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to listen: %v", err)
	}
	defer ln.Close()

	if _, err := WrapIngressListener(ln, nil); err == nil {
		t.Fatal("expected error for nil trusted proxies")
	}
	if _, err := WrapIngressListener(ln, []string{}); err == nil {
		t.Fatal("expected error for empty trusted proxies")
	}
}

func TestWrapIngressListener_V1(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to listen: %v", err)
	}
	defer ln.Close()

	wrapped, err := WrapIngressListener(ln, []string{"127.0.0.1"})
	if err != nil {
		t.Fatalf("WrapIngressListener failed: %v", err)
	}
	defer wrapped.Close()

	done := make(chan struct{})
	var clientIP string

	go func() {
		defer close(done)
		conn, err := wrapped.Accept()
		if err != nil {
			t.Errorf("accept error: %v", err)
			return
		}
		defer conn.Close()
		clientIP, _, _ = net.SplitHostPort(conn.RemoteAddr().String())
	}()

	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("dial failed: %v", err)
	}
	defer conn.Close()

	// Write PROXY v1 text header
	header := "PROXY TCP4 203.0.113.195 70.41.3.18 56324 25565\r\n"
	if _, err := conn.Write([]byte(header)); err != nil {
		t.Fatalf("failed to write proxy header: %v", err)
	}

	<-done
	if clientIP != "203.0.113.195" {
		t.Errorf("expected client IP 203.0.113.195, got %s", clientIP)
	}
}

func TestWrapIngressListener_V2(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to listen: %v", err)
	}
	defer ln.Close()

	wrapped, err := WrapIngressListener(ln, []string{"127.0.0.0/8"})
	if err != nil {
		t.Fatalf("WrapIngressListener failed: %v", err)
	}
	defer wrapped.Close()

	done := make(chan struct{})
	var clientIP string

	go func() {
		defer close(done)
		conn, err := wrapped.Accept()
		if err != nil {
			t.Errorf("accept error: %v", err)
			return
		}
		defer conn.Close()
		clientIP, _, _ = net.SplitHostPort(conn.RemoteAddr().String())
	}()

	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("dial failed: %v", err)
	}
	defer conn.Close()

	clientAddr, _ := net.ResolveTCPAddr("tcp", "198.51.100.42:12345")
	localAddr, _ := net.ResolveTCPAddr("tcp", "127.0.0.1:25565")
	if err := WriteProxyV2Header(conn, clientAddr, localAddr); err != nil {
		t.Fatalf("WriteProxyV2Header failed: %v", err)
	}

	<-done
	if clientIP != "198.51.100.42" {
		t.Errorf("expected client IP 198.51.100.42, got %s", clientIP)
	}
}

// Ensures untrusted peers cannot forge RemoteAddr or trigger header stalls
func TestWrapIngressListener_UntrustedPeerSkipped(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to listen: %v", err)
	}
	defer ln.Close()

	wrapped, err := WrapIngressListener(ln, []string{"10.0.0.0/8"})
	if err != nil {
		t.Fatalf("WrapIngressListener failed: %v", err)
	}
	defer wrapped.Close()

	t.Run("forged header ignored", func(t *testing.T) {
		done := make(chan struct{})
		var gotIP string
		var gotPayload string
		go func() {
			defer close(done)
			conn, err := wrapped.Accept()
			if err != nil {
				t.Errorf("accept error: %v", err)
				return
			}
			defer conn.Close()
			gotIP, _, _ = net.SplitHostPort(conn.RemoteAddr().String())
			buf := make([]byte, 64)
			n, _ := conn.Read(buf)
			gotPayload = string(buf[:n])
		}()

		conn, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			t.Fatalf("dial failed: %v", err)
		}
		defer conn.Close()

		forged := "PROXY TCP4 203.0.113.195 70.41.3.18 56324 25565\r\n"
		if _, err := conn.Write([]byte(forged)); err != nil {
			t.Fatalf("write failed: %v", err)
		}
		<-done
		if gotIP != "127.0.0.1" {
			t.Fatalf("untrusted peer forged RemoteAddr: got %s", gotIP)
		}
		if gotPayload != forged {
			t.Fatalf("forged bytes should stay unparsed, got %q", gotPayload)
		}
	})

	t.Run("short P payload does not stall", func(t *testing.T) {
		done := make(chan string, 1)
		go func() {
			conn, err := wrapped.Accept()
			if err != nil {
				return
			}
			defer conn.Close()
			conn.SetReadDeadline(time.Now().Add(time.Second))
			buf := make([]byte, 16)
			n, _ := conn.Read(buf)
			done <- string(buf[:n])
		}()

		conn, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			t.Fatalf("dial failed: %v", err)
		}
		defer conn.Close()

		if _, err := conn.Write([]byte("POST /")); err != nil {
			t.Fatalf("write failed: %v", err)
		}
		select {
		case got := <-done:
			if got != "POST /" {
				t.Fatalf("got %q, want %q", got, "POST /")
			}
		case <-time.After(time.Second):
			t.Fatal("untrusted short payload stalled reading PROXY header")
		}
	})
}

// Verifies rebind checks detect duplicate and removed CIDRs accurately
func TestNeedsRebindTrustedProxies(t *testing.T) {
	sock := NewListenerSocket(&Config{
		IngressProxyProtocol: true,
		TrustedProxies:       []string{"10.0.0.0/8", "172.19.0.2"},
	})
	if sock.NeedsRebind(true, []string{"172.19.0.2/32", "10.0.0.0/8"}) {
		t.Fatal("equivalent reordered proxies should not trigger rebind")
	}
	if !sock.NeedsRebind(true, []string{"10.0.0.0/8", "10.0.0.0/8"}) {
		t.Fatal("duplicate CIDR replacing removed proxy must trigger rebind")
	}
	if !sock.NeedsRebind(false, []string{"10.0.0.0/8", "172.19.0.2"}) {
		t.Fatal("toggling PROXY protocol must trigger rebind")
	}
}

// Verifies TCP half-close works through a PROXY protocol connection
func TestCloseWriteThroughProxyProto(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to listen: %v", err)
	}
	defer ln.Close()

	wrapped, err := WrapIngressListener(ln, []string{"127.0.0.1"})
	if err != nil {
		t.Fatalf("WrapIngressListener failed: %v", err)
	}
	defer wrapped.Close()

	received := make(chan string, 1)
	go func() {
		conn, err := wrapped.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		rc := &replayConn{Conn: conn}
		// Trigger header parsing then half-close server write side
		buf := make([]byte, 5)
		if _, err := io.ReadFull(rc, buf); err != nil {
			return
		}
		if err := rc.CloseWrite(); err != nil {
			t.Errorf("CloseWrite failed: %v", err)
			return
		}
		rest, _ := io.ReadAll(rc)
		received <- string(buf) + string(rest)
	}()

	client, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("dial failed: %v", err)
	}
	defer client.Close()

	if _, err := client.Write([]byte("PROXY TCP4 203.0.113.195 127.0.0.1 12345 25565\r\nhello")); err != nil {
		t.Fatalf("write failed: %v", err)
	}
	// Wait for server FIN while client write side stays open
	client.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := client.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("expected EOF from server half-close, got %v", err)
	}
	if _, err := client.Write([]byte("-world")); err != nil {
		t.Fatalf("client write after server half-close failed: %v", err)
	}
	client.(*net.TCPConn).CloseWrite()

	select {
	case got := <-received:
		if got != "hello-world" {
			t.Fatalf("got %q, want %q", got, "hello-world")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for half-closed read to finish")
	}
}
