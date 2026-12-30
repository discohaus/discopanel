package services

import (
	"archive/zip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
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
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/h2c"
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
	rec := metrics.NewRecorder(store, log)
	svc := NewFileService(store, nil, ulMgr, dlMgr, rec, log)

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
	path, handler := NewAgentServiceHandler(agentSvc)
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

func TestAgentSessionCancellationUnblocksStalledSend(t *testing.T) {
	for _, tc := range []struct {
		name   string
		useH2C bool
	}{
		{name: "stdlib-h2c", useH2C: false},
		{name: "xnet-h2c", useH2C: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, cfg := newBoundaryTestStore(t)
			ctx := context.Background()
			log := logger.New()

			token := "dpa_stalled_send_token_12345"
			sum := sha256.Sum256([]byte(token))
			tokenHash := hex.EncodeToString(sum[:])

			srv := &v1.Server{
				Id:             "srv-stalled-" + tc.name,
				Name:           "stalled-srv",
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

			var (
				mu          sync.Mutex
				handlerDone []chan struct{}
			)
			nextDone := func() <-chan struct{} {
				mu.Lock()
				defer mu.Unlock()
				ch := make(chan struct{})
				handlerDone = append(handlerDone, ch)
				return ch
			}

			mux := http.NewServeMux()
			path, rawHandler := NewAgentServiceHandler(agentSvc)
			var callIdx int
			mux.Handle(path, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				idx := callIdx
				callIdx++
				var done chan struct{}
				if idx < len(handlerDone) {
					done = handlerDone[idx]
				}
				mu.Unlock()
				if done != nil {
					defer close(done)
				}
				rawHandler.ServeHTTP(w, r)
			}))

			var ts *httptest.Server
			if tc.useH2C {
				ts = httptest.NewServer(h2c.NewHandler(mux, &http2.Server{}))
			} else {
				protocols := new(http.Protocols)
				protocols.SetHTTP1(true)
				protocols.SetUnencryptedHTTP2(true)
				ts = httptest.NewUnstartedServer(mux)
				ts.Config.Protocols = protocols
				ts.EnableHTTP2 = true
				ts.Start()
			}
			defer ts.Close()

			clientProtocols := new(http.Protocols)
			clientProtocols.SetUnencryptedHTTP2(true)
			httpClient := &http.Client{Transport: &http.Transport{Protocols: clientProtocols}}
			client := agentv1connect.NewAgentServiceClient(httpClient, ts.URL, connect.WithGRPC())

			openSession := func(sctx context.Context) (*connect.BidiStreamForClient[agentv1.AgentMessage, agentv1.PanelMessage], <-chan struct{}) {
				done := nextDone()
				stream := client.Session(sctx)
				stream.RequestHeader().Set("Authorization", "Bearer "+token)
				if err := stream.Send(&agentv1.AgentMessage{
					Payload: &agentv1.AgentMessage_Hello{
						Hello: &agentv1.Hello{ServerId: srv.Id},
					},
				}); err != nil {
					t.Fatalf("open session hello failed: %v", err)
				}
				return stream, done
			}

			// Fill the HTTP/2 stream flow-control window and session send buffer
			// while the client stops calling Receive, proving stream.Send is stalled.
			raw := make([]byte, 192*1024)
			if _, err := rand.Read(raw); err != nil {
				t.Fatal(err)
			}
			payload := base64.RawStdEncoding.EncodeToString(raw)

			stallOutbound := func(label string) {
				stalled := false
				for i := range 160 {
					sendCtx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
					err := hub.SendConsole(sendCtx, srv.Id, payload)
					cancel()
					if err != nil {
						if !errors.Is(err, context.DeadlineExceeded) {
							t.Fatalf("%s: expected deadline exceeded while stalling outbound sends, got: %v", label, err)
						}
						stalled = true
						break
					}
					if i == 159 {
						t.Fatalf("%s: outbound sends never stalled", label)
					}
				}
				if !stalled {
					t.Fatalf("%s: expected outbound channel to fill while stream.Send is blocked", label)
				}
			}

			// 1. Replacement cancels stalled session s1.
			ctx1, cancel1 := context.WithCancel(ctx)
			defer cancel1()
			s1, done1 := openSession(ctx1)
			defer s1.CloseRequest()
			waitFor(t, "first session connected", func() bool { return hub.Connected(srv.Id) })
			stallOutbound("replacement")

			ctx2, cancel2 := context.WithCancel(ctx)
			defer cancel2()
			s2, done2 := openSession(ctx2)
			defer s2.CloseRequest()

			select {
			case <-done1:
			case <-time.After(1500 * time.Millisecond):
				cancel1()
				t.Fatal("stalled session s1 handler did not exit on session replacement")
			}
			if !hub.Connected(srv.Id) {
				t.Fatal("hub should stay connected after replacement")
			}

			// 2. Token revocation cancels stalled session s2.
			stallOutbound("revocation")

			if _, err := propsSvc.UpdateServerProperties(ctx, connect.NewRequest(&v1.UpdateServerPropertiesRequest{
				ServerId: srv.Id,
				Updates:  map[string]string{"enableAgent": "false"},
			})); err != nil {
				t.Fatalf("UpdateServerProperties(enableAgent=false) failed: %v", err)
			}

			select {
			case <-done2:
			case <-time.After(1500 * time.Millisecond):
				cancel2()
				t.Fatal("stalled session s2 handler did not exit on token revocation")
			}
			waitFor(t, "session disconnected on disable", func() bool { return !hub.Connected(srv.Id) })
		})
	}
}

func TestFileServiceSafeAbsoluteSymlinksListAndDelete(t *testing.T) {
	store, cfg := newBoundaryTestStore(t)
	ctx := context.Background()
	log := logger.New()

	dataDir := t.TempDir()
	outsideDir := t.TempDir()

	stateDir := filepath.Join(dataDir, runtimespec.StateDir)
	if err := os.MkdirAll(stateDir, 0700); err != nil {
		t.Fatal(err)
	}
	agentPath := runtimespec.AgentPath(dataDir)
	if err := os.WriteFile(agentPath, []byte(`{"token":"dpa_secret"}`), 0600); err != nil {
		t.Fatal(err)
	}
	propPath := filepath.Join(dataDir, "server.properties")
	if err := os.WriteFile(propPath, []byte("motd=keep\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dataDir, "world", runtimespec.StateDir), 0755); err != nil {
		t.Fatal(err)
	}
	levelPath := filepath.Join(dataDir, "world", "level.dat")
	if err := os.WriteFile(levelPath, []byte("leveldata"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dataDir, "world", runtimespec.StateDir, "nested"), []byte("secret"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(agentPath, filepath.Join(dataDir, "agent_hardlink")); err != nil {
		t.Fatal(err)
	}
	outsideFile := filepath.Join(outsideDir, "secret.txt")
	if err := os.WriteFile(outsideFile, []byte("outside"), 0600); err != nil {
		t.Fatal(err)
	}

	// Safe absolute symlinks within server root
	safeLinks := map[string]string{
		"abs_file":                propPath,
		"abs_dir":                 filepath.Join(dataDir, "world"),
		"world/abs_nested_file":   propPath,
		"abs_dangling_in_root":    filepath.Join(dataDir, "missing-non-state.txt"),
		"rel_to_abs":              "abs_file",
	}
	for link, target := range safeLinks {
		if err := os.Symlink(target, filepath.Join(dataDir, link)); err != nil {
			t.Fatal(err)
		}
	}

	// Unsafe absolute symlinks targeting outside root, runtime state, hardlinks, or loops
	unsafeLinks := map[string]string{
		"abs_outside":        outsideFile,
		"abs_outside_dir":    outsideDir,
		"abs_state_dir":      stateDir,
		"abs_agent_json":     agentPath,
		"abs_state_case":     filepath.Join(dataDir, ".DISCOPANEL", "agent.json"),
		"abs_via_state":      dataDir + string(filepath.Separator) + runtimespec.StateDir + string(filepath.Separator) + ".." + string(filepath.Separator) + "server.properties",
		"abs_nested_state":   filepath.Join(dataDir, "world", runtimespec.StateDir, "nested"),
		"abs_agent_hardlink": filepath.Join(dataDir, "agent_hardlink"),
		"abs_dangling_state": filepath.Join(dataDir, runtimespec.StateDir, "missing"),
		"abs_loop":           filepath.Join(dataDir, "abs_loop"),
	}
	for link, target := range unsafeLinks {
		if err := os.Symlink(target, filepath.Join(dataDir, link)); err != nil {
			t.Fatal(err)
		}
	}

	srv := &v1.Server{
		Id:        "srv-abs-links",
		Name:      "abs-links",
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
	rec := metrics.NewRecorder(store, log)
	svc := NewFileService(store, nil, ulMgr, dlMgr, rec, log)

	// 1. ListFiles (flat and tree) must include safe absolute symlinks and hide unsafe ones
	for _, tree := range []bool{false, true} {
		list, err := svc.ListFiles(ctx, connect.NewRequest(&v1.ListFilesRequest{
			ServerId: srv.Id,
			Path:     ".",
			Tree:     tree,
		}))
		if err != nil {
			t.Fatalf("ListFiles(tree=%v) failed: %v", tree, err)
		}
		seen := map[string]*v1.FileInfo{}
		var collect func(entries []*v1.FileInfo)
		collect = func(entries []*v1.FileInfo) {
			for _, e := range entries {
				seen[filepath.ToSlash(e.Path)] = e
				collect(e.Children)
			}
		}
		collect(list.Msg.Files)

		expectedVisible := []string{"abs_file", "abs_dir", "abs_dangling_in_root", "rel_to_abs"}
		if tree {
			expectedVisible = append(expectedVisible, "world/abs_nested_file")
		}
		for _, want := range expectedVisible {
			info, ok := seen[want]
			if !ok {
				t.Errorf("ListFiles(tree=%v) hid safe symlink %q", tree, want)
				continue
			}
			if info.IsDir {
				t.Errorf("ListFiles(tree=%v) reported symlink %q as directory", tree, want)
			}
			if info.IsEditable {
				t.Errorf("ListFiles(tree=%v) marked absolute symlink %q editable", tree, want)
			}
		}

		for bad := range unsafeLinks {
			if _, ok := seen[bad]; ok {
				t.Errorf("ListFiles(tree=%v) leaked unsafe symlink %q", tree, bad)
			}
		}
		if _, ok := seen[runtimespec.StateDir]; ok {
			t.Errorf("ListFiles(tree=%v) leaked %s", tree, runtimespec.StateDir)
		}
		if _, ok := seen["agent_hardlink"]; ok {
			t.Errorf("ListFiles(tree=%v) leaked agent_hardlink", tree)
		}
	}

	// 2. General read/write/browse/copy/move/rename/archive remain blocked for absolute symlinks
	for _, p := range []string{"abs_file", "abs_dir", "rel_to_abs"} {
		if _, err := svc.GetFile(ctx, connect.NewRequest(&v1.GetFileRequest{ServerId: srv.Id, Path: p})); err == nil {
			t.Errorf("GetFile allowed absolute symlink %q", p)
		}
		if _, err := svc.UpdateFile(ctx, connect.NewRequest(&v1.UpdateFileRequest{ServerId: srv.Id, Path: p, Content: []byte("x")})); err == nil {
			t.Errorf("UpdateFile allowed absolute symlink %q", p)
		}
		if _, err := svc.InitFileDownload(ctx, connect.NewRequest(&v1.InitFileDownloadRequest{ServerId: srv.Id, Path: p})); err == nil {
			t.Errorf("InitFileDownload allowed absolute symlink %q", p)
		}
		if _, err := svc.DownloadArchive(ctx, connect.NewRequest(&v1.DownloadArchiveRequest{ServerId: srv.Id, Paths: []string{p}})); err == nil {
			t.Errorf("DownloadArchive allowed absolute symlink %q", p)
		}
		if _, err := svc.RenameFile(ctx, connect.NewRequest(&v1.RenameFileRequest{ServerId: srv.Id, Path: p, NewName: "renamed"})); err == nil {
			t.Errorf("RenameFile allowed absolute symlink %q", p)
		}
		if _, err := svc.CopyFile(ctx, connect.NewRequest(&v1.CopyFileRequest{ServerId: srv.Id, SourcePath: p, DestinationPath: "copied"})); err == nil {
			t.Errorf("CopyFile allowed absolute symlink %q", p)
		}
		if _, err := svc.MoveFile(ctx, connect.NewRequest(&v1.MoveFileRequest{ServerId: srv.Id, SourcePath: p, DestinationPath: "moved"})); err == nil {
			t.Errorf("MoveFile allowed absolute symlink %q", p)
		}
	}
	if _, err := svc.ListFiles(ctx, connect.NewRequest(&v1.ListFilesRequest{ServerId: srv.Id, Path: "abs_dir"})); err == nil {
		t.Error("ListFiles allowed browsing through absolute symlink directory")
	}

	// 3. DeleteFile must reject unsafe symlinks and traversal through an absolute symlink directory
	for bad := range unsafeLinks {
		if _, err := svc.DeleteFile(ctx, connect.NewRequest(&v1.DeleteFileRequest{ServerId: srv.Id, Paths: []string{bad}})); err == nil {
			t.Errorf("DeleteFile allowed unsafe symlink %q", bad)
		}
	}
	if _, err := svc.DeleteFile(ctx, connect.NewRequest(&v1.DeleteFileRequest{ServerId: srv.Id, Paths: []string{"abs_dir/level.dat"}})); err == nil {
		t.Error("DeleteFile allowed deleting through absolute symlink directory")
	}

	// 4. DeleteFile must unlink safe absolute symlinks without following them
	safeToDelete := []string{"abs_file", "abs_dir", "world/abs_nested_file", "abs_dangling_in_root", "rel_to_abs"}
	if _, err := svc.DeleteFile(ctx, connect.NewRequest(&v1.DeleteFileRequest{
		ServerId: srv.Id,
		Paths:    safeToDelete,
	})); err != nil {
		t.Fatalf("DeleteFile on safe absolute symlinks failed: %v", err)
	}
	for _, p := range safeToDelete {
		if _, err := os.Lstat(filepath.Join(dataDir, p)); !os.IsNotExist(err) {
			t.Errorf("safe symlink %q still exists after DeleteFile: %v", p, err)
		}
	}

	// Targets and protected files must remain completely untouched
	if raw, err := os.ReadFile(propPath); err != nil || string(raw) != "motd=keep\n" {
		t.Fatalf("server.properties modified or deleted: %q, %v", string(raw), err)
	}
	if raw, err := os.ReadFile(levelPath); err != nil || string(raw) != "leveldata" {
		t.Fatalf("world/level.dat modified or deleted: %q, %v", string(raw), err)
	}
	if raw, err := os.ReadFile(agentPath); err != nil || string(raw) != `{"token":"dpa_secret"}` {
		t.Fatalf("agent.json modified or deleted: %q, %v", string(raw), err)
	}
	if raw, err := os.ReadFile(outsideFile); err != nil || string(raw) != "outside" {
		t.Fatalf("outside file modified or deleted: %q, %v", string(raw), err)
	}
}
