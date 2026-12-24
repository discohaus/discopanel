package provisioner

import (
	"archive/zip"
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	storage "github.com/discohaus/discopanel/internal/db"
	"github.com/discohaus/discopanel/pkg/config"
	"github.com/discohaus/discopanel/pkg/logger"
	"github.com/discohaus/discopanel/pkg/minecraft"
	v1 "github.com/discohaus/discopanel/pkg/proto/discopanel/v1"
)

func testStore(t *testing.T) *storage.Store {
	t.Helper()
	cfg := &config.Config{}
	cfg.Database.Path = filepath.Join(t.TempDir(), "test.db")
	cfg.Database.AutoMigrate = true
	store, err := storage.NewSQLiteStore(cfg)
	if err != nil {
		t.Fatalf("store open failed %v", err)
	}
	t.Cleanup(func() { store.Close() })
	return store
}

func writeClientJar(t *testing.T, dir, name, manifest string) {
	t.Helper()
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	f, err := w.Create("fabric.mod.json")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write([]byte(manifest)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), buf.Bytes(), 0644); err != nil {
		t.Fatal(err)
	}
}

func TestEnsureGatesEULABeforeInstall(t *testing.T) {
	cfg := &config.Config{}
	cfg.Storage.DataDir = t.TempDir()
	p := New(nil, nil, cfg, nil, logger.New())
	server := &v1.Server{Id: "s1", Name: "s1", DataPath: t.TempDir(), ModLoader: v1.ModLoader_MOD_LOADER_VANILLA, McVersion: "1.21.1"}

	_, err := p.Ensure(context.Background(), server, &v1.ServerProperties{})
	if err == nil || !strings.Contains(err.Error(), "EULA") {
		t.Fatalf("expected EULA gate before install, got %v", err)
	}
}

func TestDisableClientOnlyModsKeepsDeps(t *testing.T) {
	dataPath := t.TempDir()
	modsDir := filepath.Join(dataPath, "mods")
	writeClientJar(t, modsDir, "clientmod.jar", `{"id":"clientmod","environment":"client"}`)
	writeClientJar(t, modsDir, "servermod.jar", `{"id":"servermod","environment":"*"}`)
	writeClientJar(t, modsDir, "keepme.jar", `{"id":"keepme","environment":"client"}`)
	writeClientJar(t, modsDir, "athena.jar", `{"id":"athena","version":"4.0.0","environment":"*"}`)
	writeClientJar(t, modsDir, "chipped.jar", `{"id":"chipped","version":"4.0.2","environment":"*","depends":{"athena":">=4.0.0"}}`)
	writeClientJar(t, modsDir, "shaders.jar", `{"id":"shaders","version":"1.0.0","environment":"*"}`)

	p := &Provisioner{log: logger.New(), store: testStore(t)}
	server := &v1.Server{DataPath: dataPath, ModLoader: v1.ModLoader_MOD_LOADER_MODRINTH}
	p.disableClientOnlyMods(context.Background(), server, []string{"keepme"}, []string{"athena.jar", "shaders.jar"})

	// Pack client flags must not mutate the shared scan cache
	for _, meta := range minecraft.ScanModsDir(modsDir) {
		if meta.FileName == "athena.jar" && meta.ClientOnly {
			t.Fatal("pack flag poisoned shared mod scan cache")
		}
	}

	for _, disabled := range []string{"clientmod.jar", "shaders.jar"} {
		if fileExists(filepath.Join(modsDir, disabled)) {
			t.Fatalf("%s should be disabled", disabled)
		}
		if !fileExists(filepath.Join(modsDir+"_disabled", disabled)) {
			t.Fatalf("%s missing from disabled dir", disabled)
		}
	}
	for _, kept := range []string{"servermod.jar", "keepme.jar", "athena.jar", "chipped.jar"} {
		if !fileExists(filepath.Join(modsDir, kept)) {
			t.Fatalf("%s must stay enabled", kept)
		}
	}
}

func TestSweepRespectsUserModChoices(t *testing.T) {
	dataPath := t.TempDir()
	modsDir := filepath.Join(dataPath, "mods")
	writeClientJar(t, modsDir, "clientmod.jar", `{"id":"clientmod","environment":"client"}`)
	writeClientJar(t, modsDir, "unwanted.jar", `{"id":"unwanted","environment":"*"}`)

	ctx := context.Background()
	store := testStore(t)
	server := &v1.Server{Id: "srv1", Name: "srv1", DataPath: dataPath, ModLoader: v1.ModLoader_MOD_LOADER_MODRINTH}
	if err := store.CreateServer(ctx, server); err != nil {
		t.Fatalf("server create failed %v", err)
	}
	rows := []*v1.Mod{
		{Id: "m1", ServerId: "srv1", FileName: "clientmod.jar", DisplayName: "clientmod", Enabled: true},
		{Id: "m2", ServerId: "srv1", FileName: "unwanted.jar", DisplayName: "unwanted", Enabled: false},
	}
	for _, row := range rows {
		if err := store.SaveModChoice(ctx, row); err != nil {
			t.Fatalf("mod choice save failed %v", err)
		}
	}

	p := &Provisioner{log: logger.New(), store: store}
	p.disableClientOnlyMods(ctx, server, nil, nil)

	if !fileExists(filepath.Join(modsDir, "clientmod.jar")) {
		t.Fatal("user enabled jar must survive the sweep")
	}
	if fileExists(filepath.Join(modsDir, "unwanted.jar")) || !fileExists(filepath.Join(modsDir+"_disabled", "unwanted.jar")) {
		t.Fatal("user disabled jar must move to disabled dir")
	}
}

func TestSweepStalePackFilesSparesProtected(t *testing.T) {
	dataPath := t.TempDir()
	for _, rel := range []string{
		"mods/old.jar", "mods_disabled/old.jar", "mods/keep.jar", "config/gone.cfg",
		"world/level.dat", "world/region/r.0.0.mca", "server.properties", ".discopanel/manifest.json",
	} {
		full := filepath.Join(dataPath, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte("x"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	previous := []string{"mods/old.jar", "mods/keep.jar", "config/gone.cfg", "world/region/r.0.0.mca", "server.properties", ".discopanel/manifest.json"}
	p := New(nil, nil, &config.Config{}, nil, logger.New())
	p.sweepStalePackFiles(context.Background(), &v1.Server{Id: "s1", Name: "s1", DataPath: dataPath}, previous, []string{"mods/keep.jar"})

	for _, swept := range []string{"mods/old.jar", "mods_disabled/old.jar", "config/gone.cfg"} {
		if fileExists(filepath.Join(dataPath, filepath.FromSlash(swept))) {
			t.Fatalf("%s should have been swept", swept)
		}
	}
	for _, kept := range []string{"mods/keep.jar", "world/region/r.0.0.mca", "server.properties", ".discopanel/manifest.json"} {
		if !fileExists(filepath.Join(dataPath, filepath.FromSlash(kept))) {
			t.Fatalf("%s must survive the sweep", kept)
		}
	}
}
