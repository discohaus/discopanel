package proxy

import (
	"context"
	"io"
	"net"
	"strconv"
	"time"

	"github.com/discohaus/discopanel/pkg/logger"
	v1 "github.com/discohaus/discopanel/pkg/proto/discopanel/v1"
)

// Maps a hostname to a backend server
type Route struct {
	ServerID    string
	Hostname    string
	BackendHost string
	BackendPort int

	// Protocol lane handled on the listener socket
	Protocol v1.ModuleProtocol

	// Resource kind owning this route for topology display
	OwnerKind string
	OwnerID   string
	PortName  string

	// Controls live relay, synthetic status, or wake behavior
	State v1.ProxyRouteState
	// Allows player login to start an offline server
	Wakeable bool
	// Sends a PROXY v2 header before the handshake
	ProxyProtocol bool
	// Keeps the client-sent hostname in the handshake
	PreserveHost bool
	// Synthetic MOTD shown when server is offline
	Motd string
	// Max player count shown in synthetic status responses
	MaxPlayers int
	// Favicon included in synthetic status responses
	Favicon string
	// Minecraft version string or empty if unknown
	McVersion string
	// Minecraft protocol number or zero if unknown
	McProtocol int32
}

// Returns backend host and port address
func (r *Route) BackendAddr() string {
	return net.JoinHostPort(r.BackendHost, strconv.Itoa(r.BackendPort))
}

// Cached status response for a sleeping server
type SleepingServer struct {
	Motd       string
	MaxPlayers int
}

// Interface for waking sleeping or stopped servers
type ServerGate interface {
	// Returns sleeping status data when the server is paused
	SleepingInfo(serverID string) (*SleepingServer, bool)
	// Resumes a paused server so a login can proceed
	WakeServer(ctx context.Context, serverID string) error
	// Starts a stopped server asynchronously on login
	StartServer(serverID string) error
}

// Configuration for a proxy listener socket
type Config struct {
	ListenAddr           string // Host and port to listen on
	Logger               *logger.Logger
	Gate                 ServerGate
	Certs                *certIndex    // Loaded TLS certificates for SNI termination
	TrustedEdge          bool          // Trust X-Forwarded headers from upstream proxies
	IngressProxyProtocol bool          // Parses PROXY protocol v1/v2 on incoming connections
	TrustedProxies       []string      // CIDR whitelist for PROXY protocol upstream addresses
	Intents              *IntentTable  // Shared player transfer intents across sockets
	Hub                  *HubRuntime   // Shared lobby runtime across listener sockets
	Observer             *EdgeObserver // Shared traffic observer for proxy diagnostics
}

const (
	// Timeout for reading initial client handshake
	handshakeTimeout = 10 * time.Second

	// Wait window to distinguish legacy pings from handshakes
	legacyPeekGrace = 250 * time.Millisecond

	// Timeout for dialing a backend server
	backendDialTimeout = 5 * time.Second

	// Grace period for draining half-closed relay connections
	halfCloseGrace = 60 * time.Second
)

// Relays TCP traffic bidirectionally with half-close draining
func relay(client, backend net.Conn) (toBackend, toClient int64) {
	done := make(chan struct{}, 2)
	pipe := func(dst, src net.Conn, count *int64) {
		n, _ := io.Copy(dst, src)
		*count = n
		closeWrite(dst)
		done <- struct{}{}
	}
	go pipe(backend, client, &toBackend)
	go pipe(client, backend, &toClient)

	<-done
	timer := time.AfterFunc(halfCloseGrace, func() {
		now := time.Now()
		client.SetDeadline(now)
		backend.SetDeadline(now)
	})
	<-done
	timer.Stop()
	return toBackend, toClient
}

// Accepts connections and dispatches each to a goroutine
func acceptLoop(ctx context.Context, listener net.Listener, log *logger.Logger, handle func(net.Conn)) {
	for {
		conn, err := listener.Accept()
		if err != nil {
			select {
			case <-ctx.Done():
				return
			default:
			}
			log.Error("Failed to accept connection: %v", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(100 * time.Millisecond):
			}
			continue
		}
		go handle(conn)
	}
}

// Half-closes the write side or fully closes as fallback
func closeWrite(conn net.Conn) {
	type closeWriter interface{ CloseWrite() error }
	if cw, ok := conn.(closeWriter); ok {
		cw.CloseWrite()
		return
	}
	conn.Close()
}

// Connects to a backend with timeout and keep-alive
func dialBackend(ctx context.Context, addr string) (net.Conn, error) {
	d := net.Dialer{Timeout: backendDialTimeout, KeepAlive: 30 * time.Second}
	return d.DialContext(ctx, "tcp", addr)
}

// Dials a backend with retries until the deadline
func dialBackendWithRetry(ctx context.Context, addr string, timeout time.Duration) (net.Conn, error) {
	deadline := time.Now().Add(timeout)
	var lastErr error
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return nil, lastErr
		}
		d := net.Dialer{Timeout: min(backendDialTimeout, remaining), KeepAlive: 30 * time.Second}
		conn, err := d.DialContext(ctx, "tcp", addr)
		if err == nil {
			return conn, nil
		}
		lastErr = err
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
}
