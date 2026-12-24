package mcconsole

import (
	"context"
	"errors"
	"strconv"
	"testing"
)

func TestComposeTokensMalformedNoPanic(t *testing.T) {
	for _, raw := range []string{"", "(", "[", "<", "<x", "()", "[]", "<>", ")", "{", "{}", "(a|)"} {
		_ = composeTokens(raw, false, false)
	}
}

func TestVanillaCompletionRejectsUnsafeInput(t *testing.T) {
	var calls []string
	engine := NewVanillaEngine(CommandFunc(func(ctx context.Context, cmd string) (string, error) {
		calls = append(calls, cmd)
		return "", nil
	}), nil)
	engine.Commands = engine.loadCommandsFromRawHelp("/whitelist (add|remove)")
	engine.expandedPaths["whitelist"] = true

	for _, bad := range []string{"whitelist\nop attacker", "whitelist\rop attacker", "whitelist\x00op"} {
		if _, err := engine.GetPredictions(context.Background(), bad); !errors.Is(err, ErrInvalidCommand) {
			t.Fatalf("expected ErrInvalidCommand for %q, got %v", bad, err)
		}
	}
	for _, unmatched := range []string{"unknowncmd foo bar", "whitelist evilword ", "whitelist a;b "} {
		if _, err := engine.GetPredictions(context.Background(), unmatched); err != nil {
			t.Fatalf("unexpected error for %q: %v", unmatched, err)
		}
	}
	if len(calls) != 0 {
		t.Fatalf("unexpected help lookups: %v", calls)
	}
}

func TestVanillaCompletionCapsLookupsAndCache(t *testing.T) {
	lookups := 0
	responses := map[string]string{
		"help a": "/a b", "help a b": "/a b c", "help a b c": "/a b c d", "help a b c d": "/a b c d e",
	}
	engine := NewVanillaEngine(CommandFunc(func(ctx context.Context, cmd string) (string, error) {
		lookups++
		return responses[cmd], nil
	}), nil)
	engine.Commands = engine.loadCommandsFromRawHelp("/a")

	if _, err := engine.GetPredictions(context.Background(), "a b c d e "); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if lookups != maxHelpLookupsPerRequest {
		t.Fatalf("lookups = %d, want %d", lookups, maxHelpLookupsPerRequest)
	}
	for i := 0; i < maxExpandedPaths+20; i++ {
		rem := maxHelpLookupsPerRequest
		engine.expandPath(context.Background(), []string{"cmd_" + strconv.Itoa(i)}, &rem)
	}
	if len(engine.expandedPaths) != maxExpandedPaths {
		t.Fatalf("expandedPaths = %d, want %d", len(engine.expandedPaths), maxExpandedPaths)
	}
}

func TestPaperHelpPagesBoundedAndCancellable(t *testing.T) {
	calls := 0
	engine := NewPaperEngine(CommandFunc(func(ctx context.Context, cmd string) (string, error) {
		calls++
		return "--------- Help: Index (1/9999) ---------\n/about: version", nil
	}))
	if err := engine.LoadCommands(context.Background()); err != nil || calls != maxPaperHelpPages {
		t.Fatalf("LoadCommands err=%v calls=%d, want %d", err, calls, maxPaperHelpPages)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := engine.LoadCommands(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}
