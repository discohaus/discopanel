package services

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/discohaus/discopanel/internal/metrics"
	"github.com/discohaus/discopanel/pkg/files"
	"github.com/discohaus/discopanel/pkg/minecraft"
	v1 "github.com/discohaus/discopanel/pkg/proto/discopanel/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Returns backup directory for a server or empty string
func (s *ServerService) backupDirFor(server *v1.Server) string {
	if s.config == nil || s.config.Storage.BackupDir == "" || server.DataPath == "" {
		return ""
	}
	return filepath.Join(s.config.Storage.BackupDir, filepath.Base(server.DataPath))
}

// Lists server backup archives sorted newest first
func (s *ServerService) ListBackups(ctx context.Context, req *connect.Request[v1.ListBackupsRequest]) (*connect.Response[v1.ListBackupsResponse], error) {
	server, err := getServer(ctx, s.store, req.Msg.Id)
	if err != nil {
		return nil, err
	}
	dir := s.backupDirFor(server)
	if dir == "" {
		return connect.NewResponse(&v1.ListBackupsResponse{}), nil
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		return connect.NewResponse(&v1.ListBackupsResponse{}), nil
	}
	backups := make([]*v1.Backup, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".zip") {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		backups = append(backups, &v1.Backup{
			FileName:  entry.Name(),
			Size:      info.Size(),
			CreatedAt: timestamppb.New(info.ModTime()),
		})
	}
	sort.Slice(backups, func(i, j int) bool {
		return backups[i].CreatedAt.AsTime().After(backups[j].CreatedAt.AsTime())
	})
	return connect.NewResponse(&v1.ListBackupsResponse{Backups: backups}), nil
}

// Extracts an uploaded world archive into server data dir
func (s *ServerService) importUploadedWorld(server *v1.Server, sessionID string) (string, error) {
	archivePath, _, err := s.uploadManager.GetTempPath(sessionID)
	if err != nil {
		return "", fmt.Errorf("upload session not found or not completed")
	}
	defer s.uploadManager.CleanupSession(sessionID)

	staging, err := os.MkdirTemp(server.DataPath, ".world-import-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(staging)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	if _, err := files.ExtractArchive(ctx, archivePath, staging, nil); err != nil {
		return "", fmt.Errorf("could not extract world archive: %w", err)
	}

	worldRoot, err := findLevelDatRoot(staging)
	if err != nil {
		return "", err
	}

	levelName := "world"
	if info, err := minecraft.ReadLevelDat(filepath.Join(worldRoot, "level.dat")); err == nil {
		if info.LevelName != "" {
			levelName = files.SanitizePathName(info.LevelName)
		}
		if info.VersionName != "" {
			server.McVersion = info.VersionName
		}
	}

	dest := filepath.Join(server.DataPath, levelName)
	if err := os.Rename(worldRoot, dest); err != nil {
		if err := files.CopyDir(worldRoot, dest); err != nil {
			return "", fmt.Errorf("could not place world directory: %w", err)
		}
	}
	return levelName, nil
}

// Locates directory containing level.dat at root or one level down
func findLevelDatRoot(staging string) (string, error) {
	if _, err := os.Stat(filepath.Join(staging, "level.dat")); err == nil {
		return staging, nil
	}
	entries, err := os.ReadDir(staging)
	if err != nil {
		return "", err
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		candidate := filepath.Join(staging, entry.Name())
		if _, err := os.Stat(filepath.Join(candidate, "level.dat")); err == nil {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("archive holds no level.dat")
}

// Restores world files from a backup on stopped servers
func (s *ServerService) RestoreBackup(ctx context.Context, req *connect.Request[v1.RestoreBackupRequest]) (*connect.Response[v1.RestoreBackupResponse], error) {
	server, err := getServer(ctx, s.store, req.Msg.Id)
	if err != nil {
		return nil, err
	}
	dir := s.backupDirFor(server)
	if dir == "" {
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("backups are not configured"))
	}

	switch server.Status {
	case v1.ServerStatus_SERVER_STATUS_STOPPED, v1.ServerStatus_SERVER_STATUS_ERROR:
	default:
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("stop the server before restoring"))
	}

	if req.Msg.FileName == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid backup name"))
	}
	archivePath, err := files.ResolveUserPath(dir, req.Msg.FileName)
	if err != nil || archivePath == filepath.Clean(dir) {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid backup name"))
	}
	info, err := os.Stat(archivePath)
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("backup not found"))
	}
	if !info.Mode().IsRegular() {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid backup name"))
	}

	// Back up current world before overwriting during restore
	if worldDirs, err := files.FindWorldDirs(server.DataPath); err == nil && len(worldDirs) > 0 {
		rels := make([]string, 0, len(worldDirs))
		for _, w := range worldDirs {
			if rel, err := filepath.Rel(server.DataPath, w); err == nil {
				rels = append(rels, rel)
			}
		}
		safety := filepath.Join(dir, fmt.Sprintf("pre-restore_%s.zip", time.Now().UTC().Format("20060102-150405")))
		if _, err := files.CreateZipArchive(rels, server.DataPath, safety, true); err != nil {
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to snapshot current world: %w", err))
		}
	}

	if err := restoreBackupArchive(ctx, archivePath, server.DataPath); err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to restore backup: %w", err))
	}

	s.rec.Record(ctx, server.Id, v1.ServerActionKind_SERVER_ACTION_KIND_BACKUP_RESTORE, metrics.Attrs{"file": req.Msg.FileName}, "restored backup %s", req.Msg.FileName)
	return connect.NewResponse(&v1.RestoreBackupResponse{
		Message: fmt.Sprintf("Restored %s", req.Msg.FileName),
	}), nil
}

// Extracts backup into staging and swaps restored entries atomically
func restoreBackupArchive(ctx context.Context, archivePath, dataPath string) error {
	if err := os.MkdirAll(dataPath, 0755); err != nil {
		return err
	}
	staging, err := os.MkdirTemp(dataPath, ".restore-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(staging)

	if _, err := files.ExtractArchive(ctx, archivePath, staging, nil); err != nil {
		return err
	}

	entries, err := os.ReadDir(staging)
	if err != nil {
		return err
	}
	if len(entries) == 0 {
		return fmt.Errorf("backup archive is empty")
	}

	rollbackDir, err := os.MkdirTemp(dataPath, ".restore-old-*")
	if err != nil {
		return err
	}

	stagingName := filepath.Base(staging)
	rollbackName := filepath.Base(rollbackDir)
	var movedAside []string
	var placed []string

	rollback := func() {
		for _, name := range placed {
			_ = os.RemoveAll(filepath.Join(dataPath, name))
		}
		for _, name := range movedAside {
			_ = os.Rename(filepath.Join(rollbackDir, name), filepath.Join(dataPath, name))
		}
		_ = os.RemoveAll(rollbackDir)
	}

	for _, entry := range entries {
		name := entry.Name()
		if files.IsStatePath(name) {
			rollback()
			return fs.ErrPermission
		}
		if name == stagingName || name == rollbackName {
			continue
		}
		src := filepath.Join(staging, name)
		dst := filepath.Join(dataPath, name)

		// Move existing colliding entries aside so stale files disappear
		if _, err := os.Lstat(dst); err == nil {
			if err := os.Rename(dst, filepath.Join(rollbackDir, name)); err != nil {
				rollback()
				return err
			}
			movedAside = append(movedAside, name)
		} else if !errors.Is(err, fs.ErrNotExist) {
			rollback()
			return err
		}

		if err := os.Rename(src, dst); err != nil {
			rollback()
			return err
		}
		placed = append(placed, name)
	}

	_ = os.RemoveAll(rollbackDir)
	return nil
}
