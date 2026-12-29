package proxy

import (
	"bufio"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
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

func startRouteProxyTestWithConnState(t *testing.T, cfg *Config, ownerKind, hostname string, handler http.Handler, connState func(net.Conn, http.ConnState)) *ListenerSocket {
	t.Helper()
	backendLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	if ownerKind == OwnerPanel {
		handler = h2c.NewHandler(handler, &http2.Server{})
	}
	backend := &http.Server{
		Handler:   handler,
		ConnState: connState,
	}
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

func waitForConnClosed(t *testing.T, mu *sync.Mutex, closed map[string]bool, addr string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		isClosed := closed[addr]
		mu.Unlock()
		if isClosed {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("backend connection %s stayed open after cleanup", addr)
}

func TestWebSocketUpgradeBypassesDefaultProxy(t *testing.T) {
	var trapHits atomic.Int32
	var trapSawUpgrade atomic.Bool
	trapProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		trapHits.Add(1)
		if isWebSocketRequest(r) {
			trapSawUpgrade.Store(true)
			http.Error(w, "websocket routed via HTTP_PROXY", http.StatusForbidden)
			return
		}
		_, _ = io.WriteString(w, "via-proxy")
	}))
	t.Cleanup(trapProxy.Close)

	prevDefaultTransport := http.DefaultTransport
	baseTransport, ok := prevDefaultTransport.(*http.Transport)
	if !ok {
		t.Fatalf("http.DefaultTransport has type %T, want *http.Transport", prevDefaultTransport)
	}
	trapURL, err := url.Parse(trapProxy.URL)
	if err != nil {
		t.Fatal(err)
	}
	proxiedDefault := baseTransport.Clone()
	proxiedDefault.Proxy = http.ProxyURL(trapURL)
	http.DefaultTransport = proxiedDefault
	t.Cleanup(func() {
		http.DefaultTransport = prevDefaultTransport
		proxiedDefault.CloseIdleConnections()
	})

	upgrader := websocket.Upgrader{
		CheckOrigin: func(r *http.Request) bool { return true },
	}

	for _, ownerKind := range []string{OwnerModule, OwnerPanel} {
		t.Run(ownerKind, func(t *testing.T) {
			const host = "panel.example.com"
			trapHits.Store(0)
			trapSawUpgrade.Store(false)

			var connMu sync.Mutex
			closedConns := make(map[string]bool)
			var rejectAddrs []string

			mux := http.NewServeMux()
			mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprintf(w, "proto=%s", r.Proto)
			})
			mux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
				conn, err := upgrader.Upgrade(w, r, nil)
				if err != nil {
					return
				}
				defer conn.Close()
				mt, msg, err := conn.ReadMessage()
				if err != nil {
					return
				}
				_ = conn.WriteMessage(mt, append([]byte("direct:"), msg...))
			})
			mux.HandleFunc("/ws-reject", func(w http.ResponseWriter, r *http.Request) {
				connMu.Lock()
				rejectAddrs = append(rejectAddrs, r.RemoteAddr)
				connMu.Unlock()
				w.WriteHeader(http.StatusForbidden)
			})

			sock := startRouteProxyTestWithConnState(t, &Config{}, ownerKind, host, mux, func(c net.Conn, state http.ConnState) {
				if state == http.StateClosed {
					connMu.Lock()
					closedConns[c.RemoteAddr().String()] = true
					connMu.Unlock()
				}
			})

			// WebSocket upgrade must dial the backend directly instead of using DefaultTransport's proxy.
			hdr := http.Header{}
			hdr.Set("Host", host)
			dialer := websocket.Dialer{HandshakeTimeout: 3 * time.Second}
			wsConn, resp, err := dialer.Dial("ws://"+sock.listener.Addr().String()+"/ws", hdr)
			if err != nil {
				t.Fatalf("websocket dial failed (trapHits=%d trapSawUpgrade=%v): %v",
					trapHits.Load(), trapSawUpgrade.Load(), err)
			}
			if resp.StatusCode != http.StatusSwitchingProtocols {
				t.Fatalf("upgrade status = %d, want 101", resp.StatusCode)
			}
			if err := wsConn.WriteMessage(websocket.TextMessage, []byte("ping")); err != nil {
				t.Fatal(err)
			}
			_, got, err := wsConn.ReadMessage()
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != "direct:ping" {
				t.Fatalf("ws reply = %q, want direct:ping", string(got))
			}
			wsConn.Close()
			if trapHits.Load() != 0 || trapSawUpgrade.Load() {
				t.Fatalf("websocket upgrade hit default proxy: hits=%d upgrade=%v",
					trapHits.Load(), trapSawUpgrade.Load())
			}

			// Direct client to talk to the local proxy listener without hitting DefaultTransport.
			directTransport := &http.Transport{}
			t.Cleanup(directTransport.CloseIdleConnections)
			directClient := &http.Client{Transport: directTransport}

			// Repeated WebSocket upgrade requests must reuse the direct upgrade transport.
			for i := 0; i < 2; i++ {
				req, err := http.NewRequest(http.MethodGet, "http://"+sock.listener.Addr().String()+"/ws-reject", nil)
				if err != nil {
					t.Fatal(err)
				}
				req.Host = host
				req.Header.Set("Connection", "Upgrade")
				req.Header.Set("Upgrade", "websocket")
				res, err := directClient.Do(req)
				if err != nil {
					t.Fatalf("ws-reject request %d failed: %v", i, err)
				}
				_, _ = io.Copy(io.Discard, res.Body)
				res.Body.Close()
				if res.StatusCode != http.StatusForbidden {
					t.Fatalf("ws-reject status = %d, want 403", res.StatusCode)
				}
			}
			if trapHits.Load() != 0 {
				t.Fatalf("ws-reject hit default proxy: hits=%d", trapHits.Load())
			}

			connMu.Lock()
			if len(rejectAddrs) != 2 {
				connMu.Unlock()
				t.Fatalf("got %d ws-reject requests, want 2", len(rejectAddrs))
			}
			firstRejectAddr, secondRejectAddr := rejectAddrs[0], rejectAddrs[1]
			connMu.Unlock()
			if firstRejectAddr != secondRejectAddr {
				t.Fatalf("expected reusable WebSocket transport to pool backend conn: first=%s second=%s",
					firstRejectAddr, secondRejectAddr)
			}

			// Ordinary HTTP behavior: module keeps default nil transport (DefaultTransport), panel keeps h2c.
			req, err := http.NewRequest(http.MethodGet, "http://"+sock.listener.Addr().String()+"/health", nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Host = host
			healthResp, err := directClient.Do(req)
			if err != nil {
				t.Fatalf("health request failed: %v", err)
			}
			healthBody, err := io.ReadAll(healthResp.Body)
			healthResp.Body.Close()
			if err != nil {
				t.Fatal(err)
			}
			if healthResp.StatusCode != http.StatusOK {
				t.Fatalf("health status = %d, want 200", healthResp.StatusCode)
			}
			if ownerKind == OwnerModule {
				if string(healthBody) != "via-proxy" || trapHits.Load() != 1 {
					t.Fatalf("module ordinary HTTP = %q (trapHits=%d), want via-proxy (trapHits=1)",
						string(healthBody), trapHits.Load())
				}
			} else {
				if string(healthBody) != "proto=HTTP/2.0" || trapHits.Load() != 0 {
					t.Fatalf("panel ordinary HTTP = %q (trapHits=%d), want proto=HTTP/2.0 (trapHits=0)",
						string(healthBody), trapHits.Load())
				}
			}

			// Removing the route must evict cached proxies and close idle WebSocket transport connections.
			sock.SetRoutes(nil)
			sock.httpLane.proxiesMutex.Lock()
			remainingProxies := len(sock.httpLane.proxies)
			sock.httpLane.proxiesMutex.Unlock()
			if remainingProxies != 0 {
				t.Fatalf("remaining cached proxies after SetRoutes(nil) = %d, want 0", remainingProxies)
			}
			waitForConnClosed(t, &connMu, closedConns, firstRejectAddr)
		})
	}
}

func TestHTTPLaneStopClosesIdleUpgradeTransport(t *testing.T) {
	const host = "panel.example.com"
	var connMu sync.Mutex
	closedConns := make(map[string]bool)
	var rejectAddr string

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		connMu.Lock()
		rejectAddr = r.RemoteAddr
		connMu.Unlock()
		w.WriteHeader(http.StatusForbidden)
	})

	sock := startRouteProxyTestWithConnState(t, &Config{}, OwnerModule, host, handler, func(c net.Conn, state http.ConnState) {
		if state == http.StateClosed {
			connMu.Lock()
			closedConns[c.RemoteAddr().String()] = true
			connMu.Unlock()
		}
	})

	directTransport := &http.Transport{}
	t.Cleanup(directTransport.CloseIdleConnections)
	directClient := &http.Client{Transport: directTransport}

	req, err := http.NewRequest(http.MethodGet, "http://"+sock.listener.Addr().String()+"/ws-reject", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = host
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	res, err := directClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, res.Body)
	res.Body.Close()
	if res.StatusCode != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", res.StatusCode)
	}

	connMu.Lock()
	addr := rejectAddr
	connMu.Unlock()
	if addr == "" {
		t.Fatal("backend did not record upgrade request address")
	}

	if err := sock.Stop(); err != nil {
		t.Fatal(err)
	}
	waitForConnClosed(t, &connMu, closedConns, addr)
}

func TestServeHTTPConcurrentRouteRemovalDoesNotRepopulateProxyCache(t *testing.T) {
	const host = "panel.example.com"

	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	t.Cleanup(backend.Close)

	backendAddr := backend.Listener.Addr().(*net.TCPAddr)
	makeRoute := func() *Route {
		return &Route{
			ServerID:    "svc",
			OwnerKind:   OwnerModule,
			OwnerID:     "svc",
			Hostname:    host,
			Protocol:    v1.ModuleProtocol_MODULE_PROTOCOL_HTTP,
			BackendHost: "127.0.0.1",
			BackendPort: backendAddr.Port,
		}
	}

	for _, tc := range []struct {
		name   string
		remove func(*httpLane)
	}{
		{
			name: "remove",
			remove: func(lane *httpLane) {
				lane.remove(host)
			},
		},
		{
			name: "setRoutes",
			remove: func(lane *httpLane) {
				lane.setRoutes(nil)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var removeOnStats atomic.Bool
			var lane *httpLane
			lane = newHTTPLane(logger.New(), false, func(string) *RouteStats {
				if removeOnStats.CompareAndSwap(true, false) {
					tc.remove(lane)
				}
				return &RouteStats{}
			})
			t.Cleanup(lane.stop)

			lane.setRoutes(map[string]*Route{host: makeRoute()})

			newWSUpgradeReq := func() *http.Request {
				req := httptest.NewRequest(http.MethodGet, "http://"+host+"/ws-reject", nil)
				req.Host = host
				req.Header.Set("Connection", "Upgrade")
				req.Header.Set("Upgrade", "websocket")
				return req
			}

			// Prime the cached WebSocket proxy for this backend.
			rec1 := httptest.NewRecorder()
			lane.ServeHTTP(rec1, newWSUpgradeReq())
			if rec1.Code != http.StatusForbidden {
				t.Fatalf("priming request status = %d, want 403", rec1.Code)
			}

			// Remove the route between route lookup and proxying; ServeHTTP must not
			// repopulate lane.proxies with the removed backend's transport.
			removeOnStats.Store(true)
			rec2 := httptest.NewRecorder()
			lane.ServeHTTP(rec2, newWSUpgradeReq())
			if rec2.Code != http.StatusForbidden {
				t.Fatalf("in-flight request status = %d, want 403", rec2.Code)
			}

			lane.proxiesMutex.Lock()
			remaining := len(lane.proxies)
			lane.proxiesMutex.Unlock()
			if remaining != 0 {
				t.Fatalf("remaining cached proxies after concurrent %s = %d, want 0", tc.name, remaining)
			}
		})
	}
}

func TestHTTPLaneConcurrentRouteRemovalDuringBackendIOAndPruneOrdering(t *testing.T) {
	const hostA = "a.example.com"
	const hostB = "b.example.com"

	enteredBackend := make(chan struct{}, 1)
	releaseBackend := make(chan struct{})
	var blockOnce atomic.Bool

	backendA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if blockOnce.CompareAndSwap(true, false) {
			enteredBackend <- struct{}{}
			<-releaseBackend
		}
		w.WriteHeader(http.StatusForbidden)
	}))
	t.Cleanup(backendA.Close)

	backendB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	t.Cleanup(backendB.Close)

	portA := backendA.Listener.Addr().(*net.TCPAddr).Port
	portB := backendB.Listener.Addr().(*net.TCPAddr).Port
	makeRoute := func(host string, port int) *Route {
		return &Route{
			ServerID:    host,
			OwnerKind:   OwnerModule,
			OwnerID:     host,
			Hostname:    host,
			Protocol:    v1.ModuleProtocol_MODULE_PROTOCOL_HTTP,
			BackendHost: "127.0.0.1",
			BackendPort: port,
		}
	}

	lane := newHTTPLane(logger.New(), false, func(string) *RouteStats {
		return &RouteStats{}
	})
	t.Cleanup(lane.stop)

	newWSReq := func(host string) *http.Request {
		req := httptest.NewRequest(http.MethodGet, "http://"+host+"/ws-reject", nil)
		req.Host = host
		req.Header.Set("Connection", "Upgrade")
		req.Header.Set("Upgrade", "websocket")
		return req
	}

	// Verify route updates do not block on in-flight backend network I/O.
	lane.setRoutes(map[string]*Route{hostA: makeRoute(hostA, portA)})
	blockOnce.Store(true)
	reqDone := make(chan int, 1)
	go func() {
		rec := httptest.NewRecorder()
		lane.ServeHTTP(rec, newWSReq(hostA))
		reqDone <- rec.Code
	}()

	select {
	case <-enteredBackend:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for backend request")
	}

	removeDone := make(chan struct{})
	go func() {
		lane.setRoutes(nil)
		close(removeDone)
	}()

	select {
	case <-removeDone:
	case <-time.After(3 * time.Second):
		close(releaseBackend)
		t.Fatal("setRoutes blocked while ServeHTTP was performing backend I/O")
	}

	close(releaseBackend)
	if code := <-reqDone; code != http.StatusForbidden {
		t.Fatalf("in-flight request status = %d, want 403", code)
	}

	lane.proxiesMutex.Lock()
	remaining := len(lane.proxies)
	lane.proxiesMutex.Unlock()
	if remaining != 0 {
		t.Fatalf("remaining cached proxies after setRoutes(nil) during I/O = %d, want 0", remaining)
	}

	// Verify concurrent ServeHTTP, setRoutes, and remove never leave stale proxies
	// for removed backends and never race or invert locks.
	var wg sync.WaitGroup
	stopCh := make(chan struct{})
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			host := hostA
			if id%2 == 1 {
				host = hostB
			}
			for {
				select {
				case <-stopCh:
					return
				default:
					rec := httptest.NewRecorder()
					lane.ServeHTTP(rec, newWSReq(host))
				}
			}
		}(i)
	}

	for i := 0; i < 100; i++ {
		switch i % 4 {
		case 0:
			lane.setRoutes(map[string]*Route{hostA: makeRoute(hostA, portA)})
		case 1:
			lane.setRoutes(map[string]*Route{hostA: makeRoute(hostA, portA), hostB: makeRoute(hostB, portB)})
		case 2:
			lane.remove(hostA)
		case 3:
			lane.setRoutes(nil)
		}
	}

	// Settle on hostB only while requests are still running, then stop requests
	// and verify hostA has no stale cached proxy.
	lane.setRoutes(map[string]*Route{hostB: makeRoute(hostB, portB)})
	close(stopCh)
	wg.Wait()

	addrB := makeRoute(hostB, portB).BackendAddr()
	lane.proxiesMutex.Lock()
	for key := range lane.proxies {
		if key.addr != addrB {
			lane.proxiesMutex.Unlock()
			t.Fatalf("unexpected stale cached proxy key %+v while only %s is live", key, addrB)
		}
	}
	lane.proxiesMutex.Unlock()

	lane.setRoutes(nil)
	lane.proxiesMutex.Lock()
	remaining = len(lane.proxies)
	lane.proxiesMutex.Unlock()
	if remaining != 0 {
		t.Fatalf("remaining cached proxies after final setRoutes(nil) = %d, want 0", remaining)
	}

	// Verify concurrent setRoutes(nil) cannot prune a live route installed after it.
	for i := 0; i < 50; i++ {
		lane.setRoutes(map[string]*Route{hostA: makeRoute(hostA, portA)})
		rec := httptest.NewRecorder()
		lane.ServeHTTP(rec, newWSReq(hostA))

		clearDone := make(chan struct{})
		go func() {
			lane.setRoutes(nil)
			close(clearDone)
		}()

		lane.setRoutes(map[string]*Route{hostA: makeRoute(hostA, portA)})
		if len(lane.routes()) == 1 {
			rec2 := httptest.NewRecorder()
			lane.ServeHTTP(rec2, newWSReq(hostA))
			<-clearDone
			if len(lane.routes()) == 1 {
				lane.proxiesMutex.Lock()
				cached := len(lane.proxies)
				lane.proxiesMutex.Unlock()
				if cached == 0 {
					t.Fatalf("iteration %d: live route proxy was evicted by stale concurrent prune", i)
				}
			}
		} else {
			<-clearDone
		}
	}
}
