package provisioner

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/discohaus/discopanel/internal/netguard"
	"github.com/discohaus/discopanel/pkg/config"
	"github.com/discohaus/discopanel/pkg/hub"
	"github.com/discohaus/discopanel/pkg/logger"
)

// Allow loopback test servers except in guard tests
func TestMain(m *testing.M) {
	downloadClient.Transport = hub.Transport(nil)
	os.Exit(m.Run())
}

func testProvisioner(t *testing.T) *Provisioner {
	t.Helper()
	cfg := &config.Config{}
	cfg.Storage.DataDir = t.TempDir()
	cfg.Server.UserAgent = "discobench-test"
	return &Provisioner{cfg: cfg, log: logger.New()}
}

func configureIndexForTest(t *testing.T, indexURL string) {
	t.Helper()
	settings := hub.Settings{SupportBase: hub.DefaultSupportBase, IndexBase: indexURL, IndexEnabled: true, InstallID: "0123456789abcdef0123456789abcdef"}
	if err := hub.Configure(settings); err != nil {
		t.Fatalf("configure: %v", err)
	}
	t.Cleanup(func() {
		hub.Configure(hub.Settings{SupportBase: hub.DefaultSupportBase, IndexBase: hub.DefaultIndexBase})
	})
}

func TestDownloadRefusesPanelHostAddresses(t *testing.T) {
	t.Setenv("HTTP_PROXY", "")
	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("http_proxy", "")
	t.Setenv("https_proxy", "")
	unguarded := downloadClient.Transport
	downloadClient.Transport = hub.Transport(netguard.NewTransport(true))
	t.Cleanup(func() { downloadClient.Transport = unguarded })

	payload := []byte("jar bytes")
	var hits atomic.Int32
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Write(payload)
	}))
	defer local.Close()

	p := testProvisioner(t)
	// Reject loopback URLs from pack manifests or custom settings
	err := p.downloadOnce(t.Context(), local.URL+"/server.jar", filepath.Join(t.TempDir(), "a.jar"), nil, nil, nil)
	if !errors.Is(err, netguard.ErrBlockedAddress) {
		t.Fatalf("loopback download: want blocked address, got %v", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("blocked download still reached the listener %d times", hits.Load())
	}

	// Allow loopback downloads targeting the configured hub index
	configureIndexForTest(t, local.URL)
	dest := filepath.Join(t.TempDir(), "b.jar")
	if err := p.downloadOnce(t.Context(), local.URL+"/server.jar", dest, nil, nil, nil); err != nil {
		t.Fatalf("index download on loopback: %v", err)
	}
	if got, _ := os.ReadFile(dest); string(got) != string(payload) {
		t.Fatalf("index download wrote %q", got)
	}
}

func TestJoinDataRefusesLinksLeavingTheServer(t *testing.T) {
	data := filepath.Join(t.TempDir(), "server")
	outside := t.TempDir()
	if err := os.MkdirAll(filepath.Join(data, "config"), 0755); err != nil {
		t.Fatal(err)
	}
	// Deep symlink chain escaping the server directory
	prev := outside
	for i := range 40 {
		name := filepath.Join(data, "l"+string(rune('a'+i%26))+string(rune('a'+i/26)))
		if err := os.Symlink(prev, name); err != nil {
			t.Fatal(err)
		}
		prev = name
	}
	if err := os.Symlink(prev, filepath.Join(data, "mods")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("config", filepath.Join(data, "settings")); err != nil {
		t.Fatal(err)
	}

	dest := joinData(data, "mods/evil.jar")
	if err := os.MkdirAll(filepath.Dir(dest), 0755); err == nil {
		t.Fatalf("directory for an escaping path was created at %q", filepath.Dir(dest))
	}
	if err := os.WriteFile(dest, []byte("x"), 0644); err == nil {
		t.Fatalf("write through an escaping link succeeded at %q", dest)
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Fatalf("something was written outside the server: %v", entries)
	}

	// Symlinks staying inside the server directory remain allowed
	if got, want := joinData(data, "settings/a.toml"), filepath.Join(data, "settings", "a.toml"); got != want {
		t.Errorf("inner link path changed: got %q want %q", got, want)
	}
	if got, want := joinData(data, "../../etc/passwd"), filepath.Join(data, "passwd"); got != want {
		t.Errorf("traversal collapse changed: got %q want %q", got, want)
	}
}

func TestFetchServerIconBlocksLoopback(t *testing.T) {
	t.Setenv("HTTP_PROXY", "")
	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("http_proxy", "")
	t.Setenv("https_proxy", "")

	var hits atomic.Int32
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer local.Close()

	if _, err := FetchServerIcon(t.Context(), "test-agent", local.URL+"/icon.png"); !errors.Is(err, netguard.ErrBlockedAddress) {
		t.Fatalf("loopback icon fetch: want blocked address, got %v", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("blocked icon fetch reached local listener %d times", hits.Load())
	}
	if _, err := FetchServerIcon(t.Context(), "test-agent", "file:///etc/passwd"); err == nil {
		t.Error("non-http icon URL should fail")
	}
}

func TestSafePlainFilename(t *testing.T) {
	if got, err := safePlainFilename("sodium-0.6.0.jar"); err != nil || got != "sodium-0.6.0.jar" {
		t.Errorf("valid filename rejected: %q %v", got, err)
	}
	for _, bad := range []string{"", ".", "..", ".hidden.jar", "../evil.jar", "mods/a.jar", `..\a.jar`, "a\x00.jar"} {
		if _, err := safePlainFilename(bad); err == nil {
			t.Errorf("unsafe filename %q accepted", bad)
		}
	}
}
