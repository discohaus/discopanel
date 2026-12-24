package command

import (
	"context"
	"errors"
	"sync"
	"testing"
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

func TestEngineCacheLockAndRemoveRaceFree(t *testing.T) {
	cache := NewEngineCache()
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			unlock := cache.Lock("srv-1")
			cache.SetEngine("srv-1", nil)
			unlock()
		}()
		go func() {
			defer wg.Done()
			cache.RemoveEngine("srv-1")
		}()
	}
	wg.Wait()

	cache.mu.Lock()
	defer cache.mu.Unlock()
	if len(cache.locks) != 0 {
		t.Fatalf("leaked locks: %d", len(cache.locks))
	}
}
