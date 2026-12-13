package services

import (
	"archive/zip"
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	storage "github.com/nickheyer/discopanel/internal/db"
)

func buildMrpack(t *testing.T, files map[string]string) *zip.Reader {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, content := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	zr, err := zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
	if err != nil {
		t.Fatal(err)
	}
	return zr
}

func TestReadMrpackIndex(t *testing.T) {
	tests := []struct {
		name       string
		index      string
		wantMC     string
		wantLoader storage.ModLoader
	}{
		{
			name: "fabric",
			index: `{"formatVersion":1,"game":"minecraft","versionId":"1.2.0","name":"Fabric Pack",
				"summary":"A pack","files":[],"dependencies":{"minecraft":"1.20.1","fabric-loader":"0.15.11"}}`,
			wantMC:     "1.20.1",
			wantLoader: storage.ModLoaderFabric,
		},
		{
			name: "neoforge",
			index: `{"formatVersion":1,"game":"minecraft","versionId":"3","name":"Neo Pack",
				"files":[],"dependencies":{"minecraft":"1.21.1","neoforge":"21.1.77"}}`,
			wantMC:     "1.21.1",
			wantLoader: storage.ModLoaderNeoForge,
		},
		{
			name: "forge",
			index: `{"formatVersion":1,"game":"minecraft","versionId":"1","name":"Forge Pack",
				"files":[],"dependencies":{"minecraft":"1.19.2","forge":"43.3.0"}}`,
			wantMC:     "1.19.2",
			wantLoader: storage.ModLoaderForge,
		},
		{
			name: "quilt",
			index: `{"formatVersion":1,"game":"minecraft","versionId":"1","name":"Quilt Pack",
				"files":[],"dependencies":{"minecraft":"1.20.1","quilt-loader":"0.26.0"}}`,
			wantMC:     "1.20.1",
			wantLoader: storage.ModLoaderQuilt,
		},
		{
			name: "no loader",
			index: `{"formatVersion":1,"game":"minecraft","versionId":"1","name":"Vanilla Pack",
				"files":[],"dependencies":{"minecraft":"1.21"}}`,
			wantMC: "1.21",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			zr := buildMrpack(t, map[string]string{
				mrpackIndexFile:          tt.index,
				"overrides/config/a.txt": "x",
			})
			index, err := readMrpackIndex(zr)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got := index.MinecraftVersion(); got != tt.wantMC {
				t.Errorf("MinecraftVersion() = %q, want %q", got, tt.wantMC)
			}
			loader, ok := index.ModLoader()
			if tt.wantLoader == "" {
				if ok {
					t.Errorf("ModLoader() = %q, want none", loader)
				}
			} else if !ok || loader != tt.wantLoader {
				t.Errorf("ModLoader() = %q, %v, want %q", loader, ok, tt.wantLoader)
			}
		})
	}
}

func TestReadMrpackIndexErrors(t *testing.T) {
	tests := []struct {
		name    string
		files   map[string]string
		wantErr string
	}{
		{"missing index", map[string]string{"manifest.json": "{}"}, "no modrinth.index.json"},
		{"nested index only", map[string]string{"pack/modrinth.index.json": "{}"}, "no modrinth.index.json"},
		{"invalid json", map[string]string{mrpackIndexFile: "{nope"}, "invalid modrinth.index.json"},
		{"missing name", map[string]string{mrpackIndexFile: `{"dependencies":{"minecraft":"1.20.1"}}`}, "missing name"},
		{"missing minecraft", map[string]string{mrpackIndexFile: `{"name":"x","dependencies":{"fabric-loader":"0.15.0"}}`}, "missing minecraft"},
		{"other game", map[string]string{mrpackIndexFile: `{"name":"x","game":"terraria","dependencies":{"minecraft":"1.20.1"}}`}, "unsupported game"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := readMrpackIndex(buildMrpack(t, tt.files))
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("error = %v, want containing %q", err, tt.wantErr)
			}
		})
	}
}

func TestIsMrpackPath(t *testing.T) {
	for name, want := range map[string]bool{
		"pack.mrpack":                      true,
		"Pack.MRPACK":                      true,
		"/data/modpacks/manual/abc.mrpack": true,
		"pack.zip":                         false,
		"pack.mrpack.zip":                  false,
		"/data/modpacks/manual/abc.zip":    false,
	} {
		if got := isMrpackPath(name); got != want {
			t.Errorf("isMrpackPath(%q) = %v, want %v", name, got, want)
		}
	}
}

func TestInstallManualMrpack(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "upload.mrpack")
	if err := os.WriteFile(src, []byte("mrpack-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	dataPath := filepath.Join(dir, "server")
	if err := os.Mkdir(dataPath, 0o755); err != nil {
		t.Fatal(err)
	}

	cfg := &storage.ServerConfig{}
	if err := installManualMrpack(src, dataPath, cfg); err != nil {
		t.Fatalf("installManualMrpack: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(dataPath, "modpack.mrpack"))
	if err != nil || string(got) != "mrpack-bytes" {
		t.Fatalf("copied file = %q, %v", got, err)
	}
	if cfg.ModrinthModpack == nil || *cfg.ModrinthModpack != "/data/modpack.mrpack" {
		t.Fatalf("ModrinthModpack = %v, want /data/modpack.mrpack", cfg.ModrinthModpack)
	}
	if cfg.CFModpackZip != nil {
		t.Fatalf("CFModpackZip should not be set for .mrpack")
	}

	if err := installManualMrpack(filepath.Join(dir, "missing.mrpack"), dataPath, &storage.ServerConfig{}); err == nil {
		t.Fatal("expected error for missing source file")
	}
}
