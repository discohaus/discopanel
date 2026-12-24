package command

import (
	"context"
	"testing"

	"github.com/discohaus/discopanel/pkg/logger"
	agentv1 "github.com/discohaus/discopanel/pkg/proto/discopanel/agent/v1"
)

type completionAgentStub struct {
	connected  bool
	response   *agentv1.CommandCompletionResponse
	err        error
	calls      int
	lastCmd    string
	lastCursor *int32
}

func (a *completionAgentStub) Connected(string) bool {
	return a.connected
}

func (a *completionAgentStub) RequestCommandCompletion(_ context.Context, _ string, cmd string, cursor *int32) (*agentv1.CommandCompletionResponse, error) {
	a.calls++
	a.lastCmd = cmd
	a.lastCursor = cursor
	return a.response, a.err
}

func TestIsAvailableRequiresAgent(t *testing.T) {
	comp := NewCompletion(logger.New())
	avail, err := comp.IsAvailable(context.Background(), "srv-1")
	if err != nil || avail {
		t.Fatalf("expected unavailable without agent, got avail=%v err=%v", avail, err)
	}

	comp.SetAgent(&completionAgentStub{})
	avail, err = comp.IsAvailable(context.Background(), "srv-1")
	if err != nil || !avail {
		t.Fatalf("expected available with agent, got avail=%v err=%v", avail, err)
	}
}

func TestGetCompletionForwardsCursorRangeTooltipsAndHints(t *testing.T) {
	comp := NewCompletion(logger.New())
	agent := &completionAgentStub{
		connected: true,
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
	comp.SetAgent(agent)

	cursor := int32(11)
	res, err := comp.GetCompletion(context.Background(), "srv-1", "gamemode cr", &cursor)
	if err != nil {
		t.Fatalf("GetCompletion: %v", err)
	}
	if agent.lastCmd != "gamemode cr" || agent.lastCursor == nil || *agent.lastCursor != 11 {
		t.Fatalf("forwarded args mismatch: cmd=%q cursor=%v", agent.lastCmd, agent.lastCursor)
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

func TestGetCompletionHandlesNotReadyAndDisconnected(t *testing.T) {
	comp := NewCompletion(logger.New())
	agent := &completionAgentStub{
		connected: false,
	}
	comp.SetAgent(agent)

	res, err := comp.GetCompletion(context.Background(), "srv-1", "give ", nil)
	if err != nil {
		t.Fatalf("GetCompletion disconnected: %v", err)
	}
	if len(res.Tokens) != 0 || res.ReplaceStart != 5 || res.ReplaceEnd != 5 {
		t.Fatalf("expected empty result at end, got %+v", res)
	}
	if agent.calls != 0 {
		t.Fatalf("should not call disconnected agent, got %d calls", agent.calls)
	}

	agent.connected = true
	agent.response = &agentv1.CommandCompletionResponse{Ready: false}
	res, err = comp.GetCompletion(context.Background(), "srv-1", "give ", nil)
	if err != nil {
		t.Fatalf("GetCompletion not ready: %v", err)
	}
	if len(res.Tokens) != 0 || len(res.UsageHints) != 0 {
		t.Fatalf("expected empty result when not ready, got %+v", res)
	}
}
