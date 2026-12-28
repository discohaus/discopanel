package command

import (
	"context"
	"errors"
	"testing"

	"github.com/discohaus/discopanel/internal/agent"
	"github.com/discohaus/discopanel/pkg/logger"
	agentv1 "github.com/discohaus/discopanel/pkg/proto/discopanel/agent/v1"
	v1 "github.com/discohaus/discopanel/pkg/proto/discopanel/v1"
)

type completionAgentStub struct {
	connected  bool
	supported  bool
	response   *agentv1.CommandCompletionResponse
	err        error
	calls      int
	lastCmd    string
	lastCursor *int32
}

func (a *completionAgentStub) Connected(string) bool {
	return a.connected
}

func (a *completionAgentStub) SupportsCommandCompletion(string) bool {
	return a.supported
}

func (a *completionAgentStub) RequestCommandCompletion(_ context.Context, _ string, cmd string, cursor *int32) (*agentv1.CommandCompletionResponse, error) {
	a.calls++
	a.lastCmd = cmd
	a.lastCursor = cursor
	return a.response, a.err
}

func TestIsAvailableRequiresAgentCapability(t *testing.T) {
	comp := NewCompletion(logger.New())
	avail, err := comp.IsAvailable(context.Background(), "srv-1")
	if err != nil || avail {
		t.Fatalf("expected unavailable without agent, got avail=%v err=%v", avail, err)
	}

	stub := &completionAgentStub{connected: true, supported: false}
	comp.SetAgent(stub)
	avail, err = comp.IsAvailable(context.Background(), "srv-1")
	if err != nil || avail {
		t.Fatalf("expected unavailable without capability, got avail=%v err=%v", avail, err)
	}

	stub.supported = true
	avail, err = comp.IsAvailable(context.Background(), "srv-1")
	if err != nil || !avail {
		t.Fatalf("expected available with capability, got avail=%v err=%v", avail, err)
	}
}

func TestGetCompletionForwardsCursorRangeTooltipsAndHints(t *testing.T) {
	comp := NewCompletion(logger.New())
	stub := &completionAgentStub{
		connected: true,
		supported: true,
		response: &agentv1.CommandCompletionResponse{
			Ready:        true,
			ReplaceStart: 9,
			ReplaceEnd:   11,
			UsageHints:   []string{"<gamemode> [<target>]"},
			Tokens: []*agentv1.CommandToken{
				{Text: "creative", IsArgument: true, Tooltip: "Creative mode"},
			},
		},
	}
	comp.SetAgent(stub)

	cursor := int32(11)
	res, err := comp.GetCompletion(context.Background(), "srv-1", "gamemode cr", &cursor)
	if err != nil {
		t.Fatalf("GetCompletion: %v", err)
	}
	if res.Status != v1.CommandCompletionStatus_COMMAND_COMPLETION_STATUS_READY {
		t.Fatalf("expected READY status, got %v", res.Status)
	}
	if stub.lastCmd != "gamemode cr" || stub.lastCursor == nil || *stub.lastCursor != 11 {
		t.Fatalf("forwarded args mismatch: cmd=%q cursor=%v", stub.lastCmd, stub.lastCursor)
	}
	if res.ReplaceStart != 9 || res.ReplaceEnd != 11 {
		t.Fatalf("range mismatch: [%d, %d)", res.ReplaceStart, res.ReplaceEnd)
	}
	if len(res.UsageHints) != 1 || res.UsageHints[0] != "<gamemode> [<target>]" {
		t.Fatalf("usage hints mismatch: %+v", res.UsageHints)
	}
	if len(res.Tokens) != 1 || res.Tokens[0].Text != "creative" || res.Tokens[0].Tooltip != "Creative mode" {
		t.Fatalf("tokens mismatch: %+v", res.Tokens)
	}
}

func TestGetCompletionDistinguishesUnavailableAndNotReady(t *testing.T) {
	comp := NewCompletion(logger.New())
	stub := &completionAgentStub{
		connected: false,
		supported: false,
	}
	comp.SetAgent(stub)

	res, err := comp.GetCompletion(context.Background(), "srv-1", "give ", nil)
	if err != nil {
		t.Fatalf("GetCompletion disconnected: %v", err)
	}
	if res.Status != v1.CommandCompletionStatus_COMMAND_COMPLETION_STATUS_UNAVAILABLE {
		t.Fatalf("expected UNAVAILABLE when disconnected, got %v", res.Status)
	}
	if len(res.Tokens) != 0 || res.ReplaceStart != 5 || res.ReplaceEnd != 5 {
		t.Fatalf("expected empty result at end, got %+v", res)
	}
	if stub.calls != 0 {
		t.Fatalf("should not call disconnected agent, got %d calls", stub.calls)
	}

	stub.connected = true
	stub.supported = false
	res, err = comp.GetCompletion(context.Background(), "srv-1", "give ", nil)
	if err != nil {
		t.Fatalf("GetCompletion unsupported: %v", err)
	}
	if res.Status != v1.CommandCompletionStatus_COMMAND_COMPLETION_STATUS_UNAVAILABLE {
		t.Fatalf("expected UNAVAILABLE when capability missing, got %v", res.Status)
	}
	if stub.calls != 0 {
		t.Fatalf("should not call unsupported agent, got %d calls", stub.calls)
	}

	stub.supported = true
	stub.response = &agentv1.CommandCompletionResponse{Ready: false}
	res, err = comp.GetCompletion(context.Background(), "srv-1", "give ", nil)
	if err != nil {
		t.Fatalf("GetCompletion not ready: %v", err)
	}
	if res.Status != v1.CommandCompletionStatus_COMMAND_COMPLETION_STATUS_NOT_READY {
		t.Fatalf("expected NOT_READY when agent not ready, got %v", res.Status)
	}
	if len(res.Tokens) != 0 || len(res.UsageHints) != 0 {
		t.Fatalf("expected empty result when not ready, got %+v", res)
	}

	stub.response = nil
	stub.err = context.DeadlineExceeded
	res, err = comp.GetCompletion(context.Background(), "srv-1", "give ", nil)
	if err != nil {
		t.Fatalf("GetCompletion timeout: %v", err)
	}
	if res.Status != v1.CommandCompletionStatus_COMMAND_COMPLETION_STATUS_NOT_READY {
		t.Fatalf("expected NOT_READY on timeout, got %v", res.Status)
	}

	stub.err = agent.ErrSessionClosed
	res, err = comp.GetCompletion(context.Background(), "srv-1", "give ", nil)
	if err != nil {
		t.Fatalf("GetCompletion session closed: %v", err)
	}
	if res.Status != v1.CommandCompletionStatus_COMMAND_COMPLETION_STATUS_UNAVAILABLE {
		t.Fatalf("expected UNAVAILABLE on closed session, got %v", res.Status)
	}
}

func TestGetCompletionUsesUTF16CursorPositionsForEmojis(t *testing.T) {
	comp := NewCompletion(logger.New())
	// "say 🎤" is 8 UTF-8 bytes, 5 runes, and 6 UTF-16 code units (matching JS and Java)
	res, err := comp.GetCompletion(context.Background(), "srv-1", "say 🎤", nil)
	if err != nil {
		t.Fatalf("GetCompletion emoji: %v", err)
	}
	if res.ReplaceStart != 6 || res.ReplaceEnd != 6 {
		t.Fatalf("expected UTF-16 position 6 for 'say 🎤', got [%d, %d)", res.ReplaceStart, res.ReplaceEnd)
	}

	// Out-of-bounds cursor (> 6) clamps to UTF-16 length 6, not UTF-8 byte length 8
	tooFar := int32(7)
	res, err = comp.GetCompletion(context.Background(), "srv-1", "say 🎤", &tooFar)
	if err != nil {
		t.Fatalf("GetCompletion clamped emoji: %v", err)
	}
	if res.ReplaceStart != 6 || res.ReplaceEnd != 6 {
		t.Fatalf("expected clamped UTF-16 position 6, got [%d, %d)", res.ReplaceStart, res.ReplaceEnd)
	}
}

func TestGetCompletionPropagatesCallerCancellation(t *testing.T) {
	comp := NewCompletion(logger.New())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	stub := &completionAgentStub{
		connected: true,
		supported: true,
		err:       context.Canceled,
	}
	comp.SetAgent(stub)

	_, err := comp.GetCompletion(ctx, "srv-1", "give", nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}
