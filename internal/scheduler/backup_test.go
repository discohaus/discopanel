package scheduler

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"

	"github.com/discohaus/discopanel/internal/command"
	"github.com/discohaus/discopanel/pkg/logger"
	v1 "github.com/discohaus/discopanel/pkg/proto/discopanel/v1"
)

type recordedCommand struct {
	serverID    string
	cmd         string
	ctxErr      error
	hasDeadline bool
}

type stubCommandSender struct {
	mu       sync.Mutex
	calls    []recordedCommand
	onSend   func(ctx context.Context, serverID, cmd string) (string, error)
}

func (s *stubCommandSender) SendCommand(ctx context.Context, serverID, cmd string) (string, error) {
	_, hasDeadline := ctx.Deadline()
	s.mu.Lock()
	s.calls = append(s.calls, recordedCommand{
		serverID:    serverID,
		cmd:         cmd,
		ctxErr:      ctx.Err(),
		hasDeadline: hasDeadline,
	})
	fn := s.onSend
	s.mu.Unlock()

	if fn != nil {
		return fn(ctx, serverID, cmd)
	}
	return "", nil
}

func (s *stubCommandSender) commands() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, len(s.calls))
	for i, c := range s.calls {
		out[i] = c.cmd
	}
	return out
}

func (s *stubCommandSender) snapshotCalls() []recordedCommand {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]recordedCommand, len(s.calls))
	copy(out, s.calls)
	return out
}

func testRunningServer() *v1.Server {
	return &v1.Server{
		Id:          "srv-1",
		Name:        "Survival",
		ContainerId: "container-1",
		Status:      v1.ServerStatus_SERVER_STATUS_RUNNING,
	}
}

func TestPauseWorldSavesUncertainRCONRunsSaveOnCleanup(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sender := &stubCommandSender{
		onSend: func(_ context.Context, _ string, cmd string) (string, error) {
			if cmd == "save-off" {
				// Simulate caller cancellation or lost reply after save-off was transmitted.
				cancel()
				return "", fmt.Errorf("%w: %w", command.ErrRCONResponseUncertain, context.DeadlineExceeded)
			}
			return "", nil
		},
	}

	sched := &Scheduler{
		sender: sender,
		log:    logger.New(),
	}

	resume := sched.pauseWorldSaves(ctx, testRunningServer())
	if got := sender.commands(); !slices.Equal(got, []string{"save-off"}) {
		t.Fatalf("commands before resume = %q, want [save-off] without replay", got)
	}

	resume()

	calls := sender.snapshotCalls()
	if got := sender.commands(); !slices.Equal(got, []string{"save-off", "save-on"}) {
		t.Fatalf("commands after resume = %q, want [save-off save-on]", got)
	}
	saveOnCall := calls[1]
	if saveOnCall.ctxErr != nil {
		t.Fatalf("save-on ran with cancelled context: %v", saveOnCall.ctxErr)
	}
	if !saveOnCall.hasDeadline {
		t.Fatal("save-on context should have a timeout deadline")
	}
}

func TestPauseWorldSavesConfirmedFailureSkipsSaveOnCleanup(t *testing.T) {
	sender := &stubCommandSender{
		onSend: func(_ context.Context, _ string, cmd string) (string, error) {
			if cmd == "save-off" {
				return "", errors.New("rcon command failed: failed to establish connection: connection refused")
			}
			return "", nil
		},
	}

	sched := &Scheduler{
		sender: sender,
		log:    logger.New(),
	}

	resume := sched.pauseWorldSaves(context.Background(), testRunningServer())
	resume()

	if got := sender.commands(); !slices.Equal(got, []string{"save-off"}) {
		t.Fatalf("commands = %q, want [save-off] only on confirmed pre-send failure", got)
	}
}

func TestPauseWorldSavesSuccessFlushesAndResumes(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sender := &stubCommandSender{
		onSend: func(_ context.Context, _ string, cmd string) (string, error) {
			if cmd == "save-all flush" {
				// Avoid sleeping 3s in unit test while verifying resume uses a fresh context.
				cancel()
			}
			return "", nil
		},
	}

	sched := &Scheduler{
		sender: sender,
		log:    logger.New(),
	}

	resume := sched.pauseWorldSaves(ctx, testRunningServer())
	resume()

	calls := sender.snapshotCalls()
	if got := sender.commands(); !slices.Equal(got, []string{"save-off", "save-all flush", "save-on"}) {
		t.Fatalf("commands = %q, want [save-off save-all flush save-on]", got)
	}
	if calls[2].ctxErr != nil {
		t.Fatalf("save-on ran with cancelled context: %v", calls[2].ctxErr)
	}
}

func TestPauseWorldSavesSkipsNonRunningServer(t *testing.T) {
	sender := &stubCommandSender{}
	sched := &Scheduler{
		sender: sender,
		log:    logger.New(),
	}

	server := testRunningServer()
	server.Status = v1.ServerStatus_SERVER_STATUS_STOPPED

	resume := sched.pauseWorldSaves(context.Background(), server)
	resume()

	if got := sender.commands(); len(got) != 0 {
		t.Fatalf("expected no commands for stopped server, got %q", got)
	}
}
