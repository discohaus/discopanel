package db

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/discohaus/discopanel/pkg/config"
	v1 "github.com/discohaus/discopanel/pkg/proto/discopanel/v1"
)

// Creates a seeded v2 SQLite database for upgrade testing
func writeV2Database(t *testing.T, extra ...string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "discopanel.db")
	genesis, err := os.ReadFile(filepath.Join("migrations", "20260903094453_genesis_v2.sql"))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	statements := append([]string{
		string(genesis),
		`INSERT INTO servers (id, name, description, mod_loader, mc_version, container_id, status, port, max_players, memory, created_at, updated_at, java_version, docker_image, data_path, detached, auto_start, tps_command)
		 VALUES ('srv-1', 'Survival', 'main world', 'paper', '1.21.1', 'abc123', 'running', 25565, 30, 6144, '2026-05-01 10:00:00+00:00', '2026-06-01 10:00:00+00:00', '21', 'java21', '/app/data/servers/survival_srv-1', false, true, 'tps')`,
		`INSERT INTO servers (id, name, mod_loader, mc_version, status, port, memory, data_path)
		 VALUES ('srv-2', 'Creative', 'vanilla', '1.20.4', 'stopped', 25566, 2048, '/app/data/servers/creative_srv-2')`,
		`INSERT INTO server_configs (id, server_id, motd, difficulty, max_players) VALUES ('cfg-1', 'srv-1', 'Welcome back', 'hard', 30)`,
		`INSERT INTO server_configs (id, server_id, motd) VALUES ('cfg-2', 'srv-2', 'Build things')`,
		`INSERT INTO users (id, username, email, password_hash, auth_provider, is_active) VALUES ('usr-1', 'owner', 'owner@example.com', 'hash', 'local', true)`,
		`INSERT INTO roles (id, name, is_system, is_default) VALUES ('role-admin', 'admin', true, false)`,
		`INSERT INTO user_roles (id, user_id, role_name, source) VALUES ('ur-1', 'usr-1', 'admin', 'local')`,
	}, extra...)
	for _, stmt := range statements {
		if _, err := raw.Exec(stmt); err != nil {
			t.Fatalf("seeding v2 database: %v", err)
		}
	}
	return path
}

func openUpgraded(t *testing.T, path string) *Store {
	t.Helper()
	cfg := &config.Config{}
	cfg.Database.Path = path
	cfg.Database.AutoMigrate = true
	store, err := NewSQLiteStore(cfg)
	if err != nil {
		t.Fatalf("opening a v2 database under v3: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	return store
}

func assertV2DataSurvived(t *testing.T, store *Store) {
	t.Helper()
	ctx := context.Background()
	servers, err := store.ListServers(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(servers) != 2 {
		t.Fatalf("upgrade kept %d servers, want 2", len(servers))
	}
	survival, err := store.GetServer(ctx, "srv-1")
	if err != nil {
		t.Fatalf("server lost in the upgrade: %v", err)
	}
	if survival.Name != "Survival" || survival.McVersion != "1.21.1" || survival.Memory != 6144 || survival.Port != 25565 {
		t.Errorf("server fields changed: name=%q mc=%q memory=%d port=%d", survival.Name, survival.McVersion, survival.Memory, survival.Port)
	}
	if survival.DataPath != "/app/data/servers/survival_srv-1" {
		t.Errorf("data path changed to %q", survival.DataPath)
	}
	if survival.ModLoader != v1.ModLoader_MOD_LOADER_PAPER {
		t.Errorf("mod loader became %v", survival.ModLoader)
	}
	if !survival.AutoStart {
		t.Error("auto start flag was lost")
	}
	props, err := store.GetServerProperties(ctx, "srv-1")
	if err != nil {
		t.Fatalf("server properties missing after the upgrade: %v", err)
	}
	if props.GetMotd() != "Welcome back" {
		t.Errorf("motd became %q", props.GetMotd())
	}
	creative, err := store.GetServer(ctx, "srv-2")
	if err != nil || creative.ModLoader != v1.ModLoader_MOD_LOADER_VANILLA {
		t.Errorf("second server: %v loader=%v", err, creative.GetModLoader())
	}
	user, err := store.GetUser(ctx, "usr-1")
	if err != nil || user.Username != "owner" || !user.IsActive {
		t.Fatalf("user lost or changed: %v %+v", err, user)
	}
	roles, err := store.GetUserRoleNames(ctx, "usr-1")
	if err != nil || len(roles) != 1 || roles[0] != "admin" {
		t.Errorf("admin role lost in the upgrade: %v %v", roles, err)
	}
}

func TestUpgradeFromV2Database(t *testing.T) {
	path := writeV2Database(t)
	store := openUpgraded(t, path)
	assertV2DataSurvived(t, store)

	backups, _ := filepath.Glob(path + ".pre-migrate.*.bak")
	if len(backups) != 1 {
		t.Fatalf("want one pre-migrate backup beside the database, found %v", backups)
	}

	// Reopening should be a no-op with no extra backup
	store.Close()
	again := openUpgraded(t, path)
	assertV2DataSurvived(t, again)
	if backups, _ := filepath.Glob(path + ".pre-migrate.*.bak"); len(backups) != 1 {
		t.Errorf("a second start wrote another backup: %v", backups)
	}
}

func TestUpgradeFromV2DatabaseWithLegacyLeftovers(t *testing.T) {
	// Add legacy columns and tables from older v2 releases
	path := writeV2Database(t,
		"ALTER TABLE servers ADD COLUMN legacy_flag text",
		"UPDATE servers SET legacy_flag = 'x'",
		"CREATE TABLE retired_feature (id text, note text)",
		"INSERT INTO retired_feature VALUES ('1', 'old')",
	)
	store := openUpgraded(t, path)
	assertV2DataSurvived(t, store)

	// Pre-migrate backup preserves dropped legacy tables
	backups, _ := filepath.Glob(path + ".pre-migrate.*.bak")
	if len(backups) != 1 {
		t.Fatalf("want one pre-migrate backup, found %v", backups)
	}
	bak, err := sql.Open("sqlite3", backups[0])
	if err != nil {
		t.Fatal(err)
	}
	defer bak.Close()
	var note string
	if err := bak.QueryRow("SELECT note FROM retired_feature WHERE id = '1'").Scan(&note); err != nil || note != "old" {
		t.Errorf("backup lost the legacy table: %q %v", note, err)
	}
}
