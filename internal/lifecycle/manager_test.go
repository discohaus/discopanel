package lifecycle

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	storage "github.com/discohaus/discopanel/internal/db"
	"github.com/discohaus/discopanel/pkg/config"
	"github.com/discohaus/discopanel/pkg/logger"
    v1 "github.com/discohaus/discopanel/pkg/proto/discopanel/v1"
    "github.com/discohaus/discopanel/pkg/runtimespec"
)

func testManager(t *testing.T) *Manager {
	t.Helper()
	cfg := &config.Config{}
	cfg.Database.Path = filepath.Join(t.TempDir(), "lifecycle.db")
	cfg.Database.AutoMigrate = true
	store, err := storage.NewSQLiteStore(cfg)
	if err != nil {
		t.Fatalf("store open failed %v", err)
	}
	t.Cleanup(func() { store.Close() })
	return NewManager(store, nil, nil, nil, nil, nil, cfg, nil, logger.New())
}

func TestTransitionGateRejectsOverlap(t *testing.T) {
	m := testManager(t)

	started := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- m.transition("srv", "start", func() error {
			close(started)
			<-release
			return nil
		})
	}()
	<-started

	err := m.transition("srv", "stop", func() error {
		t.Error("overlapping transition must never run")
		return nil
	})
	if err == nil || !strings.Contains(err.Error(), "start") {
		t.Fatalf("busy error must name the running kind, got %v", err)
	}
	if !m.IsStarting("srv") {
		t.Fatal("start must report as in flight")
	}

	// Independent servers can transition concurrently
	if err := m.transition("other", "stop", func() error { return nil }); err != nil {
		t.Fatalf("other server must transition freely, got %v", err)
	}

	close(release)
	if err := <-done; err != nil {
		t.Fatalf("held transition failed %v", err)
	}
	if m.IsStarting("srv") {
		t.Fatal("gate must clear after completion")
	}
	if err := m.transition("srv", "stop", func() error { return nil }); err != nil {
		t.Fatalf("gate must free after completion, got %v", err)
	}

	// Errors still release the transition gate
	boom := errors.New("boom")
	if err := m.transition("srv", "start", func() error { return boom }); !errors.Is(err, boom) {
		t.Fatalf("transition must surface fn error, got %v", err)
	}
	if m.IsStarting("srv") {
		t.Fatal("failed transition must clear the gate")
	}
	if err := m.transition("srv", "restart", func() error { return nil }); err != nil {
		t.Fatalf("gate must free after failure, got %v", err)
	}
}

func TestTransitionGateSerializes(t *testing.T) {
	m := testManager(t)

	var active, overlapped, ran int32
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = m.transition("srv", "stop", func() error {
				if atomic.AddInt32(&active, 1) > 1 {
					atomic.StoreInt32(&overlapped, 1)
				}
				time.Sleep(time.Millisecond)
				atomic.AddInt32(&ran, 1)
				atomic.AddInt32(&active, -1)
				return nil
			})
		}()
	}
	wg.Wait()
	if atomic.LoadInt32(&overlapped) != 0 {
		t.Fatal("two transitions ran concurrently")
	}
	if atomic.LoadInt32(&ran) == 0 {
		t.Fatal("no transition ever ran")
	}
}

func TestStopIntentLifecycle(t *testing.T) {
	m := testManager(t)

	if src := m.StopRequestedBy("srv"); src != "" {
		t.Fatalf("fresh server must have no intent, got %q", src)
	}
	m.setStopIntent("srv", "autostop")
	if src := m.StopRequestedBy("srv"); src != "autostop" {
		t.Fatalf("intent lost, got %q", src)
	}
	// Start clears stop intent before loading the server row
	if err := m.Start(context.Background(), "srv"); err == nil {
		t.Fatal("start without a row must fail")
	}
	if src := m.StopRequestedBy("srv"); src != "" {
		t.Fatalf("start must clear the intent, got %q", src)
	}
}

func TestWriteAgentSpecRevokesAndRotates(t *testing.T) {
    m := testManager(t)
    ctx := t.Context()
    m.cfg.Docker.AgentURL = "http://localhost:8080"
    server := &v1.Server{Id:"agent", Name:"agent", DataPath:t.TempDir()}
    if err := m.store.CreateServer(ctx, server); err != nil { t.Fatal(err) }
    if err := m.writeAgentSpec(ctx, server, nil); err != nil { t.Fatal(err) }
    spec, err := runtimespec.ReadAgentSpec(server.DataPath)
    if err != nil || !spec.GetEnabled() || spec.GetToken() == "" { t.Fatalf("missing enabled spec: %v", err) }
    stale := server.AgentTokenHash
    if stale == "" { t.Fatal("missing hash") }
    if err := m.writeAgentSpec(ctx, server, &v1.ServerProperties{EnableAgent: new(false)}); err != nil { t.Fatal(err) }
    row, err := m.store.GetServer(ctx, server.Id)
    if err != nil || row.AgentTokenHash != "" || server.AgentTokenHash != "" { t.Fatalf("hash not revoked: %v", err) }
    spec, err = runtimespec.ReadAgentSpec(server.DataPath)
    if err != nil || spec.GetEnabled() || spec.GetToken() != "" { t.Fatalf("disabled spec still active: %v", err) }
    if err := m.writeAgentSpec(ctx, server, nil); err != nil { t.Fatal(err) }
    if server.AgentTokenHash == "" || server.AgentTokenHash == stale { t.Fatal("token not rotated") }
}
