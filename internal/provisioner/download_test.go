package provisioner

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/discohaus/discopanel/internal/netguard"
	"github.com/discohaus/discopanel/pkg/hub"
)

func TestDownloadRedirects(t *testing.T) {
	// ProxyFromEnvironment caches its first lookup. Run with a fresh cache
	// so the public URL can be served entirely by a local test proxy.
	if os.Getenv("DISCOPANEL_TEST_DOWNLOAD_PROXY") == "" {
		proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Host != "downloads.example" || r.Header.Get(hub.InstallIDHeader) != "" {
				t.Errorf("unexpected proxied request to %s with headers %v", r.Host, r.Header)
			}
			w.Write([]byte("public"))
		}))
		defer proxy.Close()
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestDownloadRedirects$")
		cmd.Env = append(os.Environ(), "DISCOPANEL_TEST_DOWNLOAD_PROXY=1", "HTTP_PROXY="+proxy.URL,
			"NO_PROXY=", "no_proxy=", "REQUEST_METHOD=")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("download redirects: %v\n%s", err, out)
		}
		return
	}

	// TestMain normally disables the dial guard for local fixtures.
	downloadClient.Transport = hub.Transport(netguard.NewTransport(true))
	var hits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
	}))
	defer target.Close()

	index := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/local":
			http.Redirect(w, r, target.URL, http.StatusFound)
		case "/public":
			http.Redirect(w, r, "http://downloads.example/file", http.StatusFound)
		case "/same":
			http.Redirect(w, r, "/file", http.StatusFound)
		case "/loop":
			http.Redirect(w, r, "/loop", http.StatusFound)
		default:
			w.Write([]byte("hub"))
		}
	}))
	defer index.Close()
	configureIndexForTest(t, index.URL)
	p := testProvisioner(t)
	download := func(raw string) (string, error) {
		dest := filepath.Join(t.TempDir(), "server.jar")
		if err := p.downloadOnce(t.Context(), raw, dest, nil, nil, nil); err != nil {
			return "", err
		}
		data, err := os.ReadFile(dest)
		return string(data), err
	}
	for raw, want := range map[string]string{
		index.URL + "/file":             "hub",
		index.URL + "/same":             "hub",
		index.URL + "/public":           "public",
		"http://downloads.example/file": "public",
	} {
		if got, err := download(raw); err != nil || got != want {
			t.Errorf("%s: got %q, %v, want %q", raw, got, err, want)
		}
	}
	if _, err := download(index.URL + "/local"); !errors.Is(err, netguard.ErrBlockedAddress) || hits.Load() != 0 {
		t.Errorf("hub redirect to loopback: err=%v hits=%d", err, hits.Load())
	}
	if _, err := download(index.URL + "/loop"); err == nil || !strings.Contains(err.Error(), "stopped after 10 redirects") {
		t.Errorf("redirect limit: %v", err)
	}
}
