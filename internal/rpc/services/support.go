package services

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	storage "github.com/discohaus/discopanel/internal/db"
	"github.com/discohaus/discopanel/internal/diagnostics"
	"github.com/discohaus/discopanel/internal/docker"
	"github.com/discohaus/discopanel/internal/telemetry"
	"github.com/discohaus/discopanel/pkg/config"
	"github.com/discohaus/discopanel/pkg/hub"
	"github.com/discohaus/discopanel/pkg/logger"
	v1 "github.com/discohaus/discopanel/pkg/proto/discopanel/v1"
	"github.com/discohaus/discopanel/pkg/proto/discopanel/v1/discopanelv1connect"
	"github.com/discohaus/discopanel/pkg/transfer"
	"github.com/google/uuid"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

var _ discopanelv1connect.SupportServiceHandler = (*SupportService)(nil)

// Max bytes read from the tail of the application log
const maxAppLogTailBytes = 1 << 20

// Reuse diagnostic reports newer than this in support bundles
const bundleDiagnosticsMaxAge = time.Minute

// Overall timeout for building or uploading a support bundle
const bundleJobTimeout = 15 * time.Minute

// How long completed support bundles remain available for download
const bundleRetention = time.Hour

// Tracks an async support bundle build or upload job
type bundleJob struct {
	state       v1.SupportBundleState
	message     string
	filename    string
	size        int64
	createdAt   *timestamppb.Timestamp
	diagnostics *v1.DiagnosticReport
	referenceID string
}

// Builds poll response while caller holds bundlesMu lock
func (j *bundleJob) response() *v1.GetSupportBundleResponse {
	return &v1.GetSupportBundleResponse{
		State:       j.state,
		Message:     j.message,
		Filename:    j.filename,
		Size:        j.size,
		CreatedAt:   j.createdAt,
		Diagnostics: j.diagnostics,
		ReferenceId: j.referenceID,
	}
}

// Completed support bundle archive metadata
type builtBundle struct {
	filename    string
	size        int64
	createdAt   *timestamppb.Timestamp
	diagnostics *v1.DiagnosticReport
}

// Handles diagnostics, telemetry settings, and support bundle generation
type SupportService struct {
	store     *storage.Store
	docker    *docker.Client
	config    *config.Config
	diag      *diagnostics.Runner
	beat      *telemetry.Sender
	downloads *transfer.DownloadManager
	log       *logger.Logger
	// Guards the bundle job registry
	bundlesMu sync.Mutex
	bundles   map[string]*bundleJob
}

// Creates a new support service
func NewSupportService(store *storage.Store, docker *docker.Client, config *config.Config, diag *diagnostics.Runner, beat *telemetry.Sender, downloads *transfer.DownloadManager, log *logger.Logger) *SupportService {
	return &SupportService{
		store:     store,
		docker:    docker,
		config:    config,
		diag:      diag,
		beat:      beat,
		downloads: downloads,
		log:       log,
		bundles:   make(map[string]*bundleJob),
	}
}

// Returns temp file path for a bundle archive filename
func (s *SupportService) bundlePath(filename string) string {
	return filepath.Join(s.config.Storage.TempDir, filename)
}

// Assembles a support bundle archive on disk
func (s *SupportService) buildBundle(ctx context.Context, includeLogs, includeConfigs, includeSystemInfo bool, serverIDs []string) (*builtBundle, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Temp directory for scrubbed database snapshot copy
	tempDir, err := os.MkdirTemp(s.config.Storage.TempDir, "support-bundle-")
	if err != nil {
		return nil, fmt.Errorf("failed to create temp directory: %w", err)
	}
	defer os.RemoveAll(tempDir)

	bundleFileName := fmt.Sprintf("discopanel-support-%s.tar.gz", time.Now().Format("20060102-150405"))
	bundlePath := filepath.Join(s.config.Storage.TempDir, bundleFileName)

	bundleFile, err := os.Create(bundlePath)
	if err != nil {
		return nil, fmt.Errorf("failed to create bundle file: %w", err)
	}
	complete := false
	defer func() {
		bundleFile.Close()
		if !complete {
			os.Remove(bundlePath)
		}
	}()

	gzipWriter := gzip.NewWriter(bundleFile)
	defer gzipWriter.Close()

	tarWriter := tar.NewWriter(gzipWriter)
	defer tarWriter.Close()

	if includeLogs {
		if err := s.addLogsToBundle(ctx, tarWriter, serverIDs); err != nil {
			s.log.Warn("Continuing without logs: %v", err)
		}
	}

	if includeConfigs {
		if err := s.addDatabaseToBundle(ctx, tarWriter, tempDir); err != nil {
			s.log.Warn("Continuing without database: %v", err)
		}
		if err := s.addServerPropertiesToBundle(ctx, tarWriter, serverIDs); err != nil {
			s.log.Warn("Continuing without server configs: %v", err)
		}
	}

	if includeSystemInfo {
		if err := s.addSystemInfoToBundle(ctx, tarWriter); err != nil {
			s.log.Warn("Continuing without system info: %v", err)
		}
	}

	// Include a recent or fresh diagnostics report in every bundle
	report, err := s.diag.Fresh(ctx, bundleDiagnosticsMaxAge, diagnostics.TriggerBundle)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		s.log.Warn("Continuing without diagnostics: %v", err)
	} else if err := addDiagnosticsToBundle(tarWriter, report); err != nil {
		s.log.Warn("Continuing without diagnostics files: %v", err)
	}

	// Flush gzip and tar writers before statting archive
	tarWriter.Close()
	gzipWriter.Close()
	bundleFile.Close()

	fileInfo, err := os.Stat(bundlePath)
	if err != nil {
		return nil, fmt.Errorf("failed to stat bundle file: %w", err)
	}

	complete = true
	return &builtBundle{
		filename:    bundleFileName,
		size:        fileInfo.Size(),
		createdAt:   timestamppb.Now(),
		diagnostics: report,
	}, nil
}

// Writes diagnostics report as JSON and plain text into tar
func addDiagnosticsToBundle(tw *tar.Writer, report *v1.DiagnosticReport) error {
	raw, err := protojson.MarshalOptions{Multiline: true, Indent: "  "}.Marshal(report)
	if err != nil {
		return fmt.Errorf("failed to marshal diagnostics: %w", err)
	}
	if err := addBytesToTar(tw, "diagnostics/report.json", raw); err != nil {
		return err
	}
	return addBytesToTar(tw, "diagnostics/report.txt", []byte(diagnostics.RenderText(report)))
}

// Writes an in-memory byte slice as a tar entry
func addBytesToTar(tw *tar.Writer, destPath string, content []byte) error {
	header := &tar.Header{
		Name:    destPath,
		Size:    int64(len(content)),
		Mode:    0644,
		ModTime: time.Now(),
	}
	if err := tw.WriteHeader(header); err != nil {
		return err
	}
	_, err := tw.Write(content)
	return err
}

// Triggers an asynchronous diagnostic run on demand
func (s *SupportService) RunDiagnostics(ctx context.Context, req *connect.Request[v1.RunDiagnosticsRequest]) (*connect.Response[v1.RunDiagnosticsResponse], error) {
	// Run asynchronously so HTTP requests do not block on probes
	s.diag.Launch(diagnostics.TriggerManual)
	_, running := s.diag.Last()
	return connect.NewResponse(&v1.RunDiagnosticsResponse{Running: running}), nil
}

// Returns latest diagnostics report and whether a run is active
func (s *SupportService) GetDiagnostics(ctx context.Context, req *connect.Request[v1.GetDiagnosticsRequest]) (*connect.Response[v1.GetDiagnosticsResponse], error) {
	report, running := s.diag.Last()
	return connect.NewResponse(&v1.GetDiagnosticsResponse{Report: report, Running: running}), nil
}

// Formats telemetry settings for API responses
func (s *SupportService) telemetrySettings() *v1.GetTelemetrySettingsResponse {
	res := &v1.GetTelemetrySettingsResponse{
		Enabled:        s.beat.Enabled(),
		Managed:        s.beat.Managed(),
		ConfigDisabled: s.beat.ConfigDisabled(),
	}
	resp, at, err := s.beat.LastHeartbeat()
	if resp != nil {
		res.LastHeartbeatAt = timestamppb.New(at)
	}
	if err != nil {
		res.LastError = err.Error()
	}
	return res
}

// Returns whether telemetry heartbeat is enabled and last sent time
func (s *SupportService) GetTelemetrySettings(ctx context.Context, req *connect.Request[v1.GetTelemetrySettingsRequest]) (*connect.Response[v1.GetTelemetrySettingsResponse], error) {
	return connect.NewResponse(s.telemetrySettings()), nil
}

// Enables or disables telemetry heartbeat unless panel is hosted
func (s *SupportService) UpdateTelemetrySettings(ctx context.Context, req *connect.Request[v1.UpdateTelemetrySettingsRequest]) (*connect.Response[v1.UpdateTelemetrySettingsResponse], error) {
	if err := s.beat.SetEnabled(ctx, req.Msg.Enabled); err != nil {
		if errors.Is(err, telemetry.ErrManaged) || errors.Is(err, telemetry.ErrConfigDisabled) {
			return nil, connect.NewError(connect.CodeFailedPrecondition, err)
		}
		s.log.Error("Failed to update telemetry settings: %v", err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to update telemetry settings"))
	}
	return connect.NewResponse(&v1.UpdateTelemetrySettingsResponse{Settings: s.telemetrySettings()}), nil
}

// Returns cached release version comparison
func (s *SupportService) GetVersionStatus(ctx context.Context, req *connect.Request[v1.GetVersionStatusRequest]) (*connect.Response[v1.GetVersionStatusResponse], error) {
	return connect.NewResponse(s.diag.VersionStatus(ctx)), nil
}

// Starts an async job to generate a downloadable support bundle
func (s *SupportService) GenerateSupportBundle(ctx context.Context, req *connect.Request[v1.GenerateSupportBundleRequest]) (*connect.Response[v1.GenerateSupportBundleResponse], error) {
	msg := req.Msg
	s.log.Info("Generating support bundle (logs=%v, configs=%v, system=%v)", msg.IncludeLogs, msg.IncludeConfigs, msg.IncludeSystemInfo)

	id := s.startBundleJob(ctx, func(ctx context.Context) (*builtBundle, string, error) {
		built, err := s.buildBundle(ctx, msg.IncludeLogs, msg.IncludeConfigs, msg.IncludeSystemInfo, msg.ServerIds)
		if err != nil {
			s.log.Error("Failed to build support bundle: %v", err)
			return nil, "", fmt.Errorf("failed to create support bundle: %w", err)
		}
		return built, "", nil
	})
	return connect.NewResponse(&v1.GenerateSupportBundleResponse{BundleId: id}), nil
}

// Registers and launches an async support bundle job
func (s *SupportService) startBundleJob(ctx context.Context, run func(ctx context.Context) (*builtBundle, string, error)) string {
	id := uuid.New().String()
	job := &bundleJob{state: v1.SupportBundleState_SUPPORT_BUNDLE_STATE_RUNNING}
	s.bundlesMu.Lock()
	s.bundles[id] = job
	s.bundlesMu.Unlock()

	// Detach context so client disconnect does not cancel job
	jobCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), bundleJobTimeout)
	go func() {
		defer cancel()
		built, referenceID, err := run(jobCtx)

		s.bundlesMu.Lock()
		if built != nil {
			job.filename = built.filename
			job.size = built.size
			job.createdAt = built.createdAt
			job.diagnostics = built.diagnostics
		}
		job.referenceID = referenceID
		if err != nil {
			job.state = v1.SupportBundleState_SUPPORT_BUNDLE_STATE_FAILED
			job.message = err.Error()
		} else {
			job.state = v1.SupportBundleState_SUPPORT_BUNDLE_STATE_READY
		}
		s.bundlesMu.Unlock()

		time.AfterFunc(bundleRetention, func() { s.cleanupBundle(id) })
	}()
	return id
}

// Returns status and result for a support bundle job
func (s *SupportService) GetSupportBundle(ctx context.Context, req *connect.Request[v1.GetSupportBundleRequest]) (*connect.Response[v1.GetSupportBundleResponse], error) {
	s.bundlesMu.Lock()
	job, exists := s.bundles[req.Msg.BundleId]
	var res *v1.GetSupportBundleResponse
	if exists {
		res = job.response()
	}
	s.bundlesMu.Unlock()
	if !exists {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("bundle not found or expired"))
	}
	return connect.NewResponse(res), nil
}

// Creates a download session for a completed support bundle
func (s *SupportService) DownloadSupportBundle(ctx context.Context, req *connect.Request[v1.DownloadSupportBundleRequest]) (*connect.Response[v1.DownloadSupportBundleResponse], error) {
	s.bundlesMu.Lock()
	job, exists := s.bundles[req.Msg.BundleId]
	var filename string
	var state v1.SupportBundleState
	if exists {
		filename, state = job.filename, job.state
	}
	s.bundlesMu.Unlock()
	if !exists {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("bundle not found or expired"))
	}
	if state != v1.SupportBundleState_SUPPORT_BUNDLE_STATE_READY {
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("bundle is not ready"))
	}
	if filename == "" {
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("bundle was uploaded, nothing to download"))
	}

	path := s.bundlePath(filename)
	info, err := os.Stat(path)
	if err != nil {
		s.log.Error("Failed to stat bundle file: %v", err)
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to read bundle"))
	}

	// Transfer file ownership to download session for cleanup
	s.bundlesMu.Lock()
	claimed := s.bundles[req.Msg.BundleId] == job
	if claimed {
		delete(s.bundles, req.Msg.BundleId)
	}
	s.bundlesMu.Unlock()
	if !claimed {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("bundle not found or expired"))
	}

	session := s.downloads.InitSession(path, filename, info.Size(), true)
	return connect.NewResponse(&v1.DownloadSupportBundleResponse{
		SessionId: session.ID,
		Filename:  filename,
		TotalSize: info.Size(),
	}), nil
}

// Starts an async job to build and upload bundle
func (s *SupportService) UploadSupportBundle(ctx context.Context, req *connect.Request[v1.UploadSupportBundleRequest]) (*connect.Response[v1.UploadSupportBundleResponse], error) {
	msg := req.Msg
	s.log.Info("Generating support bundle for upload (logs=%v, configs=%v, system=%v)", msg.IncludeLogs, msg.IncludeConfigs, msg.IncludeSystemInfo)

	id := s.startBundleJob(ctx, func(ctx context.Context) (*builtBundle, string, error) {
		built, err := s.buildBundle(ctx, msg.IncludeLogs, msg.IncludeConfigs, msg.IncludeSystemInfo, msg.ServerIds)
		if err != nil {
			s.log.Error("Failed to build support bundle: %v", err)
			return nil, "", fmt.Errorf("failed to create support bundle: %w", err)
		}
		// Remove temporary archive after upload since it is not downloaded
		path := s.bundlePath(built.filename)
		built.filename = ""
		defer os.Remove(path)

		referenceID, err := s.uploadBundleToServer(ctx, path, filepath.Base(path), msg)
		if err != nil {
			s.log.Error("Failed to upload support bundle: %v", err)
			return built, "", fmt.Errorf("failed to upload support bundle: %w", err)
		}
		s.log.Info("Support bundle uploaded, reference %s", referenceID)
		return built, referenceID, nil
	})
	return connect.NewResponse(&v1.UploadSupportBundleResponse{BundleId: id}), nil
}

// Writer wrapper allowing destination swap mid-multipart stream
type switchWriter struct {
	w io.Writer
}

func (s *switchWriter) Write(p []byte) (int, error) {
	return s.w.Write(p)
}

// Streams a bundle file to the support server
func (s *SupportService) uploadBundleToServer(ctx context.Context, bundlePath, fileName string, userInfo *v1.UploadSupportBundleRequest) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	supportURL := s.getUploadSupportUrl()

	file, err := os.Open(bundlePath)
	if err != nil {
		return "", fmt.Errorf("failed to open bundle file: %w", err)
	}
	defer file.Close()

	fileInfo, err := file.Stat()
	if err != nil {
		return "", fmt.Errorf("failed to stat bundle file: %w", err)
	}

	// Capture multipart framing before and after the streamed file
	var head, tail bytes.Buffer
	sink := &switchWriter{w: &head}
	writer := multipart.NewWriter(sink)

	// Switch to tail buffer so archive streams directly from disk
	if _, err := writer.CreateFormFile("bundle", fileName); err != nil {
		return "", fmt.Errorf("failed to create form file: %w", err)
	}
	sink.w = &tail

	writer.WriteField("timestamp", time.Now().Format(time.RFC3339))
	writer.WriteField("size", fmt.Sprintf("%d", fileInfo.Size()))

	if userInfo != nil {
		if userInfo.DiscordUsername != "" {
			writer.WriteField("discord_username", userInfo.DiscordUsername)
		}
		if userInfo.Email != "" {
			writer.WriteField("email", userInfo.Email)
		}
		if userInfo.GithubUsername != "" {
			writer.WriteField("github_username", userInfo.GithubUsername)
		}
		if userInfo.IssueDescription != "" {
			writer.WriteField("issue_description", userInfo.IssueDescription)
		}
		if userInfo.StepsToReproduce != "" {
			writer.WriteField("steps_to_reproduce", userInfo.StepsToReproduce)
		}
	}

	if err := writer.Close(); err != nil {
		return "", fmt.Errorf("failed to close multipart writer: %w", err)
	}

	// Set exact Content-Length so upload is not chunked
	contentLength := int64(head.Len()) + fileInfo.Size() + int64(tail.Len())
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, supportURL, io.MultiReader(&head, file, &tail))
	if err != nil {
		return "", fmt.Errorf("failed to create request: %w", err)
	}
	req.ContentLength = contentLength
	req.Header.Set("Content-Type", writer.FormDataContentType())

	// Job context controls overall upload timeout
	client := hub.NewHTTPClient(0)
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("failed to upload bundle: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("upload failed with status: %d", resp.StatusCode)
	}

	var uploadResp struct {
		URL         string `json:"url"`
		Message     string `json:"message"`
		ReferenceID string `json:"reference_id"`
	}

	if err := json.NewDecoder(resp.Body).Decode(&uploadResp); err != nil {
		// Fall back to upload URL if JSON decoding fails
		return supportURL, nil
	}

	if uploadResp.ReferenceID != "" {
		return uploadResp.ReferenceID, nil
	}

	return uploadResp.URL, nil
}

// Returns support bundle upload endpoint URL
func (s *SupportService) getUploadSupportUrl() string {
	return hub.SupportBase() + "/api/v1/uploads"
}

// Removes a bundle from memory and disk
func (s *SupportService) cleanupBundle(bundleID string) {
	s.bundlesMu.Lock()
	job, exists := s.bundles[bundleID]
	var filename string
	if exists {
		filename = job.filename
		delete(s.bundles, bundleID)
	}
	s.bundlesMu.Unlock()

	if exists {
		if filename != "" {
			os.Remove(s.bundlePath(filename))
		}
		s.log.Debug("Cleaned up support bundle %s", bundleID)
	}
}

// Adds logs to the tar archive
func (s *SupportService) addLogsToBundle(ctx context.Context, tarWriter *tar.Writer, serverIDs []string) error {
	recentLogs := s.log.GetRecentLogs()
	recentLogsContent := strings.Join(recentLogs, "\n")

	header := &tar.Header{
		Name:    "logs/recent-logs.txt",
		Size:    int64(len(recentLogsContent)),
		Mode:    0644,
		ModTime: time.Now(),
	}

	if err := tarWriter.WriteHeader(header); err != nil {
		return fmt.Errorf("failed to write recent logs header: %w", err)
	}

	if _, err := tarWriter.Write([]byte(recentLogsContent)); err != nil {
		return fmt.Errorf("failed to write recent logs content: %w", err)
	}

	logFilePath := s.log.GetLogFilePath()
	if logFilePath != "" && fileExists(logFilePath) {
		if err := addFileToTar(tarWriter, logFilePath, "logs/discopanel.log"); err != nil {
			return fmt.Errorf("failed to add log file: %w", err)
		}
	}

	if logFilePath != "" {
		logDir := filepath.Dir(logFilePath)
		if logDir != "" && logDir != "." {
			files, _ := os.ReadDir(logDir)
			for _, file := range files {
				// Skip active log file already added above
				if file.Name() == filepath.Base(logFilePath) {
					continue
				}
				if strings.HasPrefix(file.Name(), "discopanel") && strings.Contains(file.Name(), ".log") {
					fullPath := filepath.Join(logDir, file.Name())
					if err := addFileToTar(tarWriter, fullPath, filepath.Join("logs", file.Name())); err != nil {
						s.log.Warn("Failed to add log file %s: %v", file.Name(), err)
					}
				}
			}
		}
	}

	if len(serverIDs) > 0 {
		for _, serverID := range serverIDs {
			server, err := s.store.GetServer(ctx, serverID)
			if err != nil {
				s.log.Warn("Failed to get server %s for logs: %v", serverID, err)
				continue
			}

			targetPath := fmt.Sprintf("servers/%s/latest.log", server.Name)
			if err := addRootFileToTar(tarWriter, server.DataPath, "logs/latest.log", targetPath); err != nil && !errors.Is(err, os.ErrNotExist) {
				s.log.Warn("Failed to add server log for %s: %v", server.Name, err)
			}
		}
	}

	return nil
}

// Substrings indicating a key or column contains secrets
var secretNameMarkers = []string{"secret", "password", "passwd", "api_key", "apikey", "token"}

// Reports whether a column or key name contains secrets
func isSensitiveName(name string) bool {
	n := strings.ToLower(name)
	if strings.HasPrefix(n, "is_") || strings.HasSuffix(n, "_id") {
		return false
	}
	for _, marker := range secretNameMarkers {
		if strings.Contains(n, marker) {
			return true
		}
	}
	return false
}

// Adds a secret-scrubbed database snapshot to the tar archive
func (s *SupportService) addDatabaseToBundle(ctx context.Context, tarWriter *tar.Writer, tempDir string) error {
	copyPath := filepath.Join(tempDir, "discopanel-scrubbed.db")

	// Use VACUUM INTO for a WAL-consistent SQLite snapshot
	snapshotSQL := fmt.Sprintf("VACUUM INTO '%s'", strings.ReplaceAll(copyPath, "'", "''"))
	if err := s.store.DB().WithContext(ctx).Exec(snapshotSQL).Error; err != nil {
		return fmt.Errorf("failed to snapshot database: %w", err)
	}

	if err := scrubDatabaseCopy(copyPath); err != nil {
		return fmt.Errorf("failed to scrub database copy: %w", err)
	}

	return addFileToTar(tarWriter, copyPath, "database/discopanel.db")
}

// Redacts sensitive columns and truncates sessions in copied DB
func scrubDatabaseCopy(path string) error {
	db, err := gorm.Open(sqlite.Open(path), &gorm.Config{
		Logger: gormlogger.Default.LogMode(gormlogger.Silent),
	})
	if err != nil {
		return fmt.Errorf("failed to open database copy: %w", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		return fmt.Errorf("failed to get database handle: %w", err)
	}
	defer sqlDB.Close()

	var tables []string
	if err := db.Table("sqlite_master").Where("type = ?", "table").Pluck("name", &tables).Error; err != nil {
		return fmt.Errorf("failed to list tables: %w", err)
	}

	for _, table := range tables {
		// Drop all session rows containing live auth tokens
		if table == "sessions" {
			if err := db.Exec("DELETE FROM sessions").Error; err != nil {
				return fmt.Errorf("failed to truncate sessions: %w", err)
			}
			continue
		}

		var cols []struct{ Name string }
		if err := db.Raw(fmt.Sprintf("PRAGMA table_info(%q)", table)).Scan(&cols).Error; err != nil {
			return fmt.Errorf("failed to read columns of %s: %w", table, err)
		}
		colSet := make(map[string]bool, len(cols))
		for _, col := range cols {
			colSet[strings.ToLower(col.Name)] = true
			redact := isSensitiveName(col.Name)
			// Redact registration invite codes and PIN hashes
			if table == "registration_invites" && (strings.EqualFold(col.Name, "code") || strings.EqualFold(col.Name, "pin_hash")) {
				redact = true
			}
			if !redact {
				continue
			}
			stmt := fmt.Sprintf("UPDATE %q SET %q = 'REDACTED' WHERE %q IS NOT NULL AND %q != ''", table, col.Name, col.Name, col.Name)
			if err := db.Exec(stmt).Error; err != nil {
				return fmt.Errorf("failed to scrub %s.%s: %w", table, col.Name, err)
			}
		}

		// Redact sensitive system_settings rows matched by key name
		if table == "system_settings" {
			if err := db.Exec("UPDATE system_settings SET value = 'REDACTED' WHERE " + settingKeyPredicate()).Error; err != nil {
				return fmt.Errorf("failed to scrub system settings: %w", err)
			}
		}

		// Clear module private keys and redact environment override values
		if table == "modules" {
			if colSet["key_pem"] {
				if err := db.Exec(`UPDATE "modules" SET "key_pem" = '' WHERE "key_pem" IS NOT NULL AND "key_pem" != ''`).Error; err != nil {
					return fmt.Errorf("failed to scrub modules.key_pem: %w", err)
				}
			}
			if colSet["env_overrides"] {
				if err := scrubModuleEnvOverrides(db); err != nil {
					return fmt.Errorf("failed to scrub module env overrides: %w", err)
				}
			}
		}

		// Redact environment values inside server Docker overrides JSON
		if table == "servers" && colSet["docker_overrides"] {
			if err := scrubServerDockerOverrides(db); err != nil {
				return fmt.Errorf("failed to scrub server docker overrides: %w", err)
			}
		}

		// Redact sensitive fields inside scheduled task config JSON
		if table == "scheduled_tasks" {
			for _, col := range []string{"webhook_config", "config"} {
				if !colSet[col] {
					continue
				}
				if err := scrubTaskConfigColumn(db, col); err != nil {
					return fmt.Errorf("failed to scrub task %s: %w", col, err)
				}
			}
		}
	}

	// Run VACUUM to purge overwritten secret data from free pages
	if err := db.Exec("VACUUM").Error; err != nil {
		return fmt.Errorf("failed to vacuum database copy: %w", err)
	}
	return nil
}

// Builds SQL WHERE predicate matching sensitive setting keys
func settingKeyPredicate() string {
	parts := make([]string, 0, len(secretNameMarkers))
	for _, marker := range secretNameMarkers {
		parts = append(parts, fmt.Sprintf("lower(key) LIKE '%%%s%%'", marker))
	}
	return strings.Join(parts, " OR ")
}

// Redacts all environment override values while keeping keys
func scrubModuleEnvOverrides(db *gorm.DB) error {
	var rows []struct {
		ID           string
		EnvOverrides string
	}
	if err := db.Raw(`SELECT id, env_overrides FROM modules WHERE env_overrides IS NOT NULL AND env_overrides != ''`).Scan(&rows).Error; err != nil {
		return err
	}
	for _, row := range rows {
		var env map[string]any
		if err := json.Unmarshal([]byte(row.EnvOverrides), &env); err != nil {
			if err := db.Exec(`UPDATE modules SET env_overrides = '' WHERE id = ?`, row.ID).Error; err != nil {
				return err
			}
			continue
		}
		if len(env) == 0 {
			continue
		}
		for k := range env {
			env[k] = "[REDACTED]"
		}
		out, err := json.Marshal(env)
		if err != nil {
			return err
		}
		if err := db.Exec(`UPDATE modules SET env_overrides = ? WHERE id = ?`, string(out), row.ID).Error; err != nil {
			return err
		}
	}
	return nil
}

// Redacts environment map values inside server Docker overrides JSON
func scrubServerDockerOverrides(db *gorm.DB) error {
	var rows []struct {
		ID              string
		DockerOverrides string
	}
	if err := db.Raw(`SELECT id, docker_overrides FROM servers WHERE docker_overrides IS NOT NULL AND docker_overrides != ''`).Scan(&rows).Error; err != nil {
		return err
	}
	for _, row := range rows {
		var obj map[string]any
		if err := json.Unmarshal([]byte(row.DockerOverrides), &obj); err != nil {
			if err := db.Exec(`UPDATE servers SET docker_overrides = '' WHERE id = ?`, row.ID).Error; err != nil {
				return err
			}
			continue
		}
		envRaw, ok := obj["environment"]
		if !ok || envRaw == nil {
			continue
		}
		env, ok := envRaw.(map[string]any)
		if !ok {
			obj["environment"] = map[string]any{}
		} else {
			if len(env) == 0 {
				continue
			}
			for k := range env {
				env[k] = "[REDACTED]"
			}
		}
		out, err := json.Marshal(obj)
		if err != nil {
			return err
		}
		if err := db.Exec(`UPDATE servers SET docker_overrides = ? WHERE id = ?`, string(out), row.ID).Error; err != nil {
			return err
		}
	}
	return nil
}

// Strips credentials, paths, and queries from a webhook URL
func scrubWebhookURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "[REDACTED]"
	}
	return u.Scheme + "://" + u.Host + "/[REDACTED]"
}

// Redacts secrets, headers, and URLs in scheduled task JSON
func scrubTaskConfigColumn(db *gorm.DB, column string) error {
	var rows []struct {
		ID     string
		Config string
	}
	query := fmt.Sprintf(`SELECT id, %q AS config FROM scheduled_tasks WHERE %q IS NOT NULL AND %q != ''`, column, column, column)
	if err := db.Raw(query).Scan(&rows).Error; err != nil {
		return err
	}
	updateSQL := fmt.Sprintf(`UPDATE scheduled_tasks SET %q = ? WHERE id = ?`, column)
	for _, row := range rows {
		var m map[string]any
		if err := json.Unmarshal([]byte(row.Config), &m); err != nil {
			if err := db.Exec(updateSQL, "", row.ID).Error; err != nil {
				return err
			}
			continue
		}
		changed := false
		for k, v := range m {
			switch strings.ToLower(k) {
			case "secret":
				if v != nil && v != "" {
					m[k] = "[REDACTED]"
					changed = true
				}
			case "url":
				if str, ok := v.(string); ok && str != "" {
					m[k] = scrubWebhookURL(str)
					changed = true
				}
			case "headers":
				if hdrs, ok := v.(map[string]any); ok {
					if len(hdrs) > 0 {
						for hk := range hdrs {
							hdrs[hk] = "[REDACTED]"
						}
						changed = true
					}
				} else if v != nil {
					m[k] = "[REDACTED]"
					changed = true
				}
			default:
				if str, ok := v.(string); ok && str != "" && isSensitiveName(k) {
					m[k] = "[REDACTED]"
					changed = true
				}
			}
		}
		if !changed {
			continue
		}
		out, err := json.Marshal(m)
		if err != nil {
			return err
		}
		if err := db.Exec(updateSQL, string(out), row.ID).Error; err != nil {
			return err
		}
	}
	return nil
}

// Adds server configuration files to the bundle
func (s *SupportService) addServerPropertiesToBundle(ctx context.Context, tarWriter *tar.Writer, serverIDs []string) error {
	var servers []*v1.Server
	var err error

	if len(serverIDs) > 0 {
		for _, id := range serverIDs {
			server, err := s.store.GetServer(ctx, id)
			if err == nil {
				servers = append(servers, server)
			}
		}
	} else {
		servers, err = s.store.ListServers(ctx)
		if err != nil {
			return fmt.Errorf("failed to list servers: %w", err)
		}
	}

	for _, server := range servers {
		serverConfig, err := s.store.GetServerProperties(ctx, server.Id)
		if err != nil {
			s.log.Warn("Failed to get config for server %s: %v", server.Name, err)
			continue
		}

		configData, err := redactedConfigJSON(serverConfig)
		if err != nil {
			s.log.Warn("Failed to marshal config for server %s: %v", server.Name, err)
			continue
		}

		header := &tar.Header{
			Name:    fmt.Sprintf("configs/servers/%s_config.json", server.Name),
			Size:    int64(len(configData)),
			Mode:    0644,
			ModTime: time.Now(),
		}

		if err := tarWriter.WriteHeader(header); err != nil {
			return fmt.Errorf("failed to write config header for %s: %w", server.Name, err)
		}

		if _, err := tarWriter.Write(configData); err != nil {
			return fmt.Errorf("failed to write config content for %s: %w", server.Name, err)
		}

		targetPath := fmt.Sprintf("configs/servers/%s_server.properties", server.Name)
		if err := addRedactedPropertiesFromRoot(tarWriter, server.DataPath, "server.properties", targetPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			s.log.Warn("Failed to add server.properties for %s: %v", server.Name, err)
		}
	}

	return nil
}

// Marshals a settings message with secret values redacted
func redactedConfigJSON(cfg proto.Message) ([]byte, error) {
	raw, err := protojson.Marshal(cfg)
	if err != nil {
		return nil, err
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	for k, v := range m {
		if str, ok := v.(string); ok && str != "" && isSensitiveName(k) {
			m[k] = "REDACTED"
		}
	}
	return json.MarshalIndent(m, "", "  ")
}

// Copies a confined properties file with secret values redacted
func addRedactedPropertiesFromRoot(tw *tar.Writer, rootDir, relPath, destPath string) error {
	root, err := os.OpenRoot(rootDir)
	if err != nil {
		return err
	}
	defer root.Close()

	info, err := root.Lstat(relPath)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("refusing non-regular file %s", relPath)
	}

	file, err := root.Open(relPath)
	if err != nil {
		return err
	}
	defer file.Close()

	stat, err := file.Stat()
	if err != nil {
		return err
	}
	if !stat.Mode().IsRegular() {
		return fmt.Errorf("refusing non-regular file %s", relPath)
	}

	data, err := io.ReadAll(file)
	if err != nil {
		return err
	}

	lines := strings.Split(string(data), "\n")
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		key, val, ok := strings.Cut(trimmed, "=")
		if !ok || strings.TrimSpace(val) == "" {
			continue
		}
		// Normalize dots and dashes before matching secret markers
		normalized := strings.NewReplacer(".", "_", "-", "_").Replace(strings.TrimSpace(key))
		if isSensitiveName(normalized) {
			lines[i] = strings.TrimSpace(key) + "=REDACTED"
		}
	}

	content := []byte(strings.Join(lines, "\n"))
	header := &tar.Header{
		Name:    destPath,
		Size:    int64(len(content)),
		Mode:    0644,
		ModTime: time.Now(),
	}
	if err := tw.WriteHeader(header); err != nil {
		return err
	}
	_, err = tw.Write(content)
	return err
}

// Adds system and configuration information to bundle
func (s *SupportService) addSystemInfoToBundle(ctx context.Context, tarWriter *tar.Writer) error {
	servers, _ := s.store.ListServers(ctx)

	var dockerInfo *v1.DockerInfo
	if s.docker != nil {
		dockerClient := s.docker.GetDockerClient()
		if dockerClient != nil {
			info, err := dockerClient.Info(ctx)
			if err == nil {
				dockerInfo = &v1.DockerInfo{
					Version:     info.ServerVersion,
					Containers:  int32(info.Containers),
					Images:      int32(info.Images),
					MemoryLimit: info.MemTotal,
					Cpus:        int32(info.NCPU),
				}
			}
		}
	}

	// Read active proxy settings from database rows
	proxyEnabled := false
	var proxyPorts []int32
	if proxyConfig, _, err := s.store.GetProxyConfig(ctx); err == nil {
		proxyEnabled = proxyConfig.Enabled
	}
	listeners, listenersErr := s.store.ListProxyListeners(ctx)
	if listenersErr == nil {
		for _, l := range listeners {
			if l.Enabled {
				proxyPorts = append(proxyPorts, l.Port)
			}
		}
	}

	configInfo := &v1.ConfigInfo{
		StorageDir:     s.config.Storage.DataDir,
		TempDir:        s.config.Storage.TempDir,
		DatabasePath:   s.config.Database.Path,
		ProxyEnabled:   proxyEnabled,
		ProxyPorts:     proxyPorts,
		ServerHost:     s.config.Server.Host,
		ServerPort:     s.config.Server.Port,
		LoggingEnabled: s.config.Logging.Enabled,
		LogFilePath:    s.config.Logging.FilePath,
		LogMaxSize:     int32(s.config.Logging.MaxSize),
	}

	var proxyConfigInfo *v1.ProxyConfigInfo
	if proxyEnabled {
		proxyConfig, _, err := s.store.GetProxyConfig(ctx)
		if err == nil {
			proxyConfigInfo = &v1.ProxyConfigInfo{
				Enabled:   proxyConfig.Enabled,
				Hostnames: proxyConfig.Hostnames,
			}
			if listenersErr == nil {
				for _, listener := range listeners {
					proxyConfigInfo.Listeners = append(proxyConfigInfo.Listeners, &v1.ProxyListenerInfo{
						Name:      listener.Name,
						Port:      int32(listener.Port),
						Enabled:   listener.Enabled,
						IsDefault: listener.IsDefault,
					})
				}
			}
		}
	}

	serverSummaries := make([]*v1.ServerSummary, 0, len(servers))
	for _, server := range servers {
		serverSummaries = append(serverSummaries, &v1.ServerSummary{
			Id:          server.Id,
			Name:        server.Name,
			ModLoader:   server.ModLoader,
			McVersion:   server.McVersion,
			Status:      server.Status,
			Port:        int32(server.Port),
			Memory:      int32(server.Memory),
			AutoStart:   server.AutoStart,
			DockerImage: server.DockerImage,
		})
	}

	systemInfo := &v1.SystemInfo{
		Timestamp:   time.Now().Format(time.RFC3339),
		Version:     config.ResolvedVersion(),
		ServerCount: int32(len(servers)),
		Config:      configInfo,
		Docker:      dockerInfo,
		ProxyConfig: proxyConfigInfo,
		Servers:     serverSummaries,
	}

	jsonData, err := protojson.MarshalOptions{Multiline: true, Indent: "  "}.Marshal(systemInfo)
	if err != nil {
		return fmt.Errorf("failed to marshal system info: %w", err)
	}

	header := &tar.Header{
		Name:    "system-info.json",
		Size:    int64(len(jsonData)),
		Mode:    0644,
		ModTime: time.Now(),
	}

	if err := tarWriter.WriteHeader(header); err != nil {
		return fmt.Errorf("failed to write system info header: %w", err)
	}

	if _, err := tarWriter.Write(jsonData); err != nil {
		return fmt.Errorf("failed to write system info content: %w", err)
	}

	return nil
}

// Adds a confined regular file to the tar archive
func addRootFileToTar(tw *tar.Writer, rootDir, relPath, destPath string) error {
	root, err := os.OpenRoot(rootDir)
	if err != nil {
		return err
	}
	defer root.Close()

	info, err := root.Lstat(relPath)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("refusing non-regular file %s", relPath)
	}

	file, err := root.Open(relPath)
	if err != nil {
		return err
	}
	defer file.Close()

	stat, err := file.Stat()
	if err != nil {
		return err
	}
	if !stat.Mode().IsRegular() {
		return fmt.Errorf("refusing non-regular file %s", relPath)
	}

	header := &tar.Header{
		Name:    destPath,
		Size:    stat.Size(),
		Mode:    0644,
		ModTime: stat.ModTime(),
	}

	if err := tw.WriteHeader(header); err != nil {
		return err
	}

	_, err = io.Copy(tw, io.LimitReader(file, stat.Size()))
	return err
}

// Adds a file to the tar archive
func addFileToTar(tw *tar.Writer, sourcePath, destPath string) error {
	file, err := os.Open(sourcePath)
	if err != nil {
		return err
	}
	defer file.Close()

	stat, err := file.Stat()
	if err != nil {
		return err
	}

	header := &tar.Header{
		Name:    destPath,
		Size:    stat.Size(),
		Mode:    0644,
		ModTime: stat.ModTime(),
	}

	if err := tw.WriteHeader(header); err != nil {
		return err
	}

	_, err = io.Copy(tw, file)
	return err
}

// Checks if a file exists
func fileExists(path string) bool {
	_, err := os.Stat(path)
	return !os.IsNotExist(err)
}

// Returns the application log file content
func (s *SupportService) GetApplicationLogs(ctx context.Context, req *connect.Request[v1.GetApplicationLogsRequest]) (*connect.Response[v1.GetApplicationLogsResponse], error) {
	logFilePath := s.log.GetLogFilePath()
	if logFilePath == "" {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("logging to file is not enabled"))
	}

	if !fileExists(logFilePath) {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("log file not found"))
	}

	content, size, err := readFileTail(logFilePath, maxAppLogTailBytes)
	if err != nil {
		s.log.Error("Failed to read log file: %v", err)
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to read log file"))
	}

	content = lastLines(content, int(req.Msg.Tail))

	return connect.NewResponse(&v1.GetApplicationLogsResponse{
		Content:  string(content),
		Filename: filepath.Base(logFilePath),
		Size:     size,
	}), nil
}
