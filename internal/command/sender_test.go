package command

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/discohaus/discopanel/internal/db"
	"github.com/discohaus/discopanel/pkg/config"
	v1 "github.com/discohaus/discopanel/pkg/proto/discopanel/v1"
)

type recordingConsole struct {
	ConsoleAgent
	lines []string
	err   error
}

func (a *recordingConsole) Connected(string) bool { return true }
func (a *recordingConsole) SendConsole(_ context.Context, _ string, line string) error {
	a.lines = append(a.lines, line)
	return a.err
}

func TestSparkUsesConsoleWithRCONEnabled(t *testing.T) {
	cfg := &config.Config{}
	cfg.Database.Path = filepath.Join(t.TempDir(), "sender.db")
	cfg.Database.AutoMigrate = true
	store, err := db.NewSQLiteStore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	ctx := context.Background()
	server := &v1.Server{Id: "spark", Name: "spark", ContainerId: "container", DataPath: t.TempDir()}
	if err := store.CreateServer(ctx, server); err != nil {
		t.Fatal(err)
	}
	props, err := store.GetServerProperties(ctx, server.Id)
	if err != nil {
		t.Fatal(err)
	}
	enabled := true
	props.EnableRcon = &enabled
	if err := store.UpdateServerProperties(ctx, props); err != nil {
		t.Fatal(err)
	}

	sender := NewSender(store, nil, &config.Config{Minecraft: config.MinecraftConfig{AsyncCommands: []string{"spark"}}})
	agent := &recordingConsole{}
	sender.SetAgent(agent)
	output, err := sender.SendCommand(ctx, server.Id, "spark tps")
	if err != nil || output != "" || len(agent.lines) != 1 || agent.lines[0] != "spark tps" {
		t.Fatalf("output %q, error %v, console %q", output, err, agent.lines)
	}

	agent.err = errors.New("agent disconnected")
	_, err = sender.SendCommand(ctx, server.Id, "/spark profiler start")
	if !errors.Is(err, agent.err) || len(agent.lines) != 2 || agent.lines[1] != "spark profiler start" {
		t.Fatalf("error %v, console %q", err, agent.lines)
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
