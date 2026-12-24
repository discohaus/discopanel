package proxy

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"strings"
	"sync/atomic"
	"time"

	"github.com/discohaus/discopanel/pkg/mcproto"
	"github.com/discohaus/discopanel/pkg/minecraft"
	v1 "github.com/discohaus/discopanel/pkg/proto/discopanel/v1"
	"github.com/discohaus/discopanel/pkg/protometa"
)

// Per-route connection and byte counters keyed by server ID
type RouteStats struct {
	ActiveConns    atomic.Int64
	TotalConns     atomic.Int64
	StatusPings    atomic.Int64
	Logins         atomic.Int64
	Wakes          atomic.Int64
	BytesToBackend atomic.Int64
	BytesToClient  atomic.Int64
	LastProtocol   atomic.Int32
}

// Relays connections and adds transferred bytes to counters
func (st *RouteStats) countRelay(client, backend net.Conn) {
	toBackend, toClient := relay(client, backend)
	st.BytesToBackend.Add(toBackend)
	st.BytesToClient.Add(toClient)
}

// Snapshots current route stats into a proto message
func (st *RouteStats) Snapshot() *v1.ProxyRoute {
	return &v1.ProxyRoute{
		ActiveConnections:   st.ActiveConns.Load(),
		TotalConnections:    st.TotalConns.Load(),
		StatusPings:         st.StatusPings.Load(),
		Logins:              st.Logins.Load(),
		Wakes:               st.Wakes.Load(),
		BytesToBackend:      st.BytesToBackend.Load(),
		BytesToClient:       st.BytesToClient.Load(),
		LastProtocolVersion: st.LastProtocol.Load(),
	}
}

// Gets or creates stats counters for a server ID
func (s *ListenerSocket) statsFor(serverID string) *RouteStats {
	s.statsMu.Lock()
	defer s.statsMu.Unlock()
	st, ok := s.stats[serverID]
	if !ok {
		st = &RouteStats{}
		s.stats[serverID] = st
	}
	return st
}

// Deletes stats entries matching the predicate
func (s *ListenerSocket) DropStats(match func(string) bool) {
	s.statsMu.Lock()
	for id := range s.stats {
		if match(id) {
			delete(s.stats, id)
		}
	}
	s.statsMu.Unlock()
}

// Snapshots stats for all routes on this socket
func (s *ListenerSocket) StatsSnapshots() map[string]*v1.ProxyRoute {
	s.statsMu.Lock()
	defer s.statsMu.Unlock()
	out := make(map[string]*v1.ProxyRoute, len(s.stats))
	for id, st := range s.stats {
		out[id] = st.Snapshot()
	}
	return out
}

// Normalizes incoming wire hostnames for route lookup
func normalizeWireHostname(hostname string) string {
	hostname, _ = mcproto.SplitHostMarkers(hostname)
	hostname, _, _ = strings.Cut(hostname, ":")
	return strings.ToLower(strings.TrimSuffix(hostname, "."))
}

// Inserts or updates a Minecraft route if changed
func (s *ListenerSocket) UpsertServerRoute(route Route) {
	route.Protocol = v1.ModuleProtocol_MODULE_PROTOCOL_MINECRAFT
	if route.State == v1.ProxyRouteState_PROXY_ROUTE_STATE_UNSPECIFIED {
		route.State = v1.ProxyRouteState_PROXY_ROUTE_STATE_ONLINE
	}
	route.Hostname = normalizeWireHostname(route.Hostname)

	s.routesMu.Lock()
	old, exists := s.mcRoutes[route.Hostname]
	changed := !exists || *old != route
	if changed {
		s.mcRoutes[route.Hostname] = &route
	}
	s.routesMu.Unlock()

	if changed {
		s.logger.Info("Route %s is %s (backend=%s:%d wakeable=%v)",
			route.Hostname, protometa.Name(route.State), route.BackendHost, route.BackendPort, route.Wakeable)
	}
}

// Removes a Minecraft route and its stats
func (s *ListenerSocket) removeMCRoute(hostname string) {
	hostname = normalizeWireHostname(hostname)

	s.routesMu.Lock()
	route, exists := s.mcRoutes[hostname]
	delete(s.mcRoutes, hostname)
	s.routesMu.Unlock()

	if !exists {
		return
	}

	s.statsMu.Lock()
	delete(s.stats, route.ServerID)
	s.statsMu.Unlock()

	s.logger.Info("Removed route: hostname=%s", hostname)
}

// Looks up the Minecraft route for a hostname
func (s *ListenerSocket) lookupMCRoute(hostname string) (Route, bool) {
	s.routesMu.RLock()
	defer s.routesMu.RUnlock()
	if route, exists := s.mcRoutes[hostname]; exists {
		return *route, true
	}
	// Fall back only to explicit catch-all route
	if route, exists := s.mcRoutes[""]; exists {
		return *route, true
	}
	return Route{}, false
}

// Routes a Minecraft connection after parsing its handshake
func (s *ListenerSocket) serveMinecraft(clientConn net.Conn, br *bufio.Reader, handshake *mcproto.HandshakePacket) {
	hostname := normalizeWireHostname(handshake.ServerAddress)
	route, ok := s.lookupMCRoute(hostname)
	s.observer.noteMC(hostname, ok, clientConn.RemoteAddr().String())
	if !ok {
		s.serveHubless(clientConn, br, handshake, hostname)
		return
	}
	// Pending lobby transfer intents override matched routes
	if handshake.NextState != mcproto.NextStateStatus {
		if target, ok := s.claimRoutedIntent(br, route); ok {
			login, err := mcproto.ReadLoginStart(br)
			if err != nil {
				s.logger.Debug("Bad login start from %s: %v", clientConn.RemoteAddr(), err)
				return
			}
			s.serveRoute(clientConn, br, handshake, hostname, target, login)
			return
		}
	}
	s.serveRoute(clientConn, br, handshake, hostname, route, nil)
}

// Peeks login username and resolves any pending transfer intent
func (s *ListenerSocket) claimRoutedIntent(br *bufio.Reader, route Route) (Route, bool) {
	if s.intents == nil {
		return Route{}, false
	}
	name, ok := mcproto.PeekLoginName(br)
	if !ok {
		return Route{}, false
	}
	targetID, ok := s.claimIntent(name)
	if !ok || targetID == route.ServerID {
		return Route{}, false
	}
	target, found := s.routeByServerID(targetID)
	if !found {
		s.logger.Debug("Intent target %s has no route, keeping %s", targetID, route.ServerID)
		return Route{}, false
	}
	return target, true
}

// Handles unmatched Minecraft hostnames via lobby or kick
func (s *ListenerSocket) serveHubless(clientConn net.Conn, br *bufio.Reader, handshake *mcproto.HandshakePacket, hostname string) {
	hubRT := s.hub
	if hubRT == nil || !hubRT.Enabled() {
		s.logger.Debug("No active route for hostname %q from %s", hostname, clientConn.RemoteAddr())
		if handshake.NextState == mcproto.NextStateStatus {
			s.serveSyntheticStatus(clientConn, br, handshake, statusUnknownHost(hostname, int(handshake.ProtocolVersion)))
			return
		}
		s.kick(clientConn, handshake, kickUnknownHost(hostname))
		return
	}
	if handshake.NextState == mcproto.NextStateStatus {
		s.serveSyntheticStatus(clientConn, br, handshake, hubRT.statusCard())
		return
	}
	login, err := mcproto.ReadLoginStart(br)
	if err != nil {
		s.logger.Debug("Bad login start from %s: %v", clientConn.RemoteAddr(), err)
		return
	}
	// Route player to claimed target server if present
	if targetID, ok := s.claimIntent(login.Name); ok {
		if target, found := s.routeByServerID(targetID); found {
			s.serveRoute(clientConn, br, handshake, hostname, target, login)
			return
		}
		s.logger.Debug("Intent target %s has no route, keeping hub", targetID)
	}
	if !hubRT.serve(s, clientConn, br, handshake, login, nil) {
		s.kick(clientConn, handshake, kickHubVersion(int32(handshake.ProtocolVersion)))
	}
}

// Holds login in the lobby while target server starts
func (s *ListenerSocket) holdInHub(clientConn net.Conn, br *bufio.Reader, handshake *mcproto.HandshakePacket, route Route, login *mcproto.LoginStart, fallback minecraft.Text) {
	hubRT := s.hub
	if hubRT == nil || !hubRT.Enabled() {
		s.kick(clientConn, handshake, fallback)
		return
	}
	if login == nil {
		ls, err := mcproto.ReadLoginStart(br)
		if err != nil {
			s.logger.Debug("Bad login start from %s: %v", clientConn.RemoteAddr(), err)
			return
		}
		login = ls
	}
	hold := hubRT.targetByID(route.ServerID)
	if hold == nil || !hubRT.serve(s, clientConn, br, handshake, login, hold) {
		s.kick(clientConn, handshake, fallback)
	}
}

// Wakes target server if needed and relays connection
func (s *ListenerSocket) serveRoute(clientConn net.Conn, br *bufio.Reader, handshake *mcproto.HandshakePacket, hostname string, route Route, login *mcproto.LoginStart) {
	stats := s.statsFor(route.ServerID)
	stats.TotalConns.Add(1)
	stats.LastProtocol.Store(int32(handshake.ProtocolVersion))
	if handshake.NextState == mcproto.NextStateStatus {
		stats.StatusPings.Add(1)
	} else {
		stats.Logins.Add(1)
	}

	// Reject transfer if client version mismatches target server
	if login != nil && route.McProtocol != 0 &&
		route.McProtocol != int32(handshake.ProtocolVersion) && route.McVersion != "" {
		s.kick(clientConn, handshake, kickVersionMismatch(route.McVersion))
		return
	}

	// Serve cached status for sleeping servers and wake logins
	if gate := s.getGate(); gate != nil {
		if info, sleeping := gate.SleepingInfo(route.ServerID); sleeping {
			if handshake.NextState == mcproto.NextStateStatus {
				s.serveSyntheticStatus(clientConn, br, handshake, statusSleeping(info.Motd, info.MaxPlayers, route.Favicon))
				return
			}
			s.logger.Info("Waking sleeping server %s for incoming login", route.ServerID)
			stats.Wakes.Add(1)
			wakeCtx, cancel := context.WithTimeout(s.ctx, 15*time.Second)
			err := gate.WakeServer(wakeCtx, route.ServerID)
			cancel()
			if err != nil {
				s.logger.Error("Failed to wake server %s: %v", route.ServerID, err)
				s.kick(clientConn, handshake, kickWakeFailed())
				return
			}
		}
	}

	// Handle offline and starting servers without dialing backend
	switch route.State {
	case v1.ProxyRouteState_PROXY_ROUTE_STATE_OFFLINE:
		if handshake.NextState == mcproto.NextStateStatus {
			s.serveSyntheticStatus(clientConn, br, handshake, statusOffline(route))
			return
		}
		if !route.Wakeable {
			s.kick(clientConn, handshake, kickOffline())
			return
		}
		gate := s.getGate()
		if gate == nil {
			s.kick(clientConn, handshake, kickOffline())
			return
		}
		s.logger.Info("Starting stopped server %s for incoming login", route.ServerID)
		stats.Wakes.Add(1)
		if err := gate.StartServer(route.ServerID); err != nil {
			s.logger.Error("Failed to start server %s for login: %v", route.ServerID, err)
			s.kick(clientConn, handshake, kickStartFailed())
			return
		}
		s.holdInHub(clientConn, br, handshake, route, login, kickStarted())
		return

	case v1.ProxyRouteState_PROXY_ROUTE_STATE_STARTING:
		if handshake.NextState == mcproto.NextStateStatus {
			s.serveSyntheticStatus(clientConn, br, handshake, statusStarting(route))
			return
		}
		// Route to lobby while container address is unavailable
		if route.BackendHost == "" {
			s.holdInHub(clientConn, br, handshake, route, login, kickStillStarting())
			return
		}
		// Retry dialing backend while server finishes booting
	}

	if route.BackendHost == "" {
		s.logger.Error("Route %s has no backend address", hostname)
		if handshake.NextState != mcproto.NextStateStatus {
			s.kick(clientConn, handshake, kickUnreachable())
		}
		return
	}

	backendAddr := route.BackendAddr()
	backendConn, err := dialBackendWithRetry(s.ctx, backendAddr, 10*time.Second)
	if err != nil {
		s.logger.Error("Failed to connect to backend %s for %s: %v", backendAddr, hostname, err)
		if handshake.NextState != mcproto.NextStateStatus {
			s.kick(clientConn, handshake, kickNotAccepting())
		}
		return
	}
	defer backendConn.Close()

	backendConn.SetWriteDeadline(time.Now().Add(handshakeTimeout))

	// Prepend PROXY protocol v2 header when enabled
	if route.ProxyProtocol {
		if err := WriteProxyV2Header(backendConn, clientConn.RemoteAddr(), clientConn.LocalAddr()); err != nil {
			s.logger.Error("Failed to write PROXY header to backend %s: %v", backendAddr, err)
			return
		}
	}

	rewriteHandshakeAddress(handshake, route.BackendPort, route.PreserveHost)

	if err := mcproto.WriteHandshakePacket(backendConn, handshake); err != nil {
		s.logger.Error("Failed to write handshake to backend %s: %v", backendAddr, err)
		return
	}

	// Replay already-read login start packet before buffered bytes
	if login != nil {
		if err := login.Replay(backendConn); err != nil {
			s.logger.Error("Failed to replay login start to backend %s: %v", backendAddr, err)
			return
		}
	}

	// Flush buffered client bytes before starting raw relay
	if buffered := br.Buffered(); buffered > 0 {
		pending, _ := br.Peek(buffered)
		if _, err := backendConn.Write(pending); err != nil {
			s.logger.Error("Failed to flush buffered client data to backend %s: %v", backendAddr, err)
			return
		}
		br.Discard(buffered)
	}

	// Clear deadlines and relay raw TCP traffic
	clientConn.SetDeadline(time.Time{})
	backendConn.SetDeadline(time.Time{})
	stats.ActiveConns.Add(1)
	stats.countRelay(clientConn, backendConn)
	stats.ActiveConns.Add(-1)
}

// Consumes a pending player transfer intent
func (s *ListenerSocket) claimIntent(player string) (string, bool) {
	if s.intents == nil {
		return "", false
	}
	return s.intents.Claim(player)
}

// Finds the Minecraft route for a server ID
func (s *ListenerSocket) routeByServerID(serverID string) (Route, bool) {
	s.routesMu.RLock()
	defer s.routesMu.RUnlock()
	for _, route := range s.mcRoutes {
		if route.ServerID == serverID {
			return *route, true
		}
	}
	return Route{}, false
}

// Rewrites handshake address for backend while keeping loader markers
func rewriteHandshakeAddress(handshake *mcproto.HandshakePacket, backendPort int, preserveHost bool) {
	if !preserveHost {
		_, markers := mcproto.SplitHostMarkers(handshake.ServerAddress)
		handshake.ServerAddress = "localhost" + markers
	}
	handshake.ServerPort = uint16(backendPort)
}

// Sends a disconnect packet to the Minecraft client
func (s *ListenerSocket) kick(conn net.Conn, handshake *mcproto.HandshakePacket, screen minecraft.Text) {
	conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	reason, err := json.Marshal(screen.Render(int(handshake.ProtocolVersion)))
	if err != nil {
		return
	}
	mcproto.WriteLoginDisconnectJSON(conn, reason)
}

// Serves synthetic status ping without waking backend
func (s *ListenerSocket) serveSyntheticStatus(conn net.Conn, r io.Reader, handshake *mcproto.HandshakePacket, card synthStatus) {
	conn.SetDeadline(time.Now().Add(handshakeTimeout))

	desc := card.desc
	if motd, ok := desc.(string); ok {
		desc = map[string]any{"text": motd}
	}
	sample := make([]map[string]any, 0, len(card.sample))
	for _, line := range card.sample {
		sample = append(sample, map[string]any{"name": line, "id": sampleUUID})
	}
	status := map[string]any{
		"version": map[string]any{
			// Echo client protocol version for server list compatibility
			"name":     card.version,
			"protocol": int(handshake.ProtocolVersion),
		},
		"players": map[string]any{
			"max":    card.maxPlayers,
			"online": card.online,
			"sample": sample,
		},
		"description": desc,
	}
	if card.favicon != "" {
		status["favicon"] = card.favicon
	}
	statusJSON, err := json.Marshal(status)
	if err != nil {
		return
	}

	for {
		// Read status request or ping packet
		length, err := mcproto.ReadVarInt(r)
		if err != nil || length < 1 || length > 1024 {
			return
		}
		data := make([]byte, length)
		if _, err := io.ReadFull(r, data); err != nil {
			return
		}
		reader := bytes.NewReader(data)
		packetID, err := mcproto.ReadVarInt(reader)
		if err != nil {
			return
		}

		switch packetID {
		case 0x00: // Status request
			var payload bytes.Buffer
			mcproto.WriteVarInt(&payload, 0x00)
			mcproto.WriteVarInt(&payload, mcproto.VarInt(len(statusJSON)))
			payload.Write(statusJSON)
			if err := mcproto.WriteFramed(conn, payload.Bytes()); err != nil {
				return
			}
		case 0x01: // Ping echo
			var payload bytes.Buffer
			mcproto.WriteVarInt(&payload, 0x01)
			pingData := make([]byte, 8)
			if _, err := io.ReadFull(reader, pingData); err != nil {
				return
			}
			payload.Write(pingData)
			mcproto.WriteFramed(conn, payload.Bytes())
			return
		default:
			return
		}
	}
}

// Responds to pre-1.7 legacy Minecraft server list pings
func (s *ListenerSocket) serveLegacyPing(conn net.Conn, raw []byte) {
	conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	motd, version, maxPlayers := s.legacyStatus(raw)
	mcproto.WriteLegacyKick(conn, len(raw) > 1, motd, version, maxPlayers)
}

// Extracts MOTD and player count for legacy pings
func (s *ListenerSocket) legacyStatus(raw []byte) (string, string, int) {
	route, ok := s.legacyPingRoute(raw)
	if !ok {
		return "powered by §fdisco§apanel", "discopanel", 0
	}

	stats := s.statsFor(route.ServerID)
	stats.TotalConns.Add(1)
	stats.StatusPings.Add(1)

	if gate := s.getGate(); gate != nil {
		if info, sleeping := gate.SleepingInfo(route.ServerID); sleeping {
			return info.Motd, "sleeping", info.MaxPlayers
		}
	}

	motd := route.Motd
	if motd == "" {
		motd = route.Hostname
	}
	version := "online"
	switch route.State {
	case v1.ProxyRouteState_PROXY_ROUTE_STATE_STARTING:
		version = "starting"
	case v1.ProxyRouteState_PROXY_ROUTE_STATE_OFFLINE:
		version = "offline"
	}
	return motd, version, route.MaxPlayers
}

// Looks up route targeted by a legacy ping
func (s *ListenerSocket) legacyPingRoute(raw []byte) (Route, bool) {
	if hostname, ok := mcproto.LegacyPingHostname(raw); ok {
		return s.lookupMCRoute(normalizeWireHostname(hostname))
	}

	// Fall back to catch-all for pings without hostname
	return s.lookupMCRoute("")
}
