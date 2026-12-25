package services

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"connectrpc.com/connect"
	storage "github.com/discohaus/discopanel/internal/db"
	"github.com/discohaus/discopanel/internal/metrics"
	"github.com/discohaus/discopanel/pkg/config"
	"github.com/discohaus/discopanel/pkg/events"
	"github.com/discohaus/discopanel/pkg/logger"
	agentv1 "github.com/discohaus/discopanel/pkg/proto/discopanel/agent/v1"
	"github.com/discohaus/discopanel/pkg/proto/discopanel/agent/v1/agentv1connect"
	v1 "github.com/discohaus/discopanel/pkg/proto/discopanel/v1"
	"github.com/discohaus/discopanel/pkg/runtimespec"
	"github.com/discohaus/discopanel/pkg/transfer"
)

func newBoundaryTestStore(t *testing.T) (*storage.Store, *config.Config) {
	t.Helper()
	tmp := t.TempDir()
	cfg := &config.Config{}
	cfg.Database.Path = filepath.Join(tmp, "panel.db")
	cfg.Database.AutoMigrate = true
	cfg.Storage.TempDir = filepath.Join(tmp, "tmp")
	cfg.Storage.DataDir = filepath.Join(tmp, "data")
	cfg.Storage.BackupDir = filepath.Join(tmp, "backups")
	if err := os.MkdirAll(cfg.Storage.TempDir, 0755); err != nil {
		t.Fatal(err)
	}
	store, err := storage.NewSQLiteStore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store, cfg
}

func TestFileServiceBlocksAgentStateBoundary(t *testing.T) {
	store, cfg := newBoundaryTestStore(t)
	ctx := context.Background()
	log := logger.New()

	dataDir := t.TempDir()
	stateDir := filepath.Join(dataDir, runtimespec.StateDir)
	if err := os.MkdirAll(stateDir, 0700); err != nil {
		t.Fatal(err)
	}
	agentPath := runtimespec.AgentPath(dataDir)
	if err := os.WriteFile(agentPath, []byte(`{"token":"dpa_secret"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dataDir, "server.properties"), []byte("motd=hello\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dataDir, "world", runtimespec.StateDir), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dataDir, "world", runtimespec.StateDir, "nested"), []byte("secret"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(runtimespec.StateDir, filepath.Join(dataDir, "state_link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("..", "state_link", "agent.json"), filepath.Join(dataDir, "world", "agent_alias")); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(agentPath, filepath.Join(dataDir, "agent_hardlink")); err != nil {
		t.Fatal(err)
	}

	// Archive containing .discopanel/agent.json for ExtractArchive test
	evilZipPath := filepath.Join(dataDir, "evil.zip")
	zf, err := os.Create(evilZipPath)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(zf)
	w, err := zw.Create(runtimespec.StateDir + "/agent.json")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = w.Write([]byte(`{"token":"overwritten"}`))
	_ = zw.Close()
	_ = zf.Close()

	srv := &v1.Server{
		Id:        "srv-boundary",
		Name:      "boundary",
		ModLoader: v1.ModLoader_MOD_LOADER_PAPER,
		McVersion: "1.21",
		Status:    v1.ServerStatus_SERVER_STATUS_STOPPED,
		DataPath:  dataDir,
	}
	if err := store.CreateServer(ctx, srv); err != nil {
		t.Fatal(err)
	}

	dlMgr := transfer.NewDownloadManager(cfg.Storage.TempDir, time.Minute, log)
	ulMgr := transfer.NewUploadManager(cfg.Storage.TempDir, time.Minute, 10<<20, log)
	svc := NewFileService(store, nil, ulMgr, dlMgr, nil, log)

	// Allowed: GetFile on server.properties
	got, err := svc.GetFile(ctx, connect.NewRequest(&v1.GetFileRequest{
		ServerId: srv.Id,
		Path:     "server.properties",
	}))
	if err != nil {
		t.Fatalf("expected server.properties GetFile to succeed, got %v", err)
	}
	if string(got.Msg.Content) != "motd=hello\n" {
		t.Fatalf("unexpected content: %q", string(got.Msg.Content))
	}

	// ListFiles (flat and tree) must hide .discopanel, symlinks to it, and hardlinks to agent.json
	for _, tree := range []bool{false, true} {
		list, err := svc.ListFiles(ctx, connect.NewRequest(&v1.ListFilesRequest{
			ServerId: srv.Id,
			Path:     ".",
			Tree:     tree,
		}))
		if err != nil {
			t.Fatalf("ListFiles(tree=%v) failed: %v", tree, err)
		}
		var check func(entries []*v1.FileInfo)
		check = func(entries []*v1.FileInfo) {
			for _, e := range entries {
				if e.Name == runtimespec.StateDir || e.Name == "state_link" || e.Name == "agent_alias" || e.Name == "agent_hardlink" {
					t.Errorf("ListFiles(tree=%v) leaked %q", tree, e.Path)
				}
				check(e.Children)
			}
		}
		check(list.Msg.Files)
	}

	blockedPaths := []string{
		runtimespec.StateDir,
		"/" + runtimespec.StateDir + "/",
		runtimespec.StateDir + "/agent.json",
		"/.DISCOPANEL/agent.json",
		"world/../.discopanel/agent.json",
		"world/.discopanel/nested",
		"state_link/agent.json",
		"world/agent_alias",
		"agent_hardlink",
	}

	for _, p := range blockedPaths {
		if _, err := svc.GetFile(ctx, connect.NewRequest(&v1.GetFileRequest{ServerId: srv.Id, Path: p})); err == nil {
			t.Errorf("GetFile allowed %q", p)
		}
		if _, err := svc.ListFiles(ctx, connect.NewRequest(&v1.ListFilesRequest{ServerId: srv.Id, Path: p})); err == nil {
			t.Errorf("ListFiles allowed %q", p)
		}
		if _, err := svc.InitFileDownload(ctx, connect.NewRequest(&v1.InitFileDownloadRequest{ServerId: srv.Id, Path: p})); err == nil {
			t.Errorf("InitFileDownload allowed %q", p)
		}
		if _, err := svc.DownloadArchive(ctx, connect.NewRequest(&v1.DownloadArchiveRequest{ServerId: srv.Id, Paths: []string{p}})); err == nil {
			t.Errorf("DownloadArchive allowed %q", p)
		}
		if _, err := svc.UpdateFile(ctx, connect.NewRequest(&v1.UpdateFileRequest{ServerId: srv.Id, Path: p, Content: []byte("x")})); err == nil {
			t.Errorf("UpdateFile allowed %q", p)
		}
		if _, err := svc.DeleteFile(ctx, connect.NewRequest(&v1.DeleteFileRequest{ServerId: srv.Id, Paths: []string{p}})); err == nil {
			t.Errorf("DeleteFile allowed %q", p)
		}
		if _, err := svc.RenameFile(ctx, connect.NewRequest(&v1.RenameFileRequest{ServerId: srv.Id, Path: p, NewName: "renamed"})); err == nil {
			t.Errorf("RenameFile allowed %q", p)
		}
		if _, err := svc.CopyFile(ctx, connect.NewRequest(&v1.CopyFileRequest{ServerId: srv.Id, SourcePath: p, DestinationPath: "copied"})); err == nil {
			t.Errorf("CopyFile allowed source %q", p)
		}
		if _, err := svc.CopyFile(ctx, connect.NewRequest(&v1.CopyFileRequest{ServerId: srv.Id, SourcePath: "server.properties", DestinationPath: p})); err == nil {
			t.Errorf("CopyFile allowed dest %q", p)
		}
		if _, err := svc.MoveFile(ctx, connect.NewRequest(&v1.MoveFileRequest{ServerId: srv.Id, SourcePath: p, DestinationPath: "moved"})); err == nil {
			t.Errorf("MoveFile allowed source %q", p)
		}
		if _, err := svc.MoveFile(ctx, connect.NewRequest(&v1.MoveFileRequest{ServerId: srv.Id, SourcePath: "server.properties", DestinationPath: p})); err == nil {
			t.Errorf("MoveFile allowed dest %q", p)
		}
	}

	// Rename into .discopanel must be blocked
	if _, err := svc.RenameFile(ctx, connect.NewRequest(&v1.RenameFileRequest{
		ServerId: srv.Id,
		Path:     "server.properties",
		NewName:  runtimespec.StateDir,
	})); err == nil {
		t.Errorf("RenameFile allowed renaming to %s", runtimespec.StateDir)
	}

	// DownloadArchive of "." must succeed and exclude .discopanel/agent.json
	archResp, err := svc.DownloadArchive(ctx, connect.NewRequest(&v1.DownloadArchiveRequest{
		ServerId: srv.Id,
		Paths:    []string{"."},
	}))
	if err != nil {
		t.Fatalf("DownloadArchive(.) failed: %v", err)
	}
	sess, err := dlMgr.GetSession(archResp.Msg.SessionId)
	if err != nil {
		t.Fatalf("download session missing: %v", err)
	}
	zr, err := zip.OpenReader(sess.FilePath)
	if err != nil {
		t.Fatal(err)
	}
	defer zr.Close()
	for _, f := range zr.File {
		if f.Name == runtimespec.StateDir+"/agent.json" || f.Name == "agent_hardlink" || f.Name == "world/agent_alias" {
			t.Errorf("DownloadArchive(.) leaked %q", f.Name)
		}
	}

	// ExtractArchive containing .discopanel/agent.json must not overwrite agent.json
	if resp, err := svc.ExtractArchive(ctx, connect.NewRequest(&v1.ExtractArchiveRequest{
		ServerId: srv.Id,
		Path:     "evil.zip",
	})); err == nil {
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			st, err := svc.GetExtractionStatus(ctx, connect.NewRequest(&v1.GetExtractionStatusRequest{ServerId: srv.Id, OperationId: resp.Msg.OperationId}))
			if err != nil {
				t.Fatalf("GetExtractionStatus failed: %v", err)
			}
			if st.Msg.State != v1.ExtractionState_EXTRACTION_STATE_EXTRACTING && st.Msg.State != v1.ExtractionState_EXTRACTION_STATE_UNSPECIFIED {
				if st.Msg.State != v1.ExtractionState_EXTRACTION_STATE_FAILED {
					t.Fatalf("expected evil.zip extraction to fail, got state %v", st.Msg.State)
				}
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	raw, err := os.ReadFile(agentPath)
	if err != nil || string(raw) != `{"token":"dpa_secret"}` {
		t.Fatalf("agent.json modified after ExtractArchive: %q, %v", string(raw), err)
	}
}

func TestAgentTokenRevocationAndSessionReplacement(t *testing.T) {
	store, cfg := newBoundaryTestStore(t)
	ctx := context.Background()
	log := logger.New()

	token := "dpa_test_token_1234567890"
	sum := sha256.Sum256([]byte(token))
	tokenHash := hex.EncodeToString(sum[:])

	srv := &v1.Server{
		Id:             "srv-agent",
		Name:           "agent-srv",
		ModLoader:      v1.ModLoader_MOD_LOADER_PAPER,
		McVersion:      "1.21",
		Status:         v1.ServerStatus_SERVER_STATUS_RUNNING,
		DataPath:       t.TempDir(),
		AgentTokenHash: tokenHash,
	}
	if err := store.CreateServer(ctx, srv); err != nil {
		t.Fatal(err)
	}

	bus := events.NewBus(log)
	collector := metrics.NewCollector(store, nil, cfg, bus, log, metrics.CollectorConfig{})
	rec := metrics.NewRecorder(store, log)
	hub := metrics.NewHub(collector, bus, rec, log)
	agentSvc := NewAgentService(store, hub, log)
	propsSvc := NewPropertiesService(store, cfg, nil, nil, rec, log)

	mux := http.NewServeMux()
	path, handler := agentv1connect.NewAgentServiceHandler(agentSvc)
	mux.Handle(path, handler)
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)
	ts := httptest.NewUnstartedServer(mux)
	ts.Config.Protocols = protocols
	ts.EnableHTTP2 = true
	ts.Start()
	defer ts.Close()

	clientProtocols := new(http.Protocols)
	clientProtocols.SetUnencryptedHTTP2(true)
	httpClient := &http.Client{Transport: &http.Transport{Protocols: clientProtocols}}
	client := agentv1connect.NewAgentServiceClient(httpClient, ts.URL, connect.WithGRPC())

	openSession := func(ctx context.Context, tok string) (*connect.BidiStreamForClient[agentv1.AgentMessage, agentv1.PanelMessage], error) {
		stream := client.Session(ctx)
		stream.RequestHeader().Set("Authorization", "Bearer "+tok)
		err := stream.Send(&agentv1.AgentMessage{
			Payload: &agentv1.AgentMessage_Hello{
				Hello: &agentv1.Hello{ServerId: srv.Id},
			},
		})
		if err != nil {
			return nil, err
		}
		return stream, nil
	}

	// 1. Valid token connects
	ctx1, cancel1 := context.WithCancel(ctx)
	defer cancel1()
	s1, err := openSession(ctx1, token)
	if err != nil {
		t.Fatalf("first session open failed: %v", err)
	}
	waitFor(t, "first session connected", func() bool { return hub.Connected(srv.Id) })

	// 2. Replacement session cleanly disconnects old one while keeping server connected
	ctx2, cancel2 := context.WithCancel(ctx)
	defer cancel2()
	s2, err := openSession(ctx2, token)
	if err != nil {
		t.Fatalf("second session open failed: %v", err)
	}
	s1ErrCh := make(chan error, 1)
	go func() {
		_, err := s1.Receive()
		s1ErrCh <- err
	}()
	select {
	case <-s1ErrCh:
		// old stream ended
	case <-time.After(3 * time.Second):
		t.Fatal("replaced session s1 was not closed")
	}
	if !hub.Connected(srv.Id) {
		t.Fatal("hub should still report connected after session replacement")
	}

	// 3. Disabling agent via UpdateServerProperties revokes token hash & drops active session
	_, err = propsSvc.UpdateServerProperties(ctx, connect.NewRequest(&v1.UpdateServerPropertiesRequest{
		ServerId: srv.Id,
		Updates:  map[string]string{"enableAgent": "false"},
	}))
	if err != nil {
		t.Fatalf("UpdateServerProperties(enable_agent=false) failed: %v", err)
	}

	row, err := store.GetServer(ctx, srv.Id)
	if err != nil {
		t.Fatal(err)
	}
	if row.AgentTokenHash != "" {
		t.Fatalf("expected agent_token_hash to be cleared, got %q", row.AgentTokenHash)
	}
	waitFor(t, "session disconnected on disable", func() bool { return !hub.Connected(srv.Id) })
	s2ErrCh := make(chan error, 1)
	go func() {
		_, err := s2.Receive()
		s2ErrCh <- err
	}()
	select {
	case <-s2ErrCh:
	case <-time.After(3 * time.Second):
		t.Fatal("active session s2 was not disconnected when agent was disabled")
	}

	// 4. Revoked token is immediately rejected with Unauthenticated
	ctx3, cancel3 := context.WithCancel(ctx)
	defer cancel3()
	s3 := client.Session(ctx3)
	s3.RequestHeader().Set("Authorization", "Bearer "+token)
	_ = s3.Send(&agentv1.AgentMessage{
		Payload: &agentv1.AgentMessage_Hello{
			Hello: &agentv1.Hello{ServerId: srv.Id},
		},
	})
	_, err = s3.Receive()
	if connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("expected CodeUnauthenticated for revoked token, got %v (code %v)", err, connect.CodeOf(err))
	}

	// 5. Stale UpdateServer must not restore revoked hash
	if err := store.UpdateServer(ctx, srv); err != nil {
		t.Fatalf("stale UpdateServer failed: %v", err)
	}
	row, err = store.GetServer(ctx, srv.Id)
	if err != nil {
		t.Fatal(err)
	}
	if row.AgentTokenHash != "" {
		t.Fatalf("stale UpdateServer restored agent_token_hash: %q", row.AgentTokenHash)
	}

	// 6. SetAgentTokenHash refuses to issue a non-empty hash while enable_agent = false
	if err := store.SetAgentTokenHash(ctx, srv.Id, tokenHash); err == nil {
		t.Fatal("expected SetAgentTokenHash to fail while agent is disabled")
	}
}

func waitFor(t *testing.T, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}
