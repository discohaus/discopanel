package proxy

import (
	"bufio"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/discohaus/discopanel/pkg/config"
	"github.com/discohaus/discopanel/pkg/logger"
	v1 "github.com/discohaus/discopanel/pkg/proto/discopanel/v1"
	"github.com/gorilla/websocket"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/h2c"
)

func TestIsWebSocketRequest(t *testing.T) {
	cases := []struct {
		name       string
		connection []string
		upgrade    []string
		want       bool
	}{
		{
			name:       "standard upgrade",
			connection: []string{"Upgrade"},
			upgrade:    []string{"websocket"},
			want:       true,
		},
		{
			name:       "keep-alive with upgrade token and mixed case",
			connection: []string{"keep-alive, Upgrade"},
			upgrade:    []string{"WebSocket"},
			want:       true,
		},
		{
			name:       "multiple connection headers",
			connection: []string{"keep-alive", "upgrade"},
			upgrade:    []string{"websocket"},
			want:       true,
		},
		{
			name:       "missing upgrade token in connection",
			connection: []string{"keep-alive"},
			upgrade:    []string{"websocket"},
			want:       false,
		},
		{
			name:    "missing connection header",
			upgrade: []string{"websocket"},
			want:    false,
		},
		{
			name:       "non-token substring in connection",
			connection: []string{"x-upgrade"},
			upgrade:    []string{"websocket"},
			want:       false,
		},
		{
			name:       "non-websocket upgrade protocol",
			connection: []string{"Upgrade"},
			upgrade:    []string{"h2c"},
			want:       false,
		},
		{
			name:       "missing upgrade header",
			connection: []string{"Upgrade"},
			want:       false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodGet, "http://example.com/ws", nil)
			if err != nil {
				t.Fatal(err)
			}
			for _, v := range tc.connection {
				req.Header.Add("Connection", v)
			}
			for _, v := range tc.upgrade {
				req.Header.Add("Upgrade", v)
			}
			if got := isWebSocketRequest(req); got != tc.want {
				t.Fatalf("isWebSocketRequest() = %v, want %v", got, tc.want)
			}
		})
	}
}

func startRouteProxyTest(t *testing.T, cfg *Config, ownerKind, hostname string, handler http.Handler) *ListenerSocket {
	t.Helper()
	backendLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	if ownerKind == OwnerPanel {
		handler = h2c.NewHandler(handler, &http2.Server{})
	}
	backend := &http.Server{Handler: handler}
	go func() { _ = backend.Serve(backendLn) }()
	t.Cleanup(func() { backend.Close() })

	cfg.ListenAddr = "127.0.0.1:0"
	cfg.Logger = logger.New()
	sock := NewListenerSocket(cfg)
	if err := sock.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sock.Stop() })

	sock.SetRoutes([]Route{{
		ServerID:    "svc",
		OwnerKind:   ownerKind,
		OwnerID:     "svc",
		Hostname:    hostname,
		Protocol:    v1.ModuleProtocol_MODULE_PROTOCOL_HTTP,
		BackendHost: "127.0.0.1",
		BackendPort: backendLn.Addr().(*net.TCPAddr).Port,
	}})
	return sock
}

func waitForActiveConns(t *testing.T, st *RouteStats, want int64) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if st.ActiveConns.Load() == want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("ActiveConns = %d, want %d", st.ActiveConns.Load(), want)
}

func TestHTTPKeepAliveAfterUpgradeResponse(t *testing.T) {
	for _, owner := range []string{OwnerPanel, OwnerModule} {
		for _, status := range []int{http.StatusOK, http.StatusForbidden} {
			t.Run(fmt.Sprintf("%s/%d", owner, status), func(t *testing.T) {
				const host = "panel.example.com"
				handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/ws" {
						if !isWebSocketRequest(r) {
							t.Error("backend did not receive upgrade request")
						}
						w.WriteHeader(status)
						return
					}
					if r.Header.Get("Upgrade") != "" || r.Header.Get("X-Forwarded-Proto") != "http" {
						t.Errorf("unexpected follow-up headers: %v", r.Header)
					}
					w.WriteHeader(http.StatusNoContent)
				})
				sock := startRouteProxyTest(t, &Config{}, owner, host, handler)
				// Use one socket so the client cannot silently reconnect between requests.
				conn, err := net.DialTimeout("tcp", sock.listener.Addr().String(), 5*time.Second)
				if err != nil {
					t.Fatal(err)
				}
				defer conn.Close()
				if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
					t.Fatal(err)
				}
				reader := bufio.NewReader(conn)
				for _, path := range []string{"/ws", "/health"} {
					req, err := http.NewRequest(http.MethodGet, "http://"+sock.listener.Addr().String()+path, nil)
					if err != nil {
						t.Fatal(err)
					}
					req.Host = host
					want := http.StatusNoContent
					if path == "/ws" {
						req.Header.Set("Connection", "Upgrade")
						req.Header.Set("Upgrade", "websocket")
						want = status
					}
					if err := req.Write(conn); err != nil {
						t.Fatal(err)
					}
					resp, err := http.ReadResponse(reader, req)
					if err != nil {
						t.Fatal(err)
					}
					_, err = io.Copy(io.Discard, resp.Body)
					resp.Body.Close()
					if err != nil {
						t.Fatal(err)
					}
					if resp.StatusCode != want {
						t.Fatalf("%s: got %d, want %d", path, resp.StatusCode, want)
					}
				}
			})
		}
	}
}

func TestWebSocketUpgradeSuccessAndStats(t *testing.T) {
	upgrader := websocket.Upgrader{
		CheckOrigin: func(r *http.Request) bool { return true },
	}

	for _, ownerKind := range []string{OwnerModule, OwnerPanel} {
		t.Run(ownerKind, func(t *testing.T) {
			mux := http.NewServeMux()
			mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprintf(w, "proto=%s", r.Proto)
			})
			mux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
				xff := r.Header.Get("X-Forwarded-For")
				proto := r.Header.Get("X-Forwarded-Proto")
				host := r.Host
				conn, err := upgrader.Upgrade(w, r, nil)
				if err != nil {
					return
				}
				defer conn.Close()

				for {
					mt, msg, err := conn.ReadMessage()
					if err != nil {
						return
					}
					reply := fmt.Sprintf("echo:%s|xff=%s|proto=%s|host=%s", string(msg), xff, proto, host)
					if err := conn.WriteMessage(mt, []byte(reply)); err != nil {
						return
					}
				}
			})

			sock := startRouteProxyTest(t, &Config{TrustedEdge: false}, ownerKind, "panel.example.com", mux)

			// Verify normal HTTP request still uses h2c for panel and HTTP/1.1 for module
			req, _ := http.NewRequest(http.MethodGet, "http://"+sock.listener.Addr().String()+"/health", nil)
			req.Host = "panel.example.com"
			healthResp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("health request failed: %v", err)
			}
			healthBody, _ := io.ReadAll(healthResp.Body)
			healthResp.Body.Close()
			if healthResp.StatusCode != http.StatusOK {
				t.Fatalf("health status = %d, want 200", healthResp.StatusCode)
			}
			if ownerKind == OwnerPanel && string(healthBody) != "proto=HTTP/2.0" {
				t.Fatalf("panel health body = %q, want proto=HTTP/2.0", string(healthBody))
			}

			// Upgrade to WebSocket through the proxy with spoofed forwarding headers
			hdr := http.Header{}
			hdr.Set("Host", "panel.example.com")
			hdr.Set("X-Forwarded-For", "203.0.113.42")
			hdr.Set("X-Forwarded-Proto", "https")

			wsURL := "ws://" + sock.listener.Addr().String() + "/ws"
			dialer := websocket.Dialer{HandshakeTimeout: 3 * time.Second}
			wsConn, resp, err := dialer.Dial(wsURL, hdr)
			if err != nil {
				t.Fatalf("websocket dial failed: %v", err)
			}
			if resp.StatusCode != http.StatusSwitchingProtocols {
				t.Fatalf("upgrade status = %d, want 101", resp.StatusCode)
			}

			st := sock.statsFor("svc")
			waitForActiveConns(t, st, 1)

			payload := "hello-discopanel-ws"
			if err := wsConn.WriteMessage(websocket.TextMessage, []byte(payload)); err != nil {
				t.Fatalf("write ws message: %v", err)
			}
			mt, got, err := wsConn.ReadMessage()
			if err != nil {
				t.Fatalf("read ws message: %v", err)
			}
			if mt != websocket.TextMessage {
				t.Fatalf("message type = %d, want text", mt)
			}
			want := "echo:hello-discopanel-ws|xff=127.0.0.1|proto=http|host=panel.example.com"
			if string(got) != want {
				t.Fatalf("ws reply = %q, want %q", string(got), want)
			}

			// Send a second bidirectional message
			if err := wsConn.WriteMessage(websocket.TextMessage, []byte("second-frame")); err != nil {
				t.Fatalf("write second ws message: %v", err)
			}
			_, got2, err := wsConn.ReadMessage()
			if err != nil {
				t.Fatalf("read second ws message: %v", err)
			}
			if !strings.HasPrefix(string(got2), "echo:second-frame|") {
				t.Fatalf("second ws reply = %q, want echo:second-frame prefix", string(got2))
			}

			// Close WebSocket cleanly and verify RouteStats
			_ = wsConn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""))
			wsConn.Close()

			waitForActiveConns(t, st, 0)
			if total := st.TotalConns.Load(); total != 2 {
				t.Fatalf("TotalConns = %d, want 2", total)
			}
			if toBackend := st.BytesToBackend.Load(); toBackend < int64(len(payload)+len("second-frame")) {
				t.Fatalf("BytesToBackend = %d, want >= %d", toBackend, len(payload)+len("second-frame"))
			}
			if toClient := st.BytesToClient.Load(); toClient < int64(len(want)) {
				t.Fatalf("BytesToClient = %d, want >= %d", toClient, len(want))
			}
		})
	}
}

func TestWebSocketUpgradeOverTLS(t *testing.T) {
	entry, certPEM := testCertFiles(t, "panel.example.com")
	upgrader := websocket.Upgrader{
		CheckOrigin: func(r *http.Request) bool { return true },
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		proto := r.Header.Get("X-Forwarded-Proto")
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		mt, msg, err := conn.ReadMessage()
		if err != nil {
			return
		}
		_ = conn.WriteMessage(mt, []byte(fmt.Sprintf("%s|proto=%s", string(msg), proto)))
	})

	sock := startRouteProxyTest(t, &Config{
		Certs: LoadTLSCertificates([]config.TLSCertificate{entry}, logger.New()),
	}, OwnerPanel, "panel.example.com", mux)

	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM([]byte(certPEM))
	dialer := websocket.Dialer{
		HandshakeTimeout: 3 * time.Second,
		TLSClientConfig: &tls.Config{
			ServerName: "panel.example.com",
			RootCAs:    pool,
		},
	}

	hdr := http.Header{}
	hdr.Set("Host", "panel.example.com")
	wsConn, resp, err := dialer.Dial("wss://"+sock.listener.Addr().String()+"/ws", hdr)
	if err != nil {
		t.Fatalf("wss dial failed: %v", err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("wss status = %d, want 101", resp.StatusCode)
	}

	if err := wsConn.WriteMessage(websocket.TextMessage, []byte("tls-ping")); err != nil {
		t.Fatal(err)
	}
	_, msg, err := wsConn.ReadMessage()
	if err != nil {
		t.Fatal(err)
	}
	if want := "tls-ping|proto=https"; string(msg) != want {
		t.Fatalf("wss reply = %q, want %q", string(msg), want)
	}
	wsConn.Close()

	st := sock.statsFor("svc")
	waitForActiveConns(t, st, 0)
	if st.BytesToBackend.Load() <= 0 || st.BytesToClient.Load() <= 0 {
		t.Fatalf("expected non-zero byte counters, got toBackend=%d toClient=%d",
			st.BytesToBackend.Load(), st.BytesToClient.Load())
	}
}
