package services

import (
	"archive/zip"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/discohaus/discopanel/internal/auth"
	v1 "github.com/discohaus/discopanel/pkg/proto/discopanel/v1"
)

func TestCheckBindSources(t *testing.T) {
	data := filepath.Join(t.TempDir(), "servers", "one")
	if err := os.MkdirAll(filepath.Join(data, "world"), 0755); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	// Simulate symlink escaping the server data dir
	if err := os.Symlink(outside, filepath.Join(data, "link")); err != nil {
		t.Fatal(err)
	}
	stored := &v1.VolumeMount{Source: "/mnt/media", Target: "/media", ReadOnly: true}

	cases := []struct {
		name string
		vol  *v1.VolumeMount
		prev []*v1.VolumeMount
		deny bool
	}{
		{"alias root", &v1.VolumeMount{Source: "{{server.data_path}}", Target: "/d"}, nil, false},
		{"alias child", &v1.VolumeMount{Source: "{{server.data_path}}/modules/x", Target: "/d"}, nil, false},
		{"module alias", &v1.VolumeMount{Source: "{{module.data_path}}", Target: "/d"}, nil, false},
		{"path inside server dir", &v1.VolumeMount{Source: filepath.Join(data, "world"), Target: "/w"}, nil, false},
		{"empty source", &v1.VolumeMount{Target: "/d"}, nil, false},
		{"unchanged stored mount", &v1.VolumeMount{Source: "/mnt/media", Target: "/media", ReadOnly: true}, []*v1.VolumeMount{stored}, false},
		{"stored mount made writable", &v1.VolumeMount{Source: "/mnt/media", Target: "/media"}, []*v1.VolumeMount{stored}, true},
		{"host root", &v1.VolumeMount{Source: "/", Target: "/host"}, nil, true},
		{"host root typed bind", &v1.VolumeMount{Source: "/", Target: "/host", Type: "bind"}, nil, true},
		{"host root unknown type", &v1.VolumeMount{Source: "/", Target: "/host", Type: "x"}, nil, true},
		{"host root volume casing", &v1.VolumeMount{Source: "/", Target: "/host", Type: "Volume"}, nil, true},
		{"host root padded volume", &v1.VolumeMount{Source: "/", Target: "/host", Type: " volume "}, nil, true},
		{"named volume", &v1.VolumeMount{Source: "portainer_data", Target: "/p", Type: "volume"}, nil, true},
		{"relative path", &v1.VolumeMount{Source: "servers/one", Target: "/d"}, nil, true},
		{"sibling server dir", &v1.VolumeMount{Source: filepath.Join(filepath.Dir(data), "two"), Target: "/d"}, nil, true},
		{"panel storage alias", &v1.VolumeMount{Source: "{{config.storage.data_dir}}", Target: "/d"}, nil, true},
		{"alias climbing out", &v1.VolumeMount{Source: "{{server.data_path}}/../two", Target: "/d"}, nil, true},
		{"alias with nested alias", &v1.VolumeMount{Source: "{{server.data_path}}/{{server.name}}", Target: "/d"}, nil, true},
		{"alias glued to suffix", &v1.VolumeMount{Source: "{{server.data_path}}-evil", Target: "/d"}, nil, true},
		{"link leading outside", &v1.VolumeMount{Source: filepath.Join(data, "link"), Target: "/d"}, nil, true},
	}
	for _, tc := range cases {
		err := checkBindSources(data, []*v1.VolumeMount{tc.vol}, tc.prev)
		if tc.deny && connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Errorf("%s: want permission denied, got %v", tc.name, err)
		}
		if !tc.deny && err != nil {
			t.Errorf("%s: want allowed, got %v", tc.name, err)
		}
	}

	// Reject absolute paths when no server dir exists
	if err := checkBindSources("", []*v1.VolumeMount{{Source: data, Target: "/d"}}, nil); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Errorf("absolute path without server dir: want permission denied, got %v", err)
	}
}

func TestHostOverridesTracksHostReach(t *testing.T) {
	base := &v1.DockerOverrides{
		Environment: map[string]string{"A": "1"},
		Labels:      map[string]string{"team": "x"},
		SecurityOpt: []string{"no-new-privileges"},
	}
	same := &v1.DockerOverrides{
		Environment: map[string]string{"A": "2"},
		Labels:      map[string]string{"team": "y"},
		SecurityOpt: []string{"no-new-privileges"},
		MemoryLimit: 4096,
	}
	if !hostOverridesEqual(base, same) {
		t.Error("env, label and memory edits must not count as host reaching")
	}

	changes := map[string]*v1.DockerOverrides{
		"privileged":          {SecurityOpt: base.SecurityOpt, Privileged: true},
		"cap_add":             {SecurityOpt: base.SecurityOpt, CapAdd: []string{"SYS_ADMIN"}},
		"devices":             {SecurityOpt: base.SecurityOpt, Devices: []string{"/dev/sda:/dev/sda"}},
		"network_mode":        {SecurityOpt: base.SecurityOpt, NetworkMode: "host"},
		"user":                {SecurityOpt: base.SecurityOpt, User: "0:0"},
		"entrypoint":          {SecurityOpt: base.SecurityOpt, Entrypoint: []string{"/bin/sh"}},
		"command":             {SecurityOpt: base.SecurityOpt, Command: []string{"-c", "id"}},
		"security_opt added":  {SecurityOpt: []string{"no-new-privileges", "seccomp=unconfined"}},
		"security_opt erased": {},
	}
	for name, next := range changes {
		if hostOverridesEqual(base, next) {
			t.Errorf("%s: change must count as host reaching", name)
		}
	}

	// Allow harmless overrides and block privileged on create
	if !hostOverridesEqual(nil, &v1.DockerOverrides{Environment: map[string]string{"A": "1"}}) {
		t.Error("harmless overrides on create must pass")
	}
	if hostOverridesEqual(nil, &v1.DockerOverrides{Privileged: true}) {
		t.Error("privileged on create must count as host reaching")
	}
}

func TestValidateOverrideLabels(t *testing.T) {
	if err := validateOverrideLabels(nil); err != nil {
		t.Errorf("nil overrides: %v", err)
	}
	if err := validateOverrideLabels(&v1.DockerOverrides{Labels: map[string]string{"traefik.enable": "true"}}); err != nil {
		t.Errorf("foreign label: %v", err)
	}
	err := validateOverrideLabels(&v1.DockerOverrides{Labels: map[string]string{"discopanel.server.id": "x"}})
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("reserved label: want invalid argument, got %v", err)
	}
}

func TestIsPlainFileName(t *testing.T) {
	good := []string{"sodium-fabric-0.6.0.jar", "Create 1.21.jar", "a.jar"}
	bad := []string{"", ".", "..", "../x.jar", "../../srv/plugins/x.jar", "mods/x.jar", `..\x.jar`, `C:\x.jar`, "/etc/x.jar", ".hidden.jar", "x\x00.jar", "x\n.jar"}
	for _, n := range good {
		if !isPlainFileName(n) {
			t.Errorf("%q rejected", n)
		}
	}
	for _, n := range bad {
		if isPlainFileName(n) {
			t.Errorf("%q accepted", n)
		}
	}
}

func TestValidateServerDockerOverrides(t *testing.T) {
	ctx := context.Background()
	nonAdmin := &auth.Manager{}

	// Reject unknown log drivers regardless of privilege
	err := validateServerDockerOverrides(ctx, nonAdmin, &v1.DockerOverrides{LogDriver: "custom-exec"}, nil)
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("unknown log driver: want invalid argument, got %v", err)
	}

	// Gate log_driver, labels, and root UID/GID changes behind admin
	denied := map[string]struct {
		next, prev *v1.DockerOverrides
	}{
		"log_driver on create": {next: &v1.DockerOverrides{LogDriver: "journald"}},
		"log_driver changed": {
			prev: &v1.DockerOverrides{LogDriver: "journald"},
			next: &v1.DockerOverrides{LogDriver: "syslog"},
		},
		"labels on create": {next: &v1.DockerOverrides{Labels: map[string]string{"traefik.enable": "true"}}},
		"labels changed": {
			prev: &v1.DockerOverrides{Labels: map[string]string{"team": "a"}},
			next: &v1.DockerOverrides{Labels: map[string]string{"team": "b"}},
		},
		"UID zero":     {next: &v1.DockerOverrides{Environment: map[string]string{"UID": "0"}}},
		"uid lower":    {next: &v1.DockerOverrides{Environment: map[string]string{"uid": "0"}}},
		"GID zero":     {next: &v1.DockerOverrides{Environment: map[string]string{"GID": "0"}}},
		"UID root":     {next: &v1.DockerOverrides{Environment: map[string]string{"UID": "root"}}},
		"GID ROOT":     {next: &v1.DockerOverrides{Environment: map[string]string{"gid": "ROOT"}}},
		"UID negative": {next: &v1.DockerOverrides{Environment: map[string]string{"UID": "-1"}}},
		"UID colon":    {next: &v1.DockerOverrides{Environment: map[string]string{"UID": "0:1000"}}},
	}
	for name, tc := range denied {
		if err := validateServerDockerOverrides(ctx, nonAdmin, tc.next, tc.prev); connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Errorf("%s: want permission denied, got %v", name, err)
		}
	}

	// Allow non-root env edits and unchanged stored privileged values
	allowed := map[string]struct {
		next, prev *v1.DockerOverrides
	}{
		"non-root UID and GID": {
			next: &v1.DockerOverrides{Environment: map[string]string{"UID": "1000", "GID": "1000", "FOO": "bar"}},
		},
		"unchanged stored log_driver and labels": {
			prev: &v1.DockerOverrides{LogDriver: "journald", Labels: map[string]string{"team": "a"}},
			next: &v1.DockerOverrides{LogDriver: "journald", Labels: map[string]string{"team": "a"}, MemoryLimit: 2048},
		},
		"unchanged stored root UID": {
			prev: &v1.DockerOverrides{Environment: map[string]string{"UID": "0", "FOO": "old"}},
			next: &v1.DockerOverrides{Environment: map[string]string{"UID": "0", "FOO": "new"}},
		},
	}
	for name, tc := range allowed {
		if err := validateServerDockerOverrides(ctx, nonAdmin, tc.next, tc.prev); err != nil {
			t.Errorf("%s: want allowed, got %v", name, err)
		}
	}
}

func TestIsSafeExtractFolder(t *testing.T) {
	// Reject dot segments from stripped archive extensions
	for _, archive := range []string{"...zip", "..zip", ".zip", "...tar.gz", "..TAR.GZ", ".tar.gz"} {
		folder := strings.TrimSuffix(archive, filepath.Ext(archive))
		if strings.HasSuffix(strings.ToLower(folder), ".tar") {
			folder = folder[:len(folder)-4]
		}
		if isSafeExtractFolder(folder) {
			t.Errorf("archive %q produced accepted folder %q", archive, folder)
		}
	}
	for _, bad := range []string{"", ".", "..", "a/b", `a\b`, "bad\x00name"} {
		if isSafeExtractFolder(bad) {
			t.Errorf("%q accepted", bad)
		}
	}
	for _, good := range []string{"world", "backup-2026", "my pack"} {
		if !isSafeExtractFolder(good) {
			t.Errorf("%q rejected", good)
		}
	}
}

func TestRestoreBackupAtomicSwap(t *testing.T) {
	data := t.TempDir()
	// Populate existing world with a stale post-backup region file
	for path, body := range map[string]string{
		"world/level.dat":          "after",
		"world/region/r.0.0.mca":   "after",
		"world/region/r.99.99.mca": "stale",
		"server.properties":        "keep",
	} {
		full := filepath.Join(data, filepath.FromSlash(path))
		if err := os.MkdirAll(filepath.Dir(full), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0644); err != nil {
			t.Fatal(err)
		}
	}

	zipPath := filepath.Join(t.TempDir(), "backup.zip")
	zf, err := os.Create(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(zf)
	for name, body := range map[string]string{
		"world/level.dat":        "before",
		"world/region/r.0.0.mca": "before",
	} {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	zf.Close()

	if err := restoreBackupArchive(context.Background(), zipPath, data); err != nil {
		t.Fatalf("restoreBackupArchive failed: %v", err)
	}
	if got, _ := os.ReadFile(filepath.Join(data, "world", "level.dat")); string(got) != "before" {
		t.Fatalf("level.dat = %q, want before", got)
	}
	if _, err := os.Stat(filepath.Join(data, "world", "region", "r.99.99.mca")); !os.IsNotExist(err) {
		t.Fatalf("stale region file survived restore: %v", err)
	}
	if got, _ := os.ReadFile(filepath.Join(data, "server.properties")); string(got) != "keep" {
		t.Fatalf("unrelated file altered: %q", got)
	}
	// Ensure temporary staging and rollback directories were removed
	entries, _ := os.ReadDir(data)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".restore-") {
			t.Fatalf("leftover restore temp dir: %s", e.Name())
		}
	}
}
