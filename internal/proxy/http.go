package proxy

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/discohaus/discopanel/pkg/logger"
	"golang.org/x/net/http/httpguts"
)

// Context key for TLS terminated connections
type secureConnKey struct{}

// Reports whether the proxy terminated TLS for this request
func panelTerminated(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	secure, _ := r.Context().Value(secureConnKey{}).(bool)
	return secure
}

// Sets X-Forwarded headers for proxied HTTP requests
func (p *httpLane) stampForwarded(in *http.Request, header http.Header) {
	// Strip client forwarding headers from untrusted peers
	if !p.trustedEdge {
		for _, name := range []string{"Forwarded", "X-Real-Ip", "X-Forwarded-Port", "X-Forwarded-Server", "X-Forwarded-Ssl", "Via"} {
			header.Del(name)
		}
	}
	prior := in.Header.Values("X-Forwarded-For")
	switch clientIP, _, err := net.SplitHostPort(in.RemoteAddr); {
	case err != nil:
		header.Del("X-Forwarded-For")
	case p.trustedEdge && len(prior) > 0:
		header.Set("X-Forwarded-For", strings.Join(prior, ", ")+", "+clientIP)
	default:
		header.Set("X-Forwarded-For", clientIP)
	}
	header.Set("X-Forwarded-Host", in.Host)
	switch proto := in.Header.Get("X-Forwarded-Proto"); {
	case panelTerminated(in):
		header.Set("X-Forwarded-Proto", "https")
	case p.trustedEdge && proto != "":
		header.Set("X-Forwarded-Proto", proto)
	default:
		header.Set("X-Forwarded-Proto", "http")
	}
}

type proxyMode uint8

const (
	proxyModeHTTP proxyMode = iota
	proxyModeH2C
	proxyModeWebSocket
)

// Cache key for backend address and transport type
type proxyKey struct {
	addr string
	mode proxyMode
}

// Builds a direct HTTP/1.1 transport for WebSocket upgrades without HTTP_PROXY
func newDirectWebSocketTransport() *http.Transport {
	return &http.Transport{
		DialContext: (&net.Dialer{
			Timeout:   backendDialTimeout,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
}

func closeProxyTransport(proxy *httputil.ReverseProxy) {
	if t, ok := proxy.Transport.(*http.Transport); ok && t != nil {
		t.CloseIdleConnections()
	}
}

func closeProxyTransports(proxies []*httputil.ReverseProxy) {
	for _, proxy := range proxies {
		closeProxyTransport(proxy)
	}
}

// Routes HTTP requests on a listener socket by host
type httpLane struct {
	routesMap    map[string]*Route
	routesMutex  sync.RWMutex
	proxies      map[proxyKey]*httputil.ReverseProxy
	proxiesMutex sync.Mutex
	server       *http.Server
	serverMutex  sync.Mutex
	logger       *logger.Logger
	trustedEdge  bool
	stats        func(serverID string) *RouteStats
	observer     *EdgeObserver
}

// Creates an HTTP routing lane for one socket
func newHTTPLane(log *logger.Logger, trustedEdge bool, stats func(string) *RouteStats) *httpLane {
	return &httpLane{
		routesMap:   make(map[string]*Route),
		proxies:     make(map[proxyKey]*httputil.ReverseProxy),
		logger:      log,
		trustedEdge: trustedEdge,
		stats:       stats,
	}
}

// Tracks response bytes written to the client and hijacked upgrade traffic
type countingWriter struct {
	http.ResponseWriter
	st *RouteStats
}

func (w *countingWriter) Write(b []byte) (int, error) {
	n, err := w.ResponseWriter.Write(b)
	if n > 0 {
		w.st.BytesToClient.Add(int64(n))
	}
	return n, err
}

// Exposes underlying ResponseWriter for ResponseController flushing
func (w *countingWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// Wraps hijacked connections so upgraded protocol traffic is counted in RouteStats
func (w *countingWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, brw, err := http.NewResponseController(w.ResponseWriter).Hijack()
	if err != nil {
		return nil, nil, err
	}
	var pending []byte
	if brw != nil && brw.Reader != nil {
		if n := brw.Reader.Buffered(); n > 0 {
			pending = make([]byte, n)
			_, _ = io.ReadFull(brw.Reader, pending)
		}
	}
	return &countingConn{
		Conn:      conn,
		pending:   pending,
		toBackend: &w.st.BytesToBackend,
		toClient:  &w.st.BytesToClient,
	}, brw, nil
}

// Tracks bytes read from and written to a hijacked client connection
type countingConn struct {
	net.Conn
	pending   []byte
	toBackend *atomic.Int64
	toClient  *atomic.Int64
}

func (c *countingConn) Read(p []byte) (int, error) {
	if len(c.pending) > 0 {
		n := copy(p, c.pending)
		c.pending = c.pending[n:]
		c.toBackend.Add(int64(n))
		return n, nil
	}
	n, err := c.Conn.Read(p)
	if n > 0 {
		c.toBackend.Add(int64(n))
	}
	return n, err
}

func (c *countingConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	if n > 0 {
		c.toClient.Add(int64(n))
	}
	return n, err
}

// Propagates TCP half-close through the wrapped connection
func (c *countingConn) CloseWrite() error {
	return closeConnWrite(c.Conn)
}

// Tracks request body bytes sent to the backend
type countingReader struct {
	io.ReadCloser
	n *atomic.Int64
}

func (r *countingReader) Read(b []byte) (int, error) {
	n, err := r.ReadCloser.Read(b)
	r.n.Add(int64(n))
	return n, err
}

// Starts the HTTP server reading from the mux feed
func (p *httpLane) start(feed *connFeed) {
	p.serverMutex.Lock()
	defer p.serverMutex.Unlock()
	// Timeout slow headers without breaking long streams
	p.server = &http.Server{
		Handler:           p,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}
	// Enable cleartext HTTP/2 for agent streams
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)
	p.server.Protocols = protocols
	// Mark TLS terminated connections in request context
	p.server.ConnContext = func(ctx context.Context, c net.Conn) context.Context {
		if rc, ok := c.(*replayConn); ok && rc.secure {
			return context.WithValue(ctx, secureConnKey{}, true)
		}
		return ctx
	}
	go func(server *http.Server) {
		if err := server.Serve(feed); err != nil && err != http.ErrServerClosed && err != net.ErrClosed {
			p.logger.Error("HTTP lane error: %v", err)
		}
	}(p.server)
}

// Stops the HTTP server while letting hijacked connections drain
func (p *httpLane) stop() {
	p.serverMutex.Lock()
	if p.server != nil {
		p.server.Close()
		p.server = nil
	}
	p.serverMutex.Unlock()

	p.proxiesMutex.Lock()
	evicted := make([]*httputil.ReverseProxy, 0, len(p.proxies))
	for key, proxy := range p.proxies {
		evicted = append(evicted, proxy)
		delete(p.proxies, key)
	}
	p.proxiesMutex.Unlock()

	closeProxyTransports(evicted)
}

// Reports whether the request is an HTTP/1.1 WebSocket upgrade
func isWebSocketRequest(r *http.Request) bool {
	return httpguts.HeaderValuesContainsToken(r.Header["Connection"], "Upgrade") &&
		strings.EqualFold(strings.TrimSpace(r.Header.Get("Upgrade")), "websocket")
}

func proxyModeFor(route *Route, isWebSocket bool) proxyMode {
	switch {
	case isWebSocket:
		// HTTP/2 cleartext cannot negotiate HTTP/1.1 101 Switching Protocols upgrades,
		// and WebSocket upgrades dial backends directly instead of using HTTP_PROXY.
		return proxyModeWebSocket
	case route.OwnerKind == OwnerPanel:
		return proxyModeH2C
	default:
		return proxyModeHTTP
	}
}

// Resolves the matching route and cached reverse proxy atomically under routesMutex.
// Holding routesMutex.RLock across route lookup and proxy lookup/creation prevents a
// concurrent route removal and prune from running in between and leaving a removed
// backend's transport cached. Lock order is always routesMutex -> proxiesMutex.
func (p *httpLane) resolveProxy(hostname string, isWebSocket bool) (*Route, *httputil.ReverseProxy, bool) {
	p.routesMutex.RLock()
	defer p.routesMutex.RUnlock()

	// Fall back to the empty hostname catch-all route
	route, exists := p.routesMap[hostname]
	if !exists {
		route, exists = p.routesMap[""]
	}
	if !exists {
		return nil, nil, false
	}
	return route, p.proxyForLocked(route, proxyModeFor(route, isWebSocket)), true
}

// Routes incoming HTTP requests to matching backends
func (p *httpLane) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	hostname := normalizeWireHostname(r.Host)
	route, proxy, exists := p.resolveProxy(hostname, isWebSocketRequest(r))

	forwarded := r.Header.Get("X-Forwarded-For") != "" || r.Header.Get("X-Forwarded-Proto") != ""
	p.observer.noteHTTP(hostname, forwarded, exists, r.RemoteAddr)

	if !exists {
		p.logger.Debug("No route found for hostname: %s", hostname)
		http.Error(w, "404 page not found", http.StatusNotFound)
		return
	}

	st := p.stats(route.ServerID)
	st.TotalConns.Add(1)
	st.ActiveConns.Add(1)
	defer st.ActiveConns.Add(-1)

	r.Body = &countingReader{ReadCloser: r.Body, n: &st.BytesToBackend}
	proxy.ServeHTTP(&countingWriter{ResponseWriter: w, st: st}, r)
}

// Returns the cached reverse proxy for a backend.
// Caller must hold p.routesMutex (read or write lock).
func (p *httpLane) proxyForLocked(route *Route, mode proxyMode) *httputil.ReverseProxy {
	key := proxyKey{addr: route.BackendAddr(), mode: mode}

	p.proxiesMutex.Lock()
	defer p.proxiesMutex.Unlock()

	if proxy, ok := p.proxies[key]; ok {
		return proxy
	}

	target := &url.URL{Scheme: "http", Host: key.addr}
	proxy := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			// Set forwarding headers manually to preserve upstream scheme
			p.stampForwarded(pr.In, pr.Out.Header)
			pr.Out.Host = pr.In.Host
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			p.logger.Error("Proxy error for %s: %v", r.Host, err)
			http.Error(w, "Bad Gateway", http.StatusBadGateway)
		},
	}
	switch key.mode {
	case proxyModeH2C:
		// Use cleartext HTTP/2 transport for panel backend
		protocols := new(http.Protocols)
		protocols.SetUnencryptedHTTP2(true)
		proxy.Transport = &http.Transport{Protocols: protocols}
	case proxyModeWebSocket:
		// Dial backends directly for WebSocket upgrades without HTTP_PROXY
		proxy.Transport = newDirectWebSocketTransport()
	}
	p.proxies[key] = proxy
	return proxy
}

// Evicts cached reverse proxies unused by active routes and returns them so callers
// can close idle connections outside all locks.
// Caller must hold p.routesMutex.Lock. Lock order is always routesMutex -> proxiesMutex.
func (p *httpLane) pruneProxiesLocked() []*httputil.ReverseProxy {
	p.proxiesMutex.Lock()
	defer p.proxiesMutex.Unlock()

	if len(p.proxies) == 0 {
		return nil
	}

	live := make(map[proxyKey]bool, len(p.routesMap)*2)
	for _, route := range p.routesMap {
		addr := route.BackendAddr()
		live[proxyKey{addr: addr, mode: proxyModeWebSocket}] = true
		if route.OwnerKind == OwnerPanel {
			live[proxyKey{addr: addr, mode: proxyModeH2C}] = true
		} else {
			live[proxyKey{addr: addr, mode: proxyModeHTTP}] = true
		}
	}

	var evicted []*httputil.ReverseProxy
	for key, proxy := range p.proxies {
		if live[key] {
			continue
		}
		delete(p.proxies, key)
		evicted = append(evicted, proxy)
	}
	return evicted
}

// Replaces the HTTP route table and evicts unused cached proxies
func (p *httpLane) setRoutes(routes map[string]*Route) {
	p.routesMutex.Lock()
	p.routesMap = routes
	evicted := p.pruneProxiesLocked()
	p.routesMutex.Unlock()

	closeProxyTransports(evicted)
}

// Removes an HTTP route by hostname and evicts unused cached proxies
func (p *httpLane) remove(hostname string) {
	p.routesMutex.Lock()
	_, existed := p.routesMap[hostname]
	var evicted []*httputil.ReverseProxy
	if existed {
		delete(p.routesMap, hostname)
		evicted = p.pruneProxiesLocked()
	}
	p.routesMutex.Unlock()

	if existed {
		closeProxyTransports(evicted)
		p.logger.Info("HTTP lane removed route: hostname=%s", hostname)
	}
}

// Reports whether any HTTP routes are registered
func (p *httpLane) empty() bool {
	p.routesMutex.RLock()
	defer p.routesMutex.RUnlock()
	return len(p.routesMap) == 0
}

// Returns a copy of all current routes
func (p *httpLane) routes() []Route {
	p.routesMutex.RLock()
	defer p.routesMutex.RUnlock()

	out := make([]Route, 0, len(p.routesMap))
	for _, v := range p.routesMap {
		out = append(out, *v)
	}
	return out
}
