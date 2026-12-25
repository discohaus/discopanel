package command

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	storage "github.com/discohaus/discopanel/internal/db"
	"github.com/discohaus/discopanel/internal/docker"
	"github.com/discohaus/discopanel/internal/metrics"
	"github.com/discohaus/discopanel/pkg/config"
	"github.com/discohaus/discopanel/pkg/logger"
	"github.com/discohaus/discopanel/pkg/mcconsole"

	v1 "github.com/discohaus/discopanel/pkg/proto/discopanel/v1"
	"github.com/discohaus/go-rcon"
)

var (
	ErrEmptyCommand          = errors.New("command is required")
	ErrInvalidCommand        = errors.New("command contains invalid control characters")
	ErrEmptyMessage          = errors.New("message is required")
	ErrServerNotFound        = errors.New("server not found")
	ErrNoContainer           = errors.New("server has no container")
	ErrNotRunning            = errors.New("server is not running")
	ErrRCONResponseUncertain = errors.New("command was sent via rcon, but no response was received; command may have been executed")
)

const defaultRCONTimeout = 5 * time.Second

// rconPreTransmitError marks an RCON failure guaranteed to have occurred before
// any command bytes were written to the socket, making agent fallback safe.
type rconPreTransmitError struct {
	err error
}

func (e *rconPreTransmitError) Error() string { return e.err.Error() }
func (e *rconPreTransmitError) Unwrap() error { return e.err }

func isRCONPreTransmitError(err error) bool {
	var pre *rconPreTransmitError
	return errors.As(err, &pre)
}

// rconTrackingConn tracks whether any command bytes have been written after
// RCON authentication completes.
type rconTrackingConn struct {
	net.Conn
	inCommandPhase atomic.Bool
	commandWritten atomic.Bool
}

func (c *rconTrackingConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	if c.inCommandPhase.Load() && n > 0 {
		c.commandWritten.Store(true)
	}
	return n, err
}

// Rejects commands with newline or null bytes
func validateCommand(cmd string) error {
	if strings.ContainsAny(cmd, "\r\n\x00") {
		return ErrInvalidCommand
	}
	return nil
}

// Runtime agent hub's console path for commands and chat
type ConsoleAgent interface {
	Connected(serverID string) bool
	SendConsole(ctx context.Context, serverID, command string) error
	SendChat(ctx context.Context, serverID, sender, message string) error
}

type Sender struct {
	store         *storage.Store
	docker        *docker.Client
	asyncCommands [][]string
	agent         ConsoleAgent
	rec           *metrics.Recorder
	streamer      *logger.LogStreamer
	resolveIP     func(ctx context.Context, containerID string) (string, error)
	rconTimeout   time.Duration
}

func NewSender(store *storage.Store, dockerClient *docker.Client, cfg *config.Config) *Sender {
	s := &Sender{store: store, docker: dockerClient}
	for _, entry := range cfg.Minecraft.AsyncCommands {
		words := strings.Fields(strings.TrimPrefix(strings.TrimSpace(entry), "/"))
		if len(words) > 0 {
			s.asyncCommands = append(s.asyncCommands, words)
		}
	}
	return s
}

// Sets agent hub after construction
func (s *Sender) SetAgent(agent ConsoleAgent) {
	s.agent = agent
}

// Sets activity recorder and log streamer
func (s *Sender) SetJournal(rec *metrics.Recorder, streamer *logger.LogStreamer) {
	s.rec = rec
	s.streamer = streamer
}

// Sends one RCON command bounded by context deadline
func SendCommand(ctx context.Context, RCONHost string, RCONPort int, RCONPassword string, command string) (string, error) {
	if err := validateCommand(command); err != nil {
		return "", err
	}
	var dialer net.Dialer
	sock, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(RCONHost, strconv.Itoa(RCONPort)))
	if err != nil {
		return "", &rconPreTransmitError{err: fmt.Errorf("failed to establish connection: %w", err)}
	}
	// Enforce context deadline on socket I/O
	if deadline, ok := ctx.Deadline(); ok {
		_ = sock.SetDeadline(deadline)
	}
	// Close socket on cancellation to unblock reader
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			_ = sock.Close()
		case <-done:
		}
	}()

	tracked := &rconTrackingConn{Conn: sock}

	// NewConn closes the socket on auth failure; no command bytes are sent during auth
	conn, err := rcon.NewConn(tracked, RCONPassword, rcon.CharSetLatin1)
	if err != nil {
		return "", &rconPreTransmitError{err: ctxOrErr(ctx, err)}
	}
	defer conn.Close()

	if err := ctx.Err(); err != nil {
		return "", &rconPreTransmitError{err: err}
	}

	// Any bytes written from here on belong to the command transmission phase
	tracked.inCommandPhase.Store(true)

	output, err := conn.SendCommand(command)
	if err != nil {
		cause := ctxOrErr(ctx, err)
		if !tracked.commandWritten.Load() {
			return "", &rconPreTransmitError{err: cause}
		}
		return "", fmt.Errorf("%w: %w", ErrRCONResponseUncertain, cause)
	}
	// Treat closed connection before response as error
	if conn.IsClosed() {
		cause := ctxOrErr(ctx, errors.New("rcon connection closed before the response completed"))
		if !tracked.commandWritten.Load() {
			return "", &rconPreTransmitError{err: cause}
		}
		return "", fmt.Errorf("%w: %w", ErrRCONResponseUncertain, cause)
	}
	return output, nil
}

// Returns context error if cancelled or expired
func ctxOrErr(ctx context.Context, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	// Socket deadline may trigger slightly before context timer
	if deadline, ok := ctx.Deadline(); ok && !time.Now().Before(deadline) {
		return context.DeadlineExceeded
	}
	return err
}

// Loads server and verifies its container is running
func (s *Sender) runningServer(ctx context.Context, serverID string) (*v1.Server, error) {
	server, err := s.store.GetServer(ctx, serverID)
	if err != nil {
		return nil, ErrServerNotFound
	}
	if server.ContainerId == "" {
		return nil, ErrNoContainer
	}
	status, err := s.docker.GetContainerStatus(ctx, server.ContainerId)
	if err != nil || (status != v1.ServerStatus_SERVER_STATUS_RUNNING && status != v1.ServerStatus_SERVER_STATUS_UNHEALTHY) {
		return nil, ErrNotRunning
	}
	return server, nil
}

// Validates, sends, logs, and records one console command
func (s *Sender) Run(ctx context.Context, serverID, cmd string, silent bool) (string, error) {
	if cmd == "" {
		return "", ErrEmptyCommand
	}
	if err := validateCommand(cmd); err != nil {
		return "", err
	}
	server, err := s.runningServer(ctx, serverID)
	if err != nil {
		return "", err
	}

	commandTime := time.Now()
	if !silent && s.streamer != nil {
		s.streamer.AddCommandEntry(server.Id, cmd, commandTime)
	}

	output, err := s.SendCommand(ctx, server.Id, cmd)
	if err == nil {
		s.rec.Record(ctx, server.Id, v1.ServerActionKind_SERVER_ACTION_KIND_COMMAND_RUN, metrics.Attrs{"command": cmd}, "ran command %q", cmd)
	}
	if !silent && s.streamer != nil && (output != "" || err != nil) {
		s.streamer.AddCommandOutput(server.Id, output, err == nil, commandTime)
	}
	return output, err
}

// Sends an in-game chat message without logging
func (s *Sender) Chat(ctx context.Context, serverID, sender, message string) error {
	if strings.TrimSpace(message) == "" {
		return ErrEmptyMessage
	}
	if sender == "" {
		sender = "Panel"
	}
	server, err := s.runningServer(ctx, serverID)
	if err != nil {
		return err
	}
	// Prefer agent chat to avoid RCON connection log spam
	if s.agent != nil && s.agent.Connected(server.Id) {
		return s.agent.SendChat(ctx, server.Id, sender, message)
	}
	_, err = s.SendCommand(ctx, server.Id, mcconsole.TellrawCommand(sender, message))
	return err
}

// Sends command via agent stdin without response output
func (s *Sender) sendViaAgent(ctx context.Context, serverID, command string) (string, error) {
	if err := validateCommand(command); err != nil {
		return "", err
	}
	if err := s.agent.SendConsole(ctx, serverID, command); err != nil {
		return "", err
	}
	return "", nil
}

// RCON can return before asynchronous replies arrive. Match whole words
// but preserve the original arguments when forwarding to the console.
func (s *Sender) asyncConsoleCommand(command string) (string, bool) {
	if strings.ContainsAny(command, "\r\n") {
		return "", false
	}
	line := strings.TrimPrefix(strings.TrimSpace(command), "/")
	words := strings.Fields(line)
	for _, prefix := range s.asyncCommands {
		if len(words) >= len(prefix) && slices.EqualFunc(words[:len(prefix)], prefix, strings.EqualFold) {
			return line, true
		}
	}
	return "", false
}

func (s *Sender) containerIP(ctx context.Context, containerID string) (string, error) {
	if s.resolveIP != nil {
		return s.resolveIP(ctx, containerID)
	}
	if s.docker == nil {
		return "", errors.New("docker client is not configured")
	}
	return s.docker.ContainerIP(ctx, containerID)
}

func (s *Sender) SendCommand(ctx context.Context, serverID string, command string) (string, error) {
	if err := validateCommand(command); err != nil {
		return "", err
	}
	server, err := s.store.GetServer(ctx, serverID)

	if err != nil {
		return "", fmt.Errorf("server container not found")
	}
	if server.ContainerId == "" {
		return "", fmt.Errorf("server container not found")
	}

	serverCfg, err := s.store.GetServerProperties(ctx, serverID)
	if err != nil {
		return "", fmt.Errorf("failed to load server config: %w", err)
	}

	agentAvailable := s.agent != nil && s.agent.Connected(serverID)

	if agentAvailable {
		if line, ok := s.asyncConsoleCommand(command); ok {
			return s.sendViaAgent(ctx, serverID, line)
		}
	}

	if serverCfg.EnableRcon != nil && !*serverCfg.EnableRcon {
		if agentAvailable {
			return s.sendViaAgent(ctx, serverID, command)
		}
		return "", fmt.Errorf("rcon is disabled for this server")
	}

	// Fall back to global RCON settings when unset
	rconPort := 25575
	var rconPassword string
	if global, _, gerr := s.store.GetGlobalSettings(ctx); gerr == nil && global != nil {
		if global.RconPort != nil {
			rconPort = int(*global.RconPort)
		}
		if global.RconPassword != nil {
			rconPassword = *global.RconPassword
		}
	}
	if serverCfg.RconPort != nil {
		rconPort = int(*serverCfg.RconPort)
	}
	if serverCfg.RconPassword != nil {
		rconPassword = *serverCfg.RconPassword
	}

	ip, err := s.containerIP(ctx, server.ContainerId)
	if err != nil {
		if agentAvailable && ctx.Err() == nil {
			return s.sendViaAgent(ctx, serverID, command)
		}
		return "", fmt.Errorf("failed to resolve container ip: %w", err)
	}

	timeout := s.rconTimeout
	if timeout <= 0 {
		timeout = defaultRCONTimeout
	}
	rconCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	output, err := SendCommand(rconCtx, ip, rconPort, rconPassword, command)
	if err != nil {
		// Only fall back to agent stdin when RCON failed before transmitting the command
		if agentAvailable && ctx.Err() == nil && isRCONPreTransmitError(err) {
			return s.sendViaAgent(ctx, serverID, command)
		}
		if errors.Is(err, ErrRCONResponseUncertain) {
			return "", err
		}
		return "", fmt.Errorf("rcon command failed: %w", err)
	}

	return output, nil
}
