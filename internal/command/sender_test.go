package command

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discohaus/discopanel/internal/db"
	"github.com/discohaus/discopanel/pkg/config"
	v1 "github.com/discohaus/discopanel/pkg/proto/discopanel/v1"
	"github.com/discohaus/go-rcon"
)

type recordingConsole struct {
	ConsoleAgent
	mu        sync.Mutex
	connected bool
	lines     []string
	err       error
}

func (a *recordingConsole) Connected(string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.connected
}

func (a *recordingConsole) SendConsole(_ context.Context, _ string, line string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.lines = append(a.lines, line)
	return a.err
}

func (a *recordingConsole) recordedLines() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]string, len(a.lines))
	copy(out, a.lines)
	return out
}

type mockRCONBehavior int

const (
	mockRCONSuccess mockRCONBehavior = iota
	mockRCONHangDuringAuth
	mockRCONCloseAfterCommand
	mockRCONHangAfterCommand
	mockRCONCloseAfterPartialResponse
)

type mockRCONServer struct {
	t        *testing.T
	ln       net.Listener
	port     int
	password string
	behavior mockRCONBehavior
	reply    string

	conns    atomic.Int32
	mu       sync.Mutex
	commands []string
	done     chan struct{}
	wg       sync.WaitGroup
}

func startMockRCONServer(t *testing.T, password string, behavior mockRCONBehavior, reply string) *mockRCONServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &mockRCONServer{
		t:        t,
		ln:       ln,
		port:     ln.Addr().(*net.TCPAddr).Port,
		password: password,
		behavior: behavior,
		reply:    reply,
		done:     make(chan struct{}),
	}
	s.wg.Add(1)
	go s.serve()
	t.Cleanup(func() {
		close(s.done)
		_ = ln.Close()
		s.wg.Wait()
	})
	return s
}

func (s *mockRCONServer) receivedCommands() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, len(s.commands))
	copy(out, s.commands)
	return out
}

func (s *mockRCONServer) serve() {
	defer s.wg.Done()
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		s.conns.Add(1)
		s.wg.Add(1)
		go func(c net.Conn) {
			defer s.wg.Done()
			defer c.Close()
			s.handleConn(c)
		}(conn)
	}
}

func readRCONPacket(conn net.Conn) (*rcon.Packet, error) {
	var lenBuf [4]byte
	if _, err := io.ReadFull(conn, lenBuf[:]); err != nil {
		return nil, err
	}
	length := binary.LittleEndian.Uint32(lenBuf[:])
	if length < 10 || length > 65536 {
		return nil, errors.New("invalid packet length")
	}
	raw := make([]byte, 4+length)
	copy(raw[:4], lenBuf[:])
	if _, err := io.ReadFull(conn, raw[4:]); err != nil {
		return nil, err
	}
	var p rcon.Packet
	if err := rcon.Unmarshal(raw, &p, rcon.CharSetLatin1); err != nil {
		return nil, err
	}
	return &p, nil
}

func writeRCONPacket(conn net.Conn, id int32, kind rcon.Kind, payload string) error {
	p := &rcon.Packet{
		Length:  uint32(len(payload) + 10),
		ID:      id,
		Kind:    kind,
		Payload: payload,
	}
	raw, err := rcon.Marshal(p, rcon.CharSetLatin1)
	if err != nil {
		return err
	}
	_, err = conn.Write(raw)
	return err
}

func (s *mockRCONServer) handleConn(conn net.Conn) {
	login, err := readRCONPacket(conn)
	if err != nil || login.Kind != rcon.LoginPacket {
		return
	}

	if s.behavior == mockRCONHangDuringAuth {
		<-s.done
		return
	}

	// Authenticate
	authID := login.ID
	if login.Payload != s.password {
		authID = -1
	}
	if err := writeRCONPacket(conn, authID, rcon.CommandPacket, ""); err != nil {
		return
	}
	term, err := readRCONPacket(conn)
	if err != nil || term.Kind != rcon.TerminationPacket {
		return
	}
	if err := writeRCONPacket(conn, term.ID, rcon.ResponsePacket, rcon.TerminalResponse); err != nil {
		return
	}
	if authID == -1 {
		s.waitForClientClose(conn)
		return
	}

	// Read command packet
	cmd, err := readRCONPacket(conn)
	if err != nil || cmd.Kind != rcon.CommandPacket {
		return
	}
	s.mu.Lock()
	s.commands = append(s.commands, cmd.Payload)
	s.mu.Unlock()

	switch s.behavior {
	case mockRCONCloseAfterCommand:
		return
	case mockRCONHangAfterCommand:
		<-s.done
		return
	case mockRCONCloseAfterPartialResponse:
		if err := writeRCONPacket(conn, cmd.ID, rcon.ResponsePacket, s.reply); err != nil {
			return
		}
		// Read the termination packet then hang up before sending TerminalResponse
		_, _ = readRCONPacket(conn)
		return
	case mockRCONSuccess:
		if err := writeRCONPacket(conn, cmd.ID, rcon.ResponsePacket, s.reply); err != nil {
			return
		}
		term, err := readRCONPacket(conn)
		if err != nil || term.Kind != rcon.TerminationPacket {
			return
		}
		if err := writeRCONPacket(conn, term.ID, rcon.ResponsePacket, rcon.TerminalResponse); err != nil {
			return
		}
		s.waitForClientClose(conn)
	}
}

func (s *mockRCONServer) waitForClientClose(conn net.Conn) {
	// Wait until the client closes the socket (or server shuts down) to avoid
	// racing go-rcon's background reader on conn.Close() after TerminalResponse.
	buf := make([]byte, 1)
	for {
		_ = conn.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
		_, err := conn.Read(buf)
		if err != nil {
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				select {
				case <-s.done:
					return
				default:
					continue
				}
			}
			return
		}
	}
}

func setupTestSender(t *testing.T, enableRCON bool, rconPort int, rconPassword string, asyncCommands []string) (*Sender, *recordingConsole, string) {
	t.Helper()
	cfg := &config.Config{}
	cfg.Database.Path = filepath.Join(t.TempDir(), "sender.db")
	cfg.Database.AutoMigrate = true
	store, err := db.NewSQLiteStore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })

	ctx := context.Background()
	server := &v1.Server{Id: "srv-test", Name: "srv-test", ContainerId: "container-1", DataPath: t.TempDir()}
	if err := store.CreateServer(ctx, server); err != nil {
		t.Fatal(err)
	}
	props, err := store.GetServerProperties(ctx, server.Id)
	if err != nil {
		t.Fatal(err)
	}
	props.EnableRcon = &enableRCON
	port := int32(rconPort)
	props.RconPort = &port
	props.RconPassword = &rconPassword
	if err := store.UpdateServerProperties(ctx, props); err != nil {
		t.Fatal(err)
	}

	sender := NewSender(store, nil, &config.Config{Minecraft: config.MinecraftConfig{AsyncCommands: asyncCommands}})
	sender.resolveIP = func(context.Context, string) (string, error) { return "127.0.0.1", nil }
	sender.rconTimeout = 250 * time.Millisecond

	agent := &recordingConsole{connected: true}
	sender.SetAgent(agent)
	return sender, agent, server.Id
}

func closedLocalPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

func TestSparkUsesConsoleWithRCONEnabled(t *testing.T) {
	srv := startMockRCONServer(t, "secret", mockRCONSuccess, "should not be used")
	sender, agent, serverID := setupTestSender(t, true, srv.port, "secret", []string{"spark"})

	ctx := context.Background()
	output, err := sender.SendCommand(ctx, serverID, "spark tps")
	if err != nil || output != "" || len(agent.recordedLines()) != 1 || agent.recordedLines()[0] != "spark tps" {
		t.Fatalf("output %q, error %v, console %q", output, err, agent.recordedLines())
	}
	if srv.conns.Load() != 0 {
		t.Fatalf("expected 0 RCON connections for async command, got %d", srv.conns.Load())
	}

	agent.err = errors.New("agent disconnected")
	_, err = sender.SendCommand(ctx, serverID, "/spark profiler start")
	if !errors.Is(err, agent.err) || len(agent.recordedLines()) != 2 || agent.recordedLines()[1] != "spark profiler start" {
		t.Fatalf("error %v, console %q", err, agent.recordedLines())
	}
	if srv.conns.Load() != 0 {
		t.Fatalf("expected 0 RCON connections for async command, got %d", srv.conns.Load())
	}
}

func TestSenderRCONDisabledRoutesToAgent(t *testing.T) {
	srv := startMockRCONServer(t, "secret", mockRCONSuccess, "should not be used")
	sender, agent, serverID := setupTestSender(t, false, srv.port, "secret", nil)

	output, err := sender.SendCommand(context.Background(), serverID, "give Alex diamond 1")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if output != "" {
		t.Fatalf("expected empty output from agent console, got %q", output)
	}
	if lines := agent.recordedLines(); len(lines) != 1 || lines[0] != "give Alex diamond 1" {
		t.Fatalf("expected 1 agent console call, got %q", lines)
	}
	if srv.conns.Load() != 0 {
		t.Fatalf("expected 0 RCON connections when RCON disabled, got %d", srv.conns.Load())
	}
}

func TestSenderRCONSuccessNoAgentFallback(t *testing.T) {
	srv := startMockRCONServer(t, "secret", mockRCONSuccess, "Gave 1 [Diamond] to Alex")
	sender, agent, serverID := setupTestSender(t, true, srv.port, "secret", nil)

	output, err := sender.SendCommand(context.Background(), serverID, "give Alex diamond 1")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if output != "Gave 1 [Diamond] to Alex" {
		t.Fatalf("unexpected output: %q", output)
	}
	if lines := agent.recordedLines(); len(lines) != 0 {
		t.Fatalf("expected 0 agent calls on RCON success, got %q", lines)
	}
	if cmds := srv.receivedCommands(); len(cmds) != 1 || cmds[0] != "give Alex diamond 1" {
		t.Fatalf("expected 1 RCON command, got %q", cmds)
	}
}

func TestSenderRCONDialFailureFallsBackOnce(t *testing.T) {
	port := closedLocalPort(t)
	sender, agent, serverID := setupTestSender(t, true, port, "secret", nil)

	output, err := sender.SendCommand(context.Background(), serverID, "give Alex diamond 1")
	if err != nil {
		t.Fatalf("expected agent fallback to succeed, got error: %v", err)
	}
	if output != "" {
		t.Fatalf("expected empty output from agent fallback, got %q", output)
	}
	if lines := agent.recordedLines(); len(lines) != 1 || lines[0] != "give Alex diamond 1" {
		t.Fatalf("expected exactly 1 agent fallback call, got %q", lines)
	}
}

func TestSenderRCONContainerIPFailureFallsBackOnce(t *testing.T) {
	srv := startMockRCONServer(t, "secret", mockRCONSuccess, "ok")
	sender, agent, serverID := setupTestSender(t, true, srv.port, "secret", nil)
	sender.resolveIP = func(context.Context, string) (string, error) {
		return "", errors.New("container inspect failed")
	}

	output, err := sender.SendCommand(context.Background(), serverID, "list")
	if err != nil {
		t.Fatalf("expected agent fallback to succeed, got error: %v", err)
	}
	if output != "" {
		t.Fatalf("expected empty output from agent fallback, got %q", output)
	}
	if lines := agent.recordedLines(); len(lines) != 1 || lines[0] != "list" {
		t.Fatalf("expected exactly 1 agent fallback call, got %q", lines)
	}
	if srv.conns.Load() != 0 {
		t.Fatalf("expected 0 RCON connections, got %d", srv.conns.Load())
	}
}

func TestSenderRCONAuthFailureFallsBackOnce(t *testing.T) {
	srv := startMockRCONServer(t, "correct-password", mockRCONSuccess, "should not run")
	sender, agent, serverID := setupTestSender(t, true, srv.port, "wrong-password", nil)

	output, err := sender.SendCommand(context.Background(), serverID, "ban Griefer")
	if err != nil {
		t.Fatalf("expected agent fallback to succeed on auth failure, got error: %v", err)
	}
	if output != "" {
		t.Fatalf("expected empty output from agent fallback, got %q", output)
	}
	if lines := agent.recordedLines(); len(lines) != 1 || lines[0] != "ban Griefer" {
		t.Fatalf("expected exactly 1 agent fallback call, got %q", lines)
	}
	if cmds := srv.receivedCommands(); len(cmds) != 0 {
		t.Fatalf("expected 0 RCON commands transmitted after auth failure, got %q", cmds)
	}
}

func TestSenderRCONAuthTimeoutFallsBackOnce(t *testing.T) {
	srv := startMockRCONServer(t, "secret", mockRCONHangDuringAuth, "")
	sender, agent, serverID := setupTestSender(t, true, srv.port, "secret", nil)

	output, err := sender.SendCommand(context.Background(), serverID, "op Admin")
	if err != nil {
		t.Fatalf("expected agent fallback to succeed on pre-transmission auth timeout, got error: %v", err)
	}
	if output != "" {
		t.Fatalf("expected empty output from agent fallback, got %q", output)
	}
	if lines := agent.recordedLines(); len(lines) != 1 || lines[0] != "op Admin" {
		t.Fatalf("expected exactly 1 agent fallback call, got %q", lines)
	}
	if cmds := srv.receivedCommands(); len(cmds) != 0 {
		t.Fatalf("expected 0 RCON commands transmitted during hung auth, got %q", cmds)
	}
}

func TestSenderRCONDisconnectAfterCommandDoesNotFallBack(t *testing.T) {
	srv := startMockRCONServer(t, "secret", mockRCONCloseAfterCommand, "")
	sender, agent, serverID := setupTestSender(t, true, srv.port, "secret", nil)

	output, err := sender.SendCommand(context.Background(), serverID, "give Alex diamond 64")
	if err == nil {
		t.Fatal("expected error when RCON closes after receiving command")
	}
	if output != "" {
		t.Fatalf("expected empty output on error, got %q", output)
	}
	if !errors.Is(err, ErrRCONResponseUncertain) {
		t.Fatalf("expected ErrRCONResponseUncertain, got: %v", err)
	}
	if !strings.Contains(strings.ToLower(err.Error()), "may have been executed") {
		t.Fatalf("expected error message to explain uncertain execution, got: %v", err)
	}
	if lines := agent.recordedLines(); len(lines) != 0 {
		t.Fatalf("must NOT fall back to agent after command was transmitted; got agent calls: %q", lines)
	}
	if cmds := srv.receivedCommands(); len(cmds) != 1 || cmds[0] != "give Alex diamond 64" {
		t.Fatalf("expected command to be transmitted to RCON once, got %q", cmds)
	}
}

func TestSenderRCONTimeoutAfterCommandDoesNotFallBack(t *testing.T) {
	srv := startMockRCONServer(t, "secret", mockRCONHangAfterCommand, "")
	sender, agent, serverID := setupTestSender(t, true, srv.port, "secret", nil)

	output, err := sender.SendCommand(context.Background(), serverID, "stop")
	if err == nil {
		t.Fatal("expected error when RCON hangs after receiving command")
	}
	if output != "" {
		t.Fatalf("expected empty output on error, got %q", output)
	}
	if !errors.Is(err, ErrRCONResponseUncertain) {
		t.Fatalf("expected ErrRCONResponseUncertain, got: %v", err)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected wrapped context.DeadlineExceeded, got: %v", err)
	}
	if lines := agent.recordedLines(); len(lines) != 0 {
		t.Fatalf("must NOT fall back to agent after command was transmitted; got agent calls: %q", lines)
	}
	if cmds := srv.receivedCommands(); len(cmds) != 1 || cmds[0] != "stop" {
		t.Fatalf("expected command to be transmitted to RCON once, got %q", cmds)
	}
}

func TestSenderRCONPartialResponseDisconnectDoesNotFallBack(t *testing.T) {
	srv := startMockRCONServer(t, "secret", mockRCONCloseAfterPartialResponse, "partial output")
	sender, agent, serverID := setupTestSender(t, true, srv.port, "secret", nil)

	output, err := sender.SendCommand(context.Background(), serverID, "ban Griefer")
	if err == nil {
		t.Fatal("expected error when RCON closes before terminal response")
	}
	if output != "" {
		t.Fatalf("expected empty output on error, got %q", output)
	}
	if !errors.Is(err, ErrRCONResponseUncertain) {
		t.Fatalf("expected ErrRCONResponseUncertain, got: %v", err)
	}
	if lines := agent.recordedLines(); len(lines) != 0 {
		t.Fatalf("must NOT fall back to agent after command was transmitted; got agent calls: %q", lines)
	}
	if cmds := srv.receivedCommands(); len(cmds) != 1 || cmds[0] != "ban Griefer" {
		t.Fatalf("expected command to be transmitted to RCON once, got %q", cmds)
	}
}

func TestAsyncConsoleCommand(t *testing.T) {
	sender := NewSender(nil, nil, &config.Config{Minecraft: config.MinecraftConfig{
		AsyncCommands: []string{"spark", "spark:spark", " /plugin report ", "", " / "},
	}})
	for input, want := range map[string]string{
		"plugin report":                          "plugin report",
		"/Plugin   REPORT PlayerName":            "Plugin   REPORT PlayerName",
		" /spark tps ":                           "spark tps",
		"spark:spark tps":                        "spark:spark tps",
		"SPARK profiler start --thread MyThread": "SPARK profiler start --thread MyThread",
		"spark":                                  "spark",
	} {
		if line, ok := sender.asyncConsoleCommand(input); !ok || line != want {
			t.Errorf("%q gave %q, %v", input, line, ok)
		}
	}
	for _, input := range []string{"", "tps", "sparkle tps", "plugin", "plugin reporting", "plugin other", "say spark tps", "spark tps\nstop"} {
		if _, ok := sender.asyncConsoleCommand(input); ok {
			t.Errorf("unexpected match for %q", input)
		}
	}
}

func TestAsyncCommandsDisabled(t *testing.T) {
	sender := NewSender(nil, nil, &config.Config{})
	if _, ok := sender.asyncConsoleCommand("spark tps"); ok {
		t.Fatal("empty list should disable async routing")
	}
}
