package command

import (
	"context"
	"errors"
	"testing"

	"github.com/discohaus/discopanel/pkg/logger"
)

func TestSenderRejectsControlCharacters(t *testing.T) {
	sender := &Sender{}
	for _, bad := range []string{"help\nop attacker", "help\rop attacker", "help\x00op"} {
		if _, err := sender.Run(context.Background(), "srv-1", bad, true); !errors.Is(err, ErrInvalidCommand) {
			t.Fatalf("Run(%q) err = %v, want ErrInvalidCommand", bad, err)
		}
		if _, err := sender.SendCommand(context.Background(), "srv-1", bad); !errors.Is(err, ErrInvalidCommand) {
			t.Fatalf("Sender.SendCommand(%q) err = %v, want ErrInvalidCommand", bad, err)
		}
		if _, err := SendCommand(context.Background(), "127.0.0.1", 25575, "pw", bad); !errors.Is(err, ErrInvalidCommand) {
			t.Fatalf("SendCommand(%q) err = %v, want ErrInvalidCommand", bad, err)
		}
	}
}

func TestCompletionRejectsControlCharacters(t *testing.T) {
	comp := NewCompletion(logger.New())
	agent := &completionAgentStub{connected: true}
	comp.SetAgent(agent)
	for _, bad := range []string{"help\nop attacker", "help\rop attacker", "help\x00op"} {
		if _, err := comp.GetCompletion(context.Background(), "srv-1", bad, nil); !errors.Is(err, ErrInvalidCommand) {
			t.Fatalf("GetCompletion(%q) err = %v, want ErrInvalidCommand", bad, err)
		}
	}
	if agent.calls != 0 {
		t.Fatalf("expected invalid commands to be rejected before calling agent, got %d calls", agent.calls)
	}
}
