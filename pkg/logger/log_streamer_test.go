package logger

import (
	"context"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"
)

type fakeLine struct {
	at   time.Time
	text string
}

// Simulates a Docker TTY container log stream
type fakeLogSource struct {
	mu      sync.Mutex
	lines   []fakeLine
	added   chan struct{}
	stopped chan struct{}
}

func newFakeLogSource(lines ...fakeLine) *fakeLogSource {
	return &fakeLogSource{lines: lines, added: make(chan struct{}, 64), stopped: make(chan struct{})}
}

// Closes active follow streams like a stopped container
func (f *fakeLogSource) stop() {
	f.mu.Lock()
	close(f.stopped)
	f.stopped = make(chan struct{})
	f.mu.Unlock()
}

func (f *fakeLogSource) add(text string) {
	f.mu.Lock()
	f.lines = append(f.lines, fakeLine{at: time.Now(), text: text})
	f.mu.Unlock()
	f.added <- struct{}{}
}

func (f *fakeLogSource) ContainerInspect(ctx context.Context, containerID string) (container.InspectResponse, error) {
	return container.InspectResponse{
		ContainerJSONBase: &container.ContainerJSONBase{State: &container.State{StartedAt: time.Now().Add(-time.Hour).Format(time.RFC3339Nano)}},
		Config:            &container.Config{Tty: true},
	}, nil
}

func (f *fakeLogSource) ContainerLogs(ctx context.Context, containerID string, opts container.LogsOptions) (io.ReadCloser, error) {
	render := func(l fakeLine) string {
		if opts.Timestamps {
			return l.at.UTC().Format(time.RFC3339Nano) + " " + l.text + "\n"
		}
		return l.text + "\n"
	}
	since, _ := time.Parse(time.RFC3339Nano, opts.Since)
	f.mu.Lock()
	sent := len(f.lines)
	var backlog strings.Builder
	for _, l := range f.lines {
		if !l.at.Before(since) && opts.Tail != "0" {
			backlog.WriteString(render(l))
		}
	}
	stopped := f.stopped
	f.mu.Unlock()
	if !opts.Follow {
		return io.NopCloser(strings.NewReader(backlog.String())), nil
	}
	pr, pw := io.Pipe()
	go func() {
		defer pw.Close()
		if _, err := io.WriteString(pw, backlog.String()); err != nil {
			return
		}
		for {
			select {
			case <-ctx.Done():
				return
			case <-stopped:
				return
			case <-f.added:
			}
			f.mu.Lock()
			fresh := append([]fakeLine(nil), f.lines[sent:]...)
			sent = len(f.lines)
			f.mu.Unlock()
			for _, l := range fresh {
				if _, err := io.WriteString(pw, render(l)); err != nil {
					return
				}
			}
		}
	}()
	return pr, nil
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(3 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func TestHistoryIsNeverBroadcastAsLive(t *testing.T) {
	old := time.Now().Add(-5 * 24 * time.Hour).UTC().Truncate(time.Microsecond)
	source := newFakeLogSource(
		fakeLine{at: old, text: "[Server thread/INFO]: <Steve> hello from last week"},
		fakeLine{at: old.Add(time.Second), text: "[Server thread/INFO]: <Alex> still last week"},
		fakeLine{at: old.Add(2 * time.Second), text: "[Server thread/INFO]: Stopping server"},
	)
	ls := newLogStreamer(source, New(), 100)

	// Subscribe before streaming starts like a panel restart
	live := ls.Subscribe("srv")
	if err := ls.StartStreaming("srv", "container"); err != nil {
		t.Fatal(err)
	}
	if history := ls.GetLogs("srv", 500); len(history) != 3 || !history[0].Timestamp.AsTime().Equal(old) {
		t.Fatalf("unexpected history: %+v", history)
	}

	source.add("[Server thread/INFO]: <Steve> a fresh line")
	select {
	case entry := <-live:
		if !strings.Contains(entry.Message, "a fresh line") {
			t.Fatalf("old line reached live subscriber: %q", entry.Message)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("fresh line never reached subscriber")
	}
	select {
	case entry := <-live:
		t.Fatalf("unexpected extra live line: %q", entry.Message)
	case <-time.After(100 * time.Millisecond):
	}
	waitFor(t, "fresh line in buffer", func() bool { return len(ls.GetLogs("srv", 500)) == 4 })
}

func TestResumeAfterRestartSkipsDeliveredLines(t *testing.T) {
	source := newFakeLogSource(fakeLine{at: time.Now().Add(-time.Minute), text: "[Server thread/INFO]: before"})
	ls := newLogStreamer(source, New(), 100)
	live := ls.Subscribe("srv")
	if err := ls.StartStreaming("srv", "container"); err != nil {
		t.Fatal(err)
	}
	source.add("[Server thread/INFO]: during")
	select {
	case <-live:
	case <-time.After(3 * time.Second):
		t.Fatal("live line never arrived")
	}

	// Reattaching to the same container must not replay lines
	source.stop()
	stream := ls.getOrCreateStream("srv")
	waitFor(t, "follow to end", func() bool {
		stream.mu.RLock()
		defer stream.mu.RUnlock()
		return !stream.active
	})
	if err := ls.StartStreaming("srv", "container"); err != nil {
		t.Fatal(err)
	}
	select {
	case entry := <-live:
		t.Fatalf("reattach replayed a line: %q", entry.Message)
	case <-time.After(150 * time.Millisecond):
	}
	if n := len(ls.GetLogs("srv", 500)); n != 2 {
		t.Fatalf("buffer holds %d lines after reattach, want 2", n)
	}
}
