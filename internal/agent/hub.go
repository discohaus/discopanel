package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/discohaus/discopanel/internal/metrics"
	"github.com/discohaus/discopanel/pkg/events"
	"github.com/discohaus/discopanel/pkg/logger"
	agentv1 "github.com/discohaus/discopanel/pkg/proto/discopanel/agent/v1"
	v1 "github.com/discohaus/discopanel/pkg/proto/discopanel/v1"
	"github.com/discohaus/discopanel/pkg/runtimespec"
)

// Callback that writes agent messages to server console
type ConsoleSink func(serverID string, message string)

// Tracks live agent sessions, routes telemetry to metrics, and dispatches panel requests
type Hub struct {
	collector *metrics.Collector
	bus       *events.Bus
	rec       *metrics.Recorder
	log       *logger.Logger

	mu       sync.Mutex
	sessions map[string]*Session
	sink     ConsoleSink
}

func NewHub(collector *metrics.Collector, bus *events.Bus, rec *metrics.Recorder, log *logger.Logger) *Hub {
	return &Hub{
		collector: collector,
		bus:       bus,
		rec:       rec,
		log:       log,
		sessions:  make(map[string]*Session),
	}
}

// Sets console sink for agent lifecycle messages
func (h *Hub) SetConsoleSink(sink ConsoleSink) {
	h.mu.Lock()
	h.sink = sink
	h.mu.Unlock()
}

func (h *Hub) console(serverID, format string, args ...any) {
	h.mu.Lock()
	sink := h.sink
	h.mu.Unlock()
	if sink != nil {
		sink(serverID, fmt.Sprintf(format, args...))
	}
}

// Registers a live session and closes any previous one
func (h *Hub) Attach(serverID, dataPath string, hello *agentv1.Hello, cancel context.CancelFunc) *Session {
	sess := newSession(serverID, dataPath, hello.GetCapabilities(), cancel)
	h.mu.Lock()
	old := h.sessions[serverID]
	h.sessions[serverID] = sess
	h.mu.Unlock()
	if old != nil {
		old.close()
	}
	if h.collector != nil {
		// Load saved exit timestamp to ignore replayed exits
		if stamp := readExitAck(dataPath); !stamp.IsZero() {
			h.collector.SeedExitFloor(serverID, stamp)
		}
		h.collector.SetAgentConnected(serverID, true)
		h.collector.ApplyAgentHello(serverID, hello)
	}
	if h.log != nil {
		h.log.Info("agent: session attached for server %s (runtime %s, %s MC %s)",
			serverID, hello.GetVersion(), hello.GetLoader(), hello.GetMcVersion())
	}
	return sess
}

// Unregisters session unless already replaced by a newer one
func (h *Hub) Detach(serverID string, sess *Session) {
	h.mu.Lock()
	current := h.sessions[serverID] == sess
	if current {
		delete(h.sessions, serverID)
	}
	h.mu.Unlock()
	sess.close()
	if current {
		if h.collector != nil {
			h.collector.SetAgentConnected(serverID, false)
		}
		if h.log != nil {
			h.log.Info("agent: session detached for server %s", serverID)
		}
	}
}

// Reports whether an agent session is connected
func (h *Hub) Connected(serverID string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.sessions[serverID] != nil
}

// Reports whether the active session advertised command completion support
func (h *Hub) SupportsCommandCompletion(serverID string) bool {
	h.mu.Lock()
	sess := h.sessions[serverID]
	h.mu.Unlock()
	return sess != nil && sess.SupportsCommandCompletion()
}

func (h *Hub) session(serverID string) *Session {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.sessions[serverID]
}

func (h *Hub) sendToAgent(ctx context.Context, serverID string, msg *agentv1.PanelMessage) error {
	sess := h.session(serverID)
	if sess == nil {
		return fmt.Errorf("%w: server %s", ErrNoSession, serverID)
	}
	return sess.send(ctx, msg)
}

// Sends a console command to server stdin via agent
func (h *Hub) SendConsole(ctx context.Context, serverID, command string) error {
	return h.sendToAgent(ctx, serverID, &agentv1.PanelMessage{Payload: &agentv1.PanelMessage_ConsoleCommand{
		ConsoleCommand: &agentv1.ConsoleCommand{Command: command},
	}})
}

// Sends an in-game chat message via agent
func (h *Hub) SendChat(ctx context.Context, serverID, sender, message string) error {
	return h.sendToAgent(ctx, serverID, &agentv1.PanelMessage{Payload: &agentv1.PanelMessage_ChatMessage{
		ChatMessage: &agentv1.ChatMessage{Sender: sender, Message: message},
	}})
}

// Requests command suggestions from the active agent session and waits for its response
func (h *Hub) RequestCommandCompletion(ctx context.Context, serverID, command string, cursor *int32) (*agentv1.CommandCompletionResponse, error) {
	sess := h.session(serverID)
	if sess == nil {
		return nil, fmt.Errorf("%w: server %s", ErrNoSession, serverID)
	}
	return sess.requestCommandCompletion(ctx, command, cursor)
}

// Acknowledges exit report so runtime stops replaying it
func (h *Hub) ackExit(ctx context.Context, sess *Session, exitedAtUnixMs int64) {
	if sess == nil {
		return
	}
	err := sess.send(ctx, &agentv1.PanelMessage{Payload: &agentv1.PanelMessage_ExitAck{
		ExitAck: &agentv1.ExitAck{ExitedAtUnixMs: exitedAtUnixMs},
	}})
	if err != nil && h.log != nil {
		h.log.Debug("agent: exit ack for server %s not sent: %v", sess.ServerID, err)
	}
}

// Dispatches one agent message received on sess to collector, event bus, or session requests
func (h *Hub) HandleMessage(ctx context.Context, serverID string, sess *Session, msg *agentv1.AgentMessage) {
	switch p := msg.GetPayload().(type) {
	case *agentv1.AgentMessage_Hello:
		// JVM hello indicates the javaagent has attached
		if p.Hello.GetSource() == agentv1.HelloSource_HELLO_SOURCE_JVM {
			if sess != nil {
				sess.applyCapabilities(p.Hello.GetCapabilities())
			}
			if h.collector != nil {
				h.collector.SetAgentJvmActive(serverID, true)
			}
			h.console(serverID, "JVM telemetry active (disco-agent %s)", p.Hello.GetVersion())
		}

	case *agentv1.AgentMessage_Ready:
		if h.collector != nil {
			h.collector.ApplyAgentReady(ctx, serverID, p.Ready.GetStartupSeconds())
		}
		if secs := p.Ready.GetStartupSeconds(); secs > 0 {
			h.console(serverID, "server ready in %.1fs", secs)
		}

	case *agentv1.AgentMessage_Stopping:
		h.console(serverID, "server is shutting down")

	case *agentv1.AgentMessage_Exited:
		fresh := false
		if h.collector != nil {
			// Ignore replayed exit reports already processed
			fresh = h.collector.ApplyAgentExit(serverID, p.Exited)
		}
		if fresh && p.Exited.GetCrashed() && h.rec != nil {
			rctx := metrics.WithTrace(metrics.WithSource(ctx, "runtime"))
			attrs := metrics.Attrs{"exit_code": strconv.Itoa(int(p.Exited.GetExitCode()))}
			if path := p.Exited.GetCrashReportPath(); path != "" {
				attrs["crash_report"] = path
			}
			mods := fatalModSummary(p.Exited.GetFatalError())
			if mods != "" {
				attrs["failed_mods"] = mods
			}
			switch {
			case p.Exited.GetOomKilled():
				h.rec.Announce(rctx, serverID, v1.ServerActionKind_SERVER_ACTION_KIND_SERVER_OOM, attrs, "server was killed after running out of memory (exit code %d), raise the container memory or lower the heap", p.Exited.GetExitCode())
			case p.Exited.GetBootFailed() && mods != "":
				h.rec.Announce(rctx, serverID, v1.ServerActionKind_SERVER_ACTION_KIND_SERVER_BOOT_FAILED, attrs, "server failed to start, mods failed to load: %s", mods)
			case p.Exited.GetBootFailed() && p.Exited.GetCrashReportPath() != "":
				h.rec.Announce(rctx, serverID, v1.ServerActionKind_SERVER_ACTION_KIND_SERVER_BOOT_FAILED, attrs, "server failed to start (crash report: %s)", p.Exited.GetCrashReportPath())
			case p.Exited.GetBootFailed():
				h.rec.Announce(rctx, serverID, v1.ServerActionKind_SERVER_ACTION_KIND_SERVER_BOOT_FAILED, attrs, "server failed to start (exit code %d)", p.Exited.GetExitCode())
			case mods != "":
				h.rec.Announce(rctx, serverID, v1.ServerActionKind_SERVER_ACTION_KIND_SERVER_CRASH, attrs, "server crashed, mods failed to load: %s", mods)
			case p.Exited.GetCrashReportPath() != "":
				h.rec.Announce(rctx, serverID, v1.ServerActionKind_SERVER_ACTION_KIND_SERVER_CRASH, attrs, "server crashed (exit code %d, crash report: %s)", p.Exited.GetExitCode(), p.Exited.GetCrashReportPath())
			default:
				h.rec.Announce(rctx, serverID, v1.ServerActionKind_SERVER_ACTION_KIND_SERVER_CRASH, attrs, "server exited abnormally (exit code %d)", p.Exited.GetExitCode())
			}
		}
		if fresh && sess != nil {
			// Save ack timestamp before sending ack to avoid duplicates
			if ms := p.Exited.GetExitedAtUnixMs(); ms > 0 {
				if err := writeExitAck(sess.DataPath, time.UnixMilli(ms)); err != nil && h.log != nil {
					h.log.Debug("agent: exit ack stamp for server %s not written: %v", serverID, err)
				}
			}
		}
		// Send ack asynchronously so receive loop never blocks
		go h.ackExit(ctx, sess, p.Exited.GetExitedAtUnixMs())

	case *agentv1.AgentMessage_ProcSample:
		if h.collector != nil {
			h.collector.ApplyAgentProc(serverID, p.ProcSample)
		}

	case *agentv1.AgentMessage_TickSample:
		if h.collector != nil {
			h.collector.ApplyAgentTick(serverID, p.TickSample)
		}

	case *agentv1.AgentMessage_JvmSample:
		if h.collector != nil {
			h.collector.ApplyAgentJvm(serverID, p.JvmSample)
		}

	case *agentv1.AgentMessage_PlayerEvent:
		h.handlePlayerEvent(ctx, serverID, p.PlayerEvent)

	case *agentv1.AgentMessage_Roster:
		if h.collector != nil {
			h.collector.ApplyAgentRoster(serverID, p.Roster.GetOnlinePlayers())
		}

	case *agentv1.AgentMessage_CommandCompletionResponse:
		if sess != nil {
			sess.resolveCommandCompletion(p.CommandCompletionResponse)
		}
	}
}

// Formats up to three failing mods for display
func fatalModSummary(fatal *agentv1.FatalError) string {
	if fatal == nil {
		return ""
	}
	var parts []string
	for _, fm := range fatal.GetFailedMods() {
		name := fm.GetModId()
		if name == "" {
			name = fm.GetFileName()
		}
		if name == "" {
			continue
		}
		if reason := failedModReason(fm); reason != "" {
			name = fmt.Sprintf("%s (%s)", name, reason)
		}
		parts = append(parts, name)
		if len(parts) == 3 {
			break
		}
	}
	if len(parts) == 0 {
		return ""
	}
	out := strings.Join(parts, ", ")
	if more := len(fatal.GetFailedMods()) - len(parts); more > 0 {
		out = fmt.Sprintf("%s and %d more", out, more)
	}
	return out
}

// Formats a short failure reason for one mod
func failedModReason(fm *agentv1.FailedMod) string {
	if strings.Contains(fm.GetReason(), "missingdependency") {
		if args := fm.GetReasonArgs(); len(args) > 0 {
			return "needs " + args[0]
		}
		return "missing dependency"
	}
	if msg := fm.GetErrorMessage(); msg != "" {
		if len(msg) > 60 {
			msg = msg[:60] + "..."
		}
		return msg
	}
	return ""
}

// Updates player roster and emits player event
func (h *Hub) handlePlayerEvent(ctx context.Context, serverID string, ev *agentv1.PlayerEvent) {
	player := ev.GetPlayer()
	data := map[string]string{"player": player}
	if d := ev.GetDetail(); d != "" {
		data["detail"] = d
	}
	if id := ev.GetUuid(); id != "" {
		data["uuid"] = id
	}

	var eventType v1.TriggeredEventType
	switch ev.GetType() {
	case agentv1.PlayerEventType_PLAYER_EVENT_TYPE_JOIN:
		if h.collector != nil {
			h.collector.ApplyAgentPlayerChange(serverID, player, true, int(ev.GetPlayersOnline()))
		}
		eventType = v1.TriggeredEventType_TRIGGERED_EVENT_TYPE_PLAYER_JOIN
	case agentv1.PlayerEventType_PLAYER_EVENT_TYPE_LEAVE:
		if h.collector != nil {
			h.collector.ApplyAgentPlayerChange(serverID, player, false, int(ev.GetPlayersOnline()))
		}
		eventType = v1.TriggeredEventType_TRIGGERED_EVENT_TYPE_PLAYER_LEAVE
	case agentv1.PlayerEventType_PLAYER_EVENT_TYPE_DEATH:
		eventType = v1.TriggeredEventType_TRIGGERED_EVENT_TYPE_PLAYER_DEATH
	case agentv1.PlayerEventType_PLAYER_EVENT_TYPE_ADVANCEMENT:
		eventType = v1.TriggeredEventType_TRIGGERED_EVENT_TYPE_PLAYER_ADVANCEMENT
	case agentv1.PlayerEventType_PLAYER_EVENT_TYPE_CHAT:
		eventType = v1.TriggeredEventType_TRIGGERED_EVENT_TYPE_PLAYER_CHAT
	default:
		return
	}

	if h.bus != nil {
		h.bus.Emit(ctx, events.Event{Type: eventType, ServerId: serverID, Data: data})
	}
}

// Returns path to saved exit ack timestamp file
func exitAckPath(dataPath string) string {
	return filepath.Join(dataPath, runtimespec.StateDir, "exit-ack.json")
}

// Reads saved exit ack timestamp or returns zero time
func readExitAck(dataPath string) time.Time {
	if dataPath == "" {
		return time.Time{}
	}
	data, err := os.ReadFile(exitAckPath(dataPath))
	if err != nil {
		return time.Time{}
	}
	ms, err := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
	if err != nil || ms <= 0 {
		return time.Time{}
	}
	return time.UnixMilli(ms)
}

// Saves exit timestamp so replays stay ignored after restart
func writeExitAck(dataPath string, exitedAt time.Time) error {
	if dataPath == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Join(dataPath, runtimespec.StateDir), 0755); err != nil {
		return err
	}
	return os.WriteFile(exitAckPath(dataPath), []byte(strconv.FormatInt(exitedAt.UnixMilli(), 10)), 0644)
}
