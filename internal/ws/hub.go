package ws

import (
	"context"
	"net/http"
	"net/url"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/discohaus/discopanel/internal/auth"
	"github.com/discohaus/discopanel/internal/command"
	storage "github.com/discohaus/discopanel/internal/db"
	"github.com/discohaus/discopanel/internal/docker"
	"github.com/discohaus/discopanel/internal/metrics"
	"github.com/discohaus/discopanel/internal/rbac"
	"github.com/discohaus/discopanel/pkg/logger"
	optionsv1 "github.com/discohaus/discopanel/pkg/proto/discopanel/options/v1"
	v1 "github.com/discohaus/discopanel/pkg/proto/discopanel/v1"
	"github.com/gorilla/websocket"
	"google.golang.org/protobuf/proto"
)

const (
	// Max duration for writing a WebSocket frame
	writeWait = 10 * time.Second

	// Max wait for next pong frame
	pongWait = 60 * time.Second

	// Ping interval, must stay below pongWait
	pingPeriod = (pongWait * 9) / 10

	// Max incoming WebSocket message size
	maxMessageSize = 512 * 1024

	// Interval for pushing live metrics updates
	metricsPushInterval = 5 * time.Second
)

// Manages active WebSocket connections and subscriptions
type Hub struct {
	logStreamer *logger.LogStreamer
	authManager *auth.Manager
	enforcer    *rbac.Enforcer
	store       *storage.Store
	docker      *docker.Client
	log         *logger.Logger
	sender      *command.Sender
	metrics     *metrics.Collector
	rec         *metrics.Recorder
	completion  *command.Completion

	upgrader websocket.Upgrader

	clients   map[*Client]bool
	clientsMu sync.RWMutex

	register   chan *Client
	unregister chan *Client
}

// Represents one connected WebSocket client
type Client struct {
	hub  *Hub
	conn *websocket.Conn
	send chan []byte
	done chan struct{}

	// Auth state guarded by authMu across pumps
	authMu        sync.RWMutex
	user          *v1.User
	authenticated bool
	authMode      authMode
	token         string

	// Log subscription channels keyed by server ID
	subscriptions   map[string]chan *v1.LogEntry
	subscriptionsMu sync.RWMutex

	// Subscribed server IDs for metrics updates
	metricsSubs map[string]bool

	// Latest-wins cancellation for async WebSocket completion requests
	completionMu sync.Mutex
	completions  map[uint32]*pendingCompletion
}

func NewHub(logStreamer *logger.LogStreamer, authManager *auth.Manager, enforcer *rbac.Enforcer, store *storage.Store, docker *docker.Client, sender *command.Sender, metricsCollector *metrics.Collector, rec *metrics.Recorder, log *logger.Logger, completion *command.Completion) *Hub {
	return &Hub{
		logStreamer: logStreamer,
		authManager: authManager,
		enforcer:    enforcer,
		store:       store,
		docker:      docker,
		log:         log,
		sender:      sender,
		metrics:     metricsCollector,
		rec:         rec,
		completion:  completion,
		upgrader: websocket.Upgrader{
			// Enforce same-origin for browsers while allowing non-browser clients
			CheckOrigin: func(r *http.Request) bool {
				origin := r.Header.Get("Origin")
				if origin == "" {
					return true
				}
				u, err := url.Parse(origin)
				if err != nil {
					return false
				}
				return strings.EqualFold(u.Host, r.Host)
			},
		},
		clients:    make(map[*Client]bool),
		register:   make(chan *Client),
		unregister: make(chan *Client),
	}
}

// Runs main hub registration and metrics loop
func (h *Hub) Run() {
	ticker := time.NewTicker(metricsPushInterval)
	defer ticker.Stop()

	for {
		select {
		case client := <-h.register:
			h.clientsMu.Lock()
			h.clients[client] = true
			h.clientsMu.Unlock()
			h.log.Debug("WebSocket client connected")

		case client := <-h.unregister:
			h.clientsMu.Lock()
			delete(h.clients, client)
			h.clientsMu.Unlock()
			h.log.Debug("WebSocket client disconnected")

		case <-ticker.C:
			h.pushMetrics()
		}
	}
}

// Broadcasts current live metrics to subscribed clients
func (h *Hub) pushMetrics() {
	if h.metrics == nil {
		return
	}
	h.clientsMu.RLock()
	clients := make([]*Client, 0, len(h.clients))
	for c := range h.clients {
		clients = append(clients, c)
	}
	h.clientsMu.RUnlock()

	encoded := make(map[string][]byte)
	for _, c := range clients {
		for _, serverID := range c.metricsSubscriptions() {
			data, seen := encoded[serverID]
			if !seen {
				data = h.encodeMetrics(serverID)
				encoded[serverID] = data
			}
			if data != nil {
				c.sendRaw(data)
			}
		}
	}
}

// Encodes current live metrics sample for a running server
func (h *Hub) encodeMetrics(serverID string) []byte {
	if !h.metrics.ServerAlive(serverID) {
		return nil
	}
	m := h.metrics.GetMetrics(serverID)
	if m == nil {
		return nil
	}
	msg := &v1.WebSocketServerMessage{
		Type: v1.WSMessageType_WS_MESSAGE_TYPE_METRICS,
		Payload: &v1.WebSocketServerMessage_Metrics{Metrics: &v1.MetricsMessage{
			ServerId: serverID,
			Sample:   m.Sample(serverID),
		}},
	}
	data, err := proto.Marshal(msg)
	if err != nil {
		h.log.Error("Failed to marshal metrics message: %v", err)
		return nil
	}
	return data
}

// Upgrades HTTP request to a WebSocket client
func (h *Hub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	conn, err := h.upgrader.Upgrade(w, r, nil)
	if err != nil {
		h.log.Error("WebSocket upgrade failed: %v", err)
		return
	}

	client := &Client{
		hub:           h,
		conn:          conn,
		send:          make(chan []byte, 256),
		done:          make(chan struct{}),
		subscriptions: make(map[string]chan *v1.LogEntry),
		metricsSubs:   make(map[string]bool),
	}

	h.register <- client

	go client.writePump()
	go client.readPump()
}

// Reads incoming messages until connection closes
func (c *Client) readPump() {
	defer func() {
		if r := recover(); r != nil {
			if c.hub != nil && c.hub.log != nil {
				c.hub.log.Error("WebSocket readPump panic: %v\n%s", r, debug.Stack())
			}
		}
		c.cleanup()
		if c.hub != nil {
			c.hub.unregister <- c
		}
		if c.conn != nil {
			c.conn.Close()
		}
	}()

	c.conn.SetReadLimit(maxMessageSize)
	c.conn.SetReadDeadline(time.Now().Add(pongWait))
	c.conn.SetPongHandler(func(string) error {
		c.conn.SetReadDeadline(time.Now().Add(pongWait))
		return nil
	})

	for {
		_, message, err := c.conn.ReadMessage()
		if err != nil {
			if websocket.IsUnexpectedCloseError(err, websocket.CloseGoingAway, websocket.CloseAbnormalClosure) {
				c.hub.log.Error("WebSocket read error: %v", err)
			}
			break
		}

		c.handleMessage(message)
	}
}

// Writes outbound frames and periodic keepalive pings
func (c *Client) writePump() {
	ticker := time.NewTicker(pingPeriod)
	defer func() {
		if r := recover(); r != nil {
			if c.hub != nil && c.hub.log != nil {
				c.hub.log.Error("WebSocket writePump panic: %v\n%s", r, debug.Stack())
			}
		}
		ticker.Stop()
		if c.conn != nil {
			c.conn.Close()
		}
	}()

	for {
		select {
		case <-c.done:
			c.conn.SetWriteDeadline(time.Now().Add(writeWait))
			c.conn.WriteMessage(websocket.CloseMessage, []byte{})
			return

		case message := <-c.send:
			c.conn.SetWriteDeadline(time.Now().Add(writeWait))
			if err := c.conn.WriteMessage(websocket.BinaryMessage, message); err != nil {
				return
			}

		case <-ticker.C:
			// Send ping before revalidating auth to avoid timeouts
			c.conn.SetWriteDeadline(time.Now().Add(writeWait))
			if err := c.conn.WriteMessage(websocket.PingMessage, nil); err != nil {
				return
			}
			if !c.revalidate() {
				// Notify client of session expiry before closing
				if data, err := proto.Marshal(authFailMessage("session expired")); err == nil {
					c.conn.SetWriteDeadline(time.Now().Add(writeWait))
					c.conn.WriteMessage(websocket.BinaryMessage, data)
				}
				return
			}
		}
	}
}

// Decodes and dispatches incoming client protobuf messages
func (c *Client) handleMessage(data []byte) {
	msg := &v1.WebSocketClientMessage{}
	if err := proto.Unmarshal(data, msg); err != nil {
		c.hub.log.Error("Failed to unmarshal WebSocket message: %v", err)
		c.sendError("invalid message format")
		return
	}

	switch msg.Type {
	case v1.WSMessageType_WS_MESSAGE_TYPE_AUTH:
		c.handleAuth(msg.GetAuth())
	case v1.WSMessageType_WS_MESSAGE_TYPE_SUBSCRIBE:
		c.handleSubscribe(msg.GetSubscribe())
	case v1.WSMessageType_WS_MESSAGE_TYPE_UNSUBSCRIBE:
		c.handleUnsubscribe(msg.GetUnsubscribe())
	case v1.WSMessageType_WS_MESSAGE_TYPE_COMMAND:
		c.handleCommand(msg.GetCommand())
	case v1.WSMessageType_WS_MESSAGE_TYPE_COMMAND_COMPLETIONS:
		c.handleCommandCompletions(msg.GetCommandCompletions())
	case v1.WSMessageType_WS_MESSAGE_TYPE_PING:
		c.sendPong()
	default:
		c.sendError("unknown message type")
	}
}

// Authenticates client via session, API token, or anonymous access
func (c *Client) handleAuth(msg *v1.AuthMessage) {
	if msg == nil {
		c.sendAuthFail("missing auth message")
		return
	}

	// Grant system admin access when auth is disabled
	if !c.hub.authManager.IsAnyAuthEnabled() {
		c.setIdentity(c.hub.authManager.SystemUser(), authModeSystem, "")
		c.sendAuthOk()
		return
	}

	ctx := context.Background()

	if msg.Token != "" {
		var user *v1.User
		var err error
		if strings.HasPrefix(msg.Token, "dp_") {
			user, err = c.hub.authManager.ValidateApiToken(ctx, msg.Token)
		} else {
			user, err = c.hub.authManager.ValidateSession(ctx, msg.Token)
		}
		if err != nil {
			// Reject invalid tokens instead of falling back to anonymous
			c.sendAuthFail("invalid token")
			return
		}
		c.setIdentity(user, authModeToken, msg.Token)
		c.sendAuthOk()
	} else if c.hub.authManager.IsAnonymousAccessEnabled() {
		c.setIdentity(c.hub.authManager.AnonymousUser(), authModeAnonymous, "")
		c.sendAuthOk()
	} else {
		c.sendAuthFail("authentication required")
	}
}

// Subscribes client to server logs or live metrics
func (c *Client) handleSubscribe(msg *v1.SubscribeMessage) {
	user, authenticated := c.identity()
	if !authenticated || user == nil {
		c.sendError("not authenticated")
		return
	}

	if msg == nil || msg.ServerId == "" {
		c.sendError("missing server_id")
		return
	}

	allowed, err := c.hub.enforcer.Enforce(user.Roles, optionsv1.ResourceType_RESOURCE_TYPE_SERVERS, optionsv1.ActionType_ACTION_TYPE_READ, msg.ServerId)
	if err != nil || !allowed {
		c.sendError("permission denied")
		return
	}

	ctx := context.Background()
	server, err := c.hub.store.GetServer(ctx, msg.ServerId)
	if err != nil {
		c.sendError("server not found")
		return
	}

	// Handle metrics subscription without attaching log streams
	if msg.Metrics {
		c.subscriptionsMu.Lock()
		c.metricsSubs[msg.ServerId] = true
		c.subscriptionsMu.Unlock()
		if data := c.hub.encodeMetrics(msg.ServerId); data != nil {
			c.sendRaw(data)
		}
		c.sendSubscribed(msg.ServerId)
		return
	}

	tail := int(msg.Tail)
	if tail <= 0 {
		tail = 500
	}

	// Subscribe once per server ID for this connection
	c.subscriptionsMu.Lock()
	if _, exists := c.subscriptions[msg.ServerId]; !exists {
		ch := c.hub.logStreamer.Subscribe(msg.ServerId)
		c.subscriptions[msg.ServerId] = ch
		go c.forwardLogs(msg.ServerId, ch)
	}
	c.subscriptionsMu.Unlock()

	// Start container log stream if not already active
	if server.ContainerId != "" {
		if err := c.hub.logStreamer.StartStreaming(msg.ServerId, server.ContainerId); err != nil {
			c.hub.log.Warn("Failed to start log streaming for server %s: %v", msg.ServerId, err)
		}
	}

	logs := c.hub.logStreamer.GetLogs(msg.ServerId, tail)
	c.sendLogs(msg.ServerId, logs)

	c.sendSubscribed(msg.ServerId)
}

// Forwards streamed log entries to client
func (c *Client) forwardLogs(serverId string, ch chan *v1.LogEntry) {
	for entry := range ch {
		c.sendLog(serverId, entry)
	}
}

// Unsubscribes from server logs or metrics
func (c *Client) handleUnsubscribe(msg *v1.UnsubscribeMessage) {
	if msg == nil || msg.ServerId == "" {
		c.sendError("missing server_id")
		return
	}

	c.subscriptionsMu.Lock()
	if msg.Metrics {
		delete(c.metricsSubs, msg.ServerId)
	} else if ch, exists := c.subscriptions[msg.ServerId]; exists {
		delete(c.subscriptions, msg.ServerId)
		c.hub.logStreamer.Unsubscribe(msg.ServerId, ch)
	}
	c.subscriptionsMu.Unlock()

	c.sendUnsubscribed(msg.ServerId)
}

// Returns server IDs subscribed to live metrics
func (c *Client) metricsSubscriptions() []string {
	c.subscriptionsMu.RLock()
	defer c.subscriptionsMu.RUnlock()
	ids := make([]string, 0, len(c.metricsSubs))
	for id := range c.metricsSubs {
		ids = append(ids, id)
	}
	return ids
}

// Runs a console command on a target server
func (c *Client) handleCommand(msg *v1.CommandMessage) {
	user, authenticated := c.identity()
	if !authenticated || user == nil {
		c.sendError("not authenticated")
		return
	}

	if msg == nil || msg.ServerId == "" || msg.Command == "" {
		c.sendError("missing server_id or command")
		return
	}

	silent := false
	if msg.Silent != nil {
		silent = *msg.Silent
	}

	allowed, err := c.hub.enforcer.Enforce(user.Roles, optionsv1.ResourceType_RESOURCE_TYPE_SERVERS, optionsv1.ActionType_ACTION_TYPE_COMMAND, msg.ServerId)
	if err != nil || !allowed {
		c.sendCommandResult(msg.ServerId, false, "", "permission denied")
		return
	}

	ctx := metrics.WithTrace(context.Background())
	if user.Username != "" {
		ctx = metrics.WithSource(ctx, user.Username)
	}

	output, err := c.hub.sender.Run(ctx, msg.ServerId, msg.Command, silent)
	if err != nil {
		c.sendCommandResult(msg.ServerId, false, "", err.Error())
		return
	}

	c.sendCommandResult(msg.ServerId, true, output, "")
}

// Fetches command autocomplete suggestions asynchronously so readPump never blocks
func (c *Client) handleCommandCompletions(msg *v1.CommandCompletionsMessage) {
	user, authenticated := c.identity()
	if !authenticated || user == nil {
		c.sendError("not authenticated")
		return
	}

	if msg == nil || msg.ServerId == "" {
		c.sendError("missing server_id")
		return
	}

	allowed, err := c.hub.enforcer.Enforce(user.Roles, optionsv1.ResourceType_RESOURCE_TYPE_SERVERS, optionsv1.ActionType_ACTION_TYPE_COMMAND, msg.ServerId)
	if err != nil || !allowed || c.hub.completion == nil {
		c.sendCommandCompletionsResult(msg, nil)
		return
	}

	ctx, pending := c.beginCompletion(msg.ConsoleId)
	if pending == nil {
		c.sendCommandCompletionsResult(msg, nil)
		return
	}
	go func() {
		defer pending.cancel()
		result, err := c.hub.completion.GetCompletion(ctx, msg.ServerId, msg.Command, msg.Cursor)
		c.completionMu.Lock()
		current := c.completions[msg.ConsoleId] == pending
		if current {
			delete(c.completions, msg.ConsoleId)
		}
		c.completionMu.Unlock()
		if !current {
			return
		}
		if err != nil {
			c.hub.log.Warn("Failed to get WS completions for server %s: %v", msg.ServerId, err)
		}
		c.sendCommandCompletionsResult(msg, result)
	}()
}

type pendingCompletion struct{ cancel context.CancelFunc }

// Console zero preserves latest-wins behavior for legacy clients.
func (c *Client) beginCompletion(consoleID uint32) (context.Context, *pendingCompletion) {
	c.completionMu.Lock()
	defer c.completionMu.Unlock()
	if c.completions == nil {
		c.completions = make(map[uint32]*pendingCompletion)
	}
	if previous := c.completions[consoleID]; previous != nil {
		previous.cancel()
	} else if len(c.completions) >= 16 {
		return nil, nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	pending := &pendingCompletion{cancel: cancel}
	c.completions[consoleID] = pending
	return ctx, pending
}

func (c *Client) sendCommandCompletionsResult(msg *v1.CommandCompletionsMessage, result *command.CompletionResult) {
	res := &v1.CommandCompletionsResultMessage{
		ServerId:  msg.ServerId,
		Command:   msg.Command,
		Cursor:    msg.Cursor,
		RequestId: msg.RequestId,
		Status:    v1.CommandCompletionStatus_COMMAND_COMPLETION_STATUS_UNAVAILABLE,
	}
	if result != nil {
		res.Status = result.Status
		res.Tokens = result.Tokens
		res.ReplaceStart = result.ReplaceStart
		res.ReplaceEnd = result.ReplaceEnd
		res.UsageHints = result.UsageHints
	}
	c.sendMessage(&v1.WebSocketServerMessage{
		Type: v1.WSMessageType_WS_MESSAGE_TYPE_COMMAND_COMPLETIONS_RESULT,
		Payload: &v1.WebSocketServerMessage_CommandCompletionsResult{
			CommandCompletionsResult: res,
		},
	})
}

// Cleans up subscriptions and signals write pump on disconnect
func (c *Client) cleanup() {
	c.completionMu.Lock()
	for _, pending := range c.completions {
		pending.cancel()
	}
	clear(c.completions)
	c.completionMu.Unlock()

	c.subscriptionsMu.Lock()
	defer c.subscriptionsMu.Unlock()

	close(c.done)
	for serverId, ch := range c.subscriptions {
		c.hub.logStreamer.Unsubscribe(serverId, ch)
	}
	c.subscriptions = make(map[string]chan *v1.LogEntry)
	c.metricsSubs = make(map[string]bool)
}

// Queues encoded message, dropping if buffer is full
func (c *Client) sendRaw(data []byte) {
	select {
	case <-c.done:
	case c.send <- data:
	default:
	}
}

// Marshals and queues a server message
func (c *Client) sendMessage(msg *v1.WebSocketServerMessage) {
	data, err := proto.Marshal(msg)
	if err != nil {
		c.hub.log.Error("Failed to marshal WebSocket message: %v", err)
		return
	}

	c.sendRaw(data)
}

func (c *Client) sendAuthOk() {
	userId := ""
	username := ""
	if user, _ := c.identity(); user != nil {
		userId = user.Id
		username = user.Username
	}
	c.sendMessage(&v1.WebSocketServerMessage{
		Type: v1.WSMessageType_WS_MESSAGE_TYPE_AUTH_OK,
		Payload: &v1.WebSocketServerMessage_AuthOk{
			AuthOk: &v1.AuthOkMessage{
				UserId:   userId,
				Username: username,
			},
		},
	})
}

func (c *Client) sendAuthFail(errMsg string) {
	c.sendMessage(authFailMessage(errMsg))
}

func authFailMessage(errMsg string) *v1.WebSocketServerMessage {
	return &v1.WebSocketServerMessage{
		Type: v1.WSMessageType_WS_MESSAGE_TYPE_AUTH_FAIL,
		Payload: &v1.WebSocketServerMessage_AuthFail{
			AuthFail: &v1.AuthFailMessage{
				Error: errMsg,
			},
		},
	}
}

func (c *Client) sendSubscribed(serverId string) {
	c.sendMessage(&v1.WebSocketServerMessage{
		Type: v1.WSMessageType_WS_MESSAGE_TYPE_SUBSCRIBED,
		Payload: &v1.WebSocketServerMessage_Subscribed{
			Subscribed: &v1.SubscribedMessage{
				ServerId: serverId,
			},
		},
	})
}

func (c *Client) sendUnsubscribed(serverId string) {
	c.sendMessage(&v1.WebSocketServerMessage{
		Type: v1.WSMessageType_WS_MESSAGE_TYPE_UNSUBSCRIBED,
		Payload: &v1.WebSocketServerMessage_Unsubscribed{
			Unsubscribed: &v1.UnsubscribedMessage{
				ServerId: serverId,
			},
		},
	})
}

func (c *Client) sendLogs(serverId string, logs []*v1.LogEntry) {
	c.sendMessage(&v1.WebSocketServerMessage{
		Type: v1.WSMessageType_WS_MESSAGE_TYPE_LOGS,
		Payload: &v1.WebSocketServerMessage_Logs{
			Logs: &v1.LogsMessage{
				ServerId: serverId,
				Logs:     logs,
			},
		},
	})
}

func (c *Client) sendLog(serverId string, log *v1.LogEntry) {
	c.sendMessage(&v1.WebSocketServerMessage{
		Type: v1.WSMessageType_WS_MESSAGE_TYPE_LOG,
		Payload: &v1.WebSocketServerMessage_Log{
			Log: &v1.LogMessage{
				ServerId: serverId,
				Log:      log,
			},
		},
	})
}

func (c *Client) sendCommandResult(serverId string, success bool, output, errMsg string) {
	c.sendMessage(&v1.WebSocketServerMessage{
		Type: v1.WSMessageType_WS_MESSAGE_TYPE_COMMAND_RESULT,
		Payload: &v1.WebSocketServerMessage_CommandResult{
			CommandResult: &v1.CommandResultMessage{
				ServerId: serverId,
				Success:  success,
				Output:   output,
				Error:    errMsg,
			},
		},
	})
}

func (c *Client) sendError(errMsg string) {
	c.sendMessage(&v1.WebSocketServerMessage{
		Type: v1.WSMessageType_WS_MESSAGE_TYPE_ERROR,
		Payload: &v1.WebSocketServerMessage_Error{
			Error: &v1.ErrorMessage{
				Error: errMsg,
			},
		},
	})
}

func (c *Client) sendPong() {
	c.sendMessage(&v1.WebSocketServerMessage{
		Type: v1.WSMessageType_WS_MESSAGE_TYPE_PONG,
	})
}
