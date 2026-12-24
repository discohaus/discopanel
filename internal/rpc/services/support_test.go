package services

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	storage "github.com/discohaus/discopanel/internal/db"
	"github.com/discohaus/discopanel/pkg/config"
	v1 "github.com/discohaus/discopanel/pkg/proto/discopanel/v1"
)

func mustOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestScrubDatabaseCopy(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "panel.db")
	cfg := &config.Config{}
	cfg.Database.Path = dbPath
	cfg.Database.AutoMigrate = true

	store, err := storage.NewSQLiteStore(cfg)
	mustOK(t, err)
	ctx := context.Background()

	mustOK(t, store.CreateServer(ctx, &v1.Server{
		Id: "srv-1", Name: "alpha", ModLoader: v1.ModLoader_MOD_LOADER_PAPER,
		McVersion: "1.21", Status: v1.ServerStatus_SERVER_STATUS_STOPPED, DataPath: t.TempDir(),
		DockerOverrides: &v1.DockerOverrides{
			NetworkMode: "bridge", MemoryLimit: 2048,
			Environment: map[string]string{"API_SECRET": "s3cr3t-env", "FOO": "bar-val"},
		},
	}))
	mustOK(t, store.CreateModuleTemplate(ctx, &v1.ModuleTemplate{
		Id: "tpl-1", Name: "bot", Type: v1.ModuleTemplateType_MODULE_TEMPLATE_TYPE_CUSTOM, DockerImage: "alpine:latest",
	}))
	mustOK(t, store.CreateModule(ctx, &v1.Module{
		Id: "mod-1", Name: "bot-1", ServerId: "srv-1", TemplateId: "tpl-1",
		KeyPem:       "-----BEGIN PRIVATE KEY-----\nsuper-secret-pem\n-----END PRIVATE KEY-----",
		EnvOverrides: map[string]string{"DISCORD_TOKEN": "discord-tok-secret", "PORT": "8210"},
	}))
	mustOK(t, store.CreateScheduledTask(ctx, &v1.ScheduledTask{
		Id: "task-1", ServerId: "srv-1", Name: "notify",
		TaskType: v1.TaskType_TASK_TYPE_WEBHOOK, Schedule: v1.ScheduleType_SCHEDULE_TYPE_EVENT,
		WebhookConfig: &v1.WebhookTaskConfig{
			Url:     "https://user:pass@discord.com/api/webhooks/123/webhook-tok-999?wait=true",
			Secret:  "hmac-secret-val",
			Headers: map[string]string{"Authorization": "Bearer-auth-xyz", "X-Custom": "hdr-val"},
		},
	}))
	mustOK(t, store.Close())

	mustOK(t, scrubDatabaseCopy(dbPath))

	raw, err := os.ReadFile(dbPath)
	mustOK(t, err)
	for _, s := range []string{"super-secret-pem", "discord-tok-secret", "s3cr3t-env", "hmac-secret-val", "Bearer-auth-xyz", "user:pass", "webhook-tok-999"} {
		if bytes.Contains(raw, []byte(s)) {
			t.Errorf("scrubbed database still contains %q", s)
		}
	}

	checkStore, err := storage.NewSQLiteStore(cfg)
	mustOK(t, err)
	defer checkStore.Close()

	mod, err := checkStore.GetModule(ctx, "mod-1")
	mustOK(t, err)
	if mod.KeyPem != "" || mod.EnvOverrides["DISCORD_TOKEN"] != "[REDACTED]" || mod.EnvOverrides["PORT"] != "[REDACTED]" {
		t.Errorf("module not scrubbed: key=%q env=%v", mod.KeyPem, mod.EnvOverrides)
	}
	srv, err := checkStore.GetServer(ctx, "srv-1")
	mustOK(t, err)
	if srv.DockerOverrides.GetNetworkMode() != "bridge" || srv.DockerOverrides.GetMemoryLimit() != 2048 ||
		srv.DockerOverrides.GetEnvironment()["API_SECRET"] != "[REDACTED]" || srv.DockerOverrides.GetEnvironment()["FOO"] != "[REDACTED]" {
		t.Errorf("docker overrides not scrubbed: %+v", srv.DockerOverrides)
	}
	var webhookRaw string
	mustOK(t, checkStore.DB().Raw("SELECT webhook_config FROM scheduled_tasks WHERE id = ?", "task-1").Scan(&webhookRaw).Error)
	var hook map[string]any
	mustOK(t, json.Unmarshal([]byte(webhookRaw), &hook))
	hdrs, _ := hook["headers"].(map[string]any)
	if hook["secret"] != "[REDACTED]" || hook["url"] != "https://discord.com/[REDACTED]" || hdrs["Authorization"] != "[REDACTED]" || hdrs["X-Custom"] != "[REDACTED]" {
		t.Errorf("webhook config not scrubbed: %v", hook)
	}
}

func TestAddRootFileToTarRefusesSymlinks(t *testing.T) {
	outside := t.TempDir()
	secretFile := filepath.Join(outside, "latest.log")
	mustOK(t, os.WriteFile(secretFile, []byte("host-secret"), 0600))

	// Allow regular latest.log inside server data path
	okDir := t.TempDir()
	mustOK(t, os.MkdirAll(filepath.Join(okDir, "logs"), 0755))
	mustOK(t, os.WriteFile(filepath.Join(okDir, "logs", "latest.log"), []byte("server started\n"), 0644))
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	mustOK(t, addRootFileToTar(tw, okDir, "logs/latest.log", "servers/a/latest.log"))
	mustOK(t, tw.Close())
	if !strings.Contains(buf.String(), "server started") {
		t.Error("regular latest.log missing from tar")
	}

	// Refuse symlinked latest.log and symlinked logs directory
	linkFileDir, linkLogsDir := t.TempDir(), t.TempDir()
	mustOK(t, os.MkdirAll(filepath.Join(linkFileDir, "logs"), 0755))
	mustOK(t, os.Symlink(secretFile, filepath.Join(linkFileDir, "logs", "latest.log")))
	mustOK(t, os.Symlink(outside, filepath.Join(linkLogsDir, "logs")))
	for name, rootDir := range map[string]string{"file symlink": linkFileDir, "dir symlink": linkLogsDir} {
		buf.Reset()
		if err := addRootFileToTar(tar.NewWriter(&buf), rootDir, "logs/latest.log", "servers/x/latest.log"); err == nil {
			t.Errorf("%s must be rejected", name)
		}
		if strings.Contains(buf.String(), "host-secret") {
			t.Errorf("%s leaked outside secret into tar", name)
		}
	}
}
