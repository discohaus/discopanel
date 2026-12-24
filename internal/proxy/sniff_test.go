package proxy

import (
	"bufio"
	"bytes"
	"io"
	"net"
	"testing"
	"time"

	"github.com/discohaus/discopanel/pkg/logger"
	"github.com/discohaus/discopanel/pkg/mcproto"
	v1 "github.com/discohaus/discopanel/pkg/proto/discopanel/v1"
)

// Verifies HTTP method detection including split writes and MC bytes
func TestSniffHTTP(t *testing.T) {
	for _, tc := range []struct {
		name  string
		bytes []byte
		split bool
		want  bool
	}{
		{"get request", []byte("GET / HTTP/1.1\r\n"), false, true},
		{"h2c preface", []byte("PRI * HTTP/2.0\r\n"), false, true},
		{"split post", []byte("POST /join HTTP/1.1\r\n"), true, true},
		{"mc handshake bytes", []byte{0x10, 0x00, 0xff, 0x0c}, false, false},
		{"method lookalike", []byte("GETX / HTTP/1.1\r\n"), false, false},
		{"eof mid method", []byte("PO"), false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, server := net.Pipe()
			defer client.Close()
			defer server.Close()
			go func() {
				if tc.split {
					for _, b := range tc.bytes {
						client.Write([]byte{b})
						time.Sleep(time.Millisecond)
					}
				} else {
					client.Write(tc.bytes)
				}
				client.Close()
			}()
			br := bufio.NewReaderSize(server, mcproto.MaxHandshakeLength)
			if _, err := br.Peek(1); err != nil && tc.want {
				t.Fatalf("peek failed %v", err)
			}
			if got := sniffHTTP(br); got != tc.want {
				t.Fatalf("sniff = %v, want %v", got, tc.want)
			}
		})
	}
}

func mcTestSocket(t *testing.T) (*ListenerSocket, net.Listener) {
	t.Helper()
	backendLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { backendLn.Close() })

	sock := NewListenerSocket(&Config{ListenAddr: "127.0.0.1:0", Logger: logger.New()})
	if err := sock.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sock.Stop() })
	sock.SetRoutes([]Route{{
		ServerID: "srv-mc", OwnerKind: OwnerServer, OwnerID: "srv-mc",
		Protocol: v1.ModuleProtocol_MODULE_PROTOCOL_MINECRAFT, Hostname: "play.example.com",
		State: v1.ProxyRouteState_PROXY_ROUTE_STATE_ONLINE, BackendHost: "127.0.0.1",
		BackendPort: backendLn.Addr().(*net.TCPAddr).Port,
	}})
	return sock, backendLn
}

func mcLoginPacket(t *testing.T, hostname string) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := mcproto.WriteHandshakePacket(&buf, &mcproto.HandshakePacket{
		ProtocolVersion: 767, ServerAddress: hostname, ServerPort: 25565, NextState: mcproto.NextStateLogin,
	}); err != nil {
		t.Fatal(err)
	}
	buf.WriteString("login-start-payload")
	return buf.Bytes()
}

func roundTripMC(t *testing.T, sock *ListenerSocket, backendLn net.Listener, sent []byte, split bool) []byte {
	t.Helper()
	got := make(chan []byte, 1)
	go func() {
		conn, err := backendLn.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		data, _ := io.ReadAll(conn)
		got <- data
	}()

	client, err := net.Dial("tcp", sock.listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if split {
		for _, b := range sent {
			client.Write([]byte{b})
			time.Sleep(time.Millisecond)
		}
	} else {
		client.Write(sent)
	}
	client.(*net.TCPConn).CloseWrite()

	select {
	case data := <-got:
		return data
	case <-time.After(10 * time.Second):
		t.Fatal("backend never saw the connection")
		return nil
	}
}

// Verifies byte-split MC handshakes cross sniffing and rewrite cleanly
func TestMCLoginSplitHandshake(t *testing.T) {
	sock, backendLn := mcTestSocket(t)
	data := roundTripMC(t, sock, backendLn, mcLoginPacket(t, "play.example.com"), true)

	r := bytes.NewReader(data)
	handshake, err := mcproto.ReadHandshakePacket(r)
	if err != nil {
		t.Fatalf("backend handshake unreadable %v", err)
	}
	if handshake.ServerAddress != "localhost" || int(handshake.ServerPort) != backendLn.Addr().(*net.TCPAddr).Port {
		t.Fatalf("unexpected rewritten handshake %+v", handshake)
	}
	if rest, _ := io.ReadAll(r); string(rest) != "login-start-payload" {
		t.Fatalf("payload corrupted, got %q", rest)
	}
}

// Ensures unmatched hostnames get kicked instead of hitting another server
func TestMCUnmatchedHostnameNeverFallsBack(t *testing.T) {
	sock, backendLn := mcTestSocket(t)
	hit := make(chan struct{}, 1)
	go func() {
		if conn, err := backendLn.Accept(); err == nil {
			conn.Close()
			hit <- struct{}{}
		}
	}()

	client, err := net.Dial("tcp", sock.listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	client.Write(mcLoginPacket(t, "wrong.example.com"))
	client.(*net.TCPConn).CloseWrite()

	client.SetReadDeadline(time.Now().Add(5 * time.Second))
	if data, _ := io.ReadAll(client); len(data) == 0 {
		t.Fatal("client must receive disconnect packet")
	}
	select {
	case <-hit:
		t.Fatal("backend must never receive unmatched hostnames")
	case <-time.After(200 * time.Millisecond):
	}
}

// Verifies catch-all takes unknown hosts while exact hosts still win
func TestMCCatchAllRouting(t *testing.T) {
	lobbyLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { lobbyLn.Close() })

	sock, playLn := mcTestSocket(t)
	sock.SetRoutes([]Route{
		{ServerID: "srv-mc", OwnerKind: OwnerServer, OwnerID: "srv-mc", Protocol: v1.ModuleProtocol_MODULE_PROTOCOL_MINECRAFT, Hostname: "play.example.com", State: v1.ProxyRouteState_PROXY_ROUTE_STATE_ONLINE, BackendHost: "127.0.0.1", BackendPort: playLn.Addr().(*net.TCPAddr).Port},
		{ServerID: "srv-lobby", OwnerKind: OwnerServer, OwnerID: "srv-lobby", Protocol: v1.ModuleProtocol_MODULE_PROTOCOL_MINECRAFT, Hostname: "", State: v1.ProxyRouteState_PROXY_ROUTE_STATE_ONLINE, BackendHost: "127.0.0.1", BackendPort: lobbyLn.Addr().(*net.TCPAddr).Port},
	})
	if len(roundTripMC(t, sock, lobbyLn, mcLoginPacket(t, "unknown.example.com"), false)) == 0 {
		t.Fatal("catch-all backend received nothing")
	}
	if len(roundTripMC(t, sock, playLn, mcLoginPacket(t, "play.example.com"), false)) == 0 {
		t.Fatal("exact hostname did not reach target backend")
	}
}
