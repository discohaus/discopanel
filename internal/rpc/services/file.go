package services

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"
	storage "github.com/discohaus/discopanel/internal/db"
	"github.com/discohaus/discopanel/internal/docker"
	"github.com/discohaus/discopanel/internal/metrics"
	"github.com/discohaus/discopanel/internal/rpc/handlers"
	"github.com/discohaus/discopanel/pkg/files"
	"github.com/discohaus/discopanel/pkg/logger"
	v1 "github.com/discohaus/discopanel/pkg/proto/discopanel/v1"
	"github.com/discohaus/discopanel/pkg/proto/discopanel/v1/discopanelv1connect"
	"github.com/discohaus/discopanel/pkg/transfer"
	"github.com/google/uuid"
)

var _ discopanelv1connect.FileServiceHandler = (*FileService)(nil)

// Max file size allowed for inline read and write RPCs
const MaxInlineFileBytes = 10 << 20

// Tracks an in-progress or completed extraction
type extractionOp struct {
	mu             sync.Mutex
	ServerID       string
	State          v1.ExtractionState
	FilesExtracted atomic.Int32
	Error          string
	CompletedAt    time.Time
}

// Handles server, host, and container file operations
type FileService struct {
	store           *storage.Store
	docker          *docker.Client
	rec             *metrics.Recorder
	log             *logger.Logger
	uploadManager   *transfer.UploadManager
	downloadManager *transfer.DownloadManager
	extractions     sync.Map
}

// Creates a new file service
func NewFileService(store *storage.Store, docker *docker.Client, uploadManager *transfer.UploadManager, downloadManager *transfer.DownloadManager, rec *metrics.Recorder, log *logger.Logger) *FileService {
	svc := &FileService{
		store:           store,
		docker:          docker,
		rec:             rec,
		log:             log,
		uploadManager:   uploadManager,
		downloadManager: downloadManager,
	}
	go svc.cleanupExtractions()
	return svc
}

// Lists files in a server directory
func (s *FileService) ListFiles(ctx context.Context, req *connect.Request[v1.ListFilesRequest]) (*connect.Response[v1.ListFilesResponse], error) {
	msg := req.Msg

	server, err := getServer(ctx, s.store, msg.ServerId)
	if err != nil {
		return nil, err
	}

	path := msg.Path
	if path == "" {
		path = "."
	}

	fullPath, err := files.ResolveUserPath(server.DataPath, path)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid path"))
	}

	jail, err := os.OpenRoot(server.DataPath)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to open server directory"))
	}
	defer jail.Close()
	maxDepth := 0
	if msg.Tree {
		maxDepth = 10
	}
	rel, err := serverRel(server, fullPath)
	if err != nil {
		return nil, err
	}
	lsFiles, err := s.listDirectoryTree(jail, rel, 0, maxDepth)

	if err != nil {
		s.log.Error("Failed to list files: %v", err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to list files"))
	}

	return connect.NewResponse(&v1.ListFilesResponse{
		Files: lsFiles,
	}), nil
}

// Reads a server file inline within size limits
func (s *FileService) GetFile(ctx context.Context, req *connect.Request[v1.GetFileRequest]) (*connect.Response[v1.GetFileResponse], error) {
	msg := req.Msg

	server, err := getServer(ctx, s.store, msg.ServerId)
	if err != nil {
		return nil, err
	}

	fullPath, err := files.ResolveUserPath(server.DataPath, msg.Path)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid path"))
	}

	rel, err := serverRel(server, fullPath)
	if err != nil {
		return nil, err
	}

	// Open through os.Root to prevent symlink TOCTOU escapes
	f, info, err := files.OpenUserFileUnder(server.DataPath, rel)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, connect.NewError(connect.CodeNotFound, errors.New("file not found"))
		}
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to access file"))
	}
	defer f.Close()

	if info.IsDir() {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("path is a directory"))
	}
	if !info.Mode().IsRegular() {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("path is not a regular file"))
	}

	// Reject oversized files so callers use the download endpoint
	if info.Size() > MaxInlineFileBytes {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("file too large to open, download it instead"))
	}

	content, err := io.ReadAll(io.LimitReader(f, MaxInlineFileBytes+1))
	if err != nil {
		s.log.Error("Failed to read file: %v", err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to read file"))
	}
	if len(content) > MaxInlineFileBytes {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("file too large to open, download it instead"))
	}

	mimeType := http.DetectContentType(content)

	return connect.NewResponse(&v1.GetFileResponse{
		Content:  content,
		MimeType: mimeType,
	}), nil
}

// Moves a completed chunked upload into a server directory
func (s *FileService) SaveUploadedFile(ctx context.Context, req *connect.Request[v1.SaveUploadedFileRequest]) (*connect.Response[v1.SaveUploadedFileResponse], error) {
	msg := req.Msg

	if msg.UploadSessionId == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("upload_session_id is required"))
	}

	server, err := getServer(ctx, s.store, msg.ServerId)
	if err != nil {
		return nil, err
	}

	tempPath, originalFilename, err := s.uploadManager.GetTempPath(msg.UploadSessionId)
	if err != nil {
		s.log.Error("Failed to get upload session: %v", err)
		return nil, connect.NewError(connect.CodeNotFound, errors.New("upload session not found or not completed"))
	}

	targetFilename := msg.Filename
	if targetFilename == "" {
		targetFilename = originalFilename
	}

	if strings.Contains(targetFilename, "/") || strings.Contains(targetFilename, "\\") {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("filename cannot contain path separators"))
	}

	targetPath := msg.DestinationPath
	if targetPath == "" {
		targetPath = "."
	}

	fullPath, err := files.ResolveUserPath(server.DataPath, targetPath)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid path"))
	}

	destRel, err := filepath.Rel(server.DataPath, filepath.Join(fullPath, targetFilename))
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid path"))
	}
	if _, err := files.ResolveUserPath(server.DataPath, destRel); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid path"))
	}
	// Move upload safely within server dir and match ownership
	if err := files.MoveFileUnder(server.DataPath, destRel, tempPath); err != nil {
		s.log.Error("Failed to move file: %v", err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to save file"))
	}

	s.uploadManager.CleanupSession(msg.UploadSessionId)

	uploadedPath := filepath.Join(targetPath, targetFilename)
	s.rec.Record(ctx, server.Id, v1.ServerActionKind_SERVER_ACTION_KIND_FILE_UPLOAD, metrics.Attrs{"path": uploadedPath}, "uploaded file %s", uploadedPath)

	return connect.NewResponse(&v1.SaveUploadedFileResponse{
		Message: "File uploaded successfully",
		Path:    uploadedPath,
	}), nil
}

// Writes updated file contents inline within size limits
func (s *FileService) UpdateFile(ctx context.Context, req *connect.Request[v1.UpdateFileRequest]) (*connect.Response[v1.UpdateFileResponse], error) {
	msg := req.Msg

	server, err := getServer(ctx, s.store, msg.ServerId)
	if err != nil {
		return nil, err
	}

	fullPath, err := files.ResolveUserPath(server.DataPath, msg.Path)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid path"))
	}

	// Enforce the same size cap as inline reads
	if len(msg.Content) > MaxInlineFileBytes {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("file too large to save inline, upload it instead"))
	}

	// Write safely inside the server data directory
	rel, err := filepath.Rel(server.DataPath, fullPath)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid path"))
	}
	if err := files.WriteFileUnder(server.DataPath, rel, msg.Content, 0644); err != nil {
		s.log.Error("Failed to write file: %v", err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to update file"))
	}
	s.rec.Record(ctx, server.Id, v1.ServerActionKind_SERVER_ACTION_KIND_FILE_EDIT, metrics.Attrs{"path": msg.Path}, "edited file %s", msg.Path)

	return connect.NewResponse(&v1.UpdateFileResponse{
		Message: "File updated successfully",
		Path:    msg.Path,
	}), nil
}

// Deletes one or more server files or directories
func (s *FileService) DeleteFile(ctx context.Context, req *connect.Request[v1.DeleteFileRequest]) (*connect.Response[v1.DeleteFileResponse], error) {
	msg := req.Msg

	server, err := getServer(ctx, s.store, msg.ServerId)
	if err != nil {
		return nil, err
	}

	// Prefer bulk paths and fall back to single path
	paths := msg.Paths
	if len(paths) == 0 && msg.Path != "" {
		paths = []string{msg.Path}
	}
	if len(paths) == 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("no paths specified"))
	}

	for _, p := range paths {
		fullPath, err := files.ResolveUserEntryPath(server.DataPath, p)
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid path: %s", p))
		}
		if fullPath == filepath.Clean(server.DataPath) {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("cannot delete server root directory"))
		}

		linfo, err := os.Lstat(fullPath)
		if err != nil {
			if os.IsNotExist(err) {
				continue // Skip already-deleted files in bulk
			}
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to access %s", p))
		}

		// Remove symlinks themselves without following their targets
		rel, relErr := serverRel(server, fullPath)
		if relErr != nil {
			return nil, relErr
		}
		if linfo.Mode()&os.ModeSymlink != 0 {
			err = files.UnlinkUnder(server.DataPath, rel)
		} else {
			err = files.RemoveUnder(server.DataPath, rel)
		}
		if err != nil {
			s.log.Error("Failed to delete %s: %v", p, err)
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to delete %s", p))
		}
	}
	s.rec.Record(ctx, server.Id, v1.ServerActionKind_SERVER_ACTION_KIND_FILE_DELETE, metrics.Attrs{"paths": strings.Join(paths, ", ")}, "deleted %s", strings.Join(paths, ", "))

	return connect.NewResponse(&v1.DeleteFileResponse{}), nil
}

// Renames a server file or directory
func (s *FileService) RenameFile(ctx context.Context, req *connect.Request[v1.RenameFileRequest]) (*connect.Response[v1.RenameFileResponse], error) {
	msg := req.Msg

	if msg.NewName == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("new name cannot be empty"))
	}

	if strings.Contains(msg.NewName, "/") || strings.Contains(msg.NewName, "\\") {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("name cannot contain path separators"))
	}

	server, err := getServer(ctx, s.store, msg.ServerId)
	if err != nil {
		return nil, err
	}

	oldFullPath, err := files.ResolveUserPath(server.DataPath, msg.Path)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid path"))
	}

	dir := filepath.Dir(msg.Path)
	newPath := filepath.Join(dir, msg.NewName)

	newFullPath, err := files.ResolveUserPath(server.DataPath, newPath)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid new path"))
	}

	if _, err := os.Stat(oldFullPath); err != nil {
		if os.IsNotExist(err) {
			return nil, connect.NewError(connect.CodeNotFound, errors.New("file not found"))
		}
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to access file"))
	}

	if _, err := os.Stat(newFullPath); err == nil {
		return nil, connect.NewError(connect.CodeAlreadyExists, errors.New("a file or folder with that name already exists"))
	}

	oldRel, err := serverRel(server, oldFullPath)
	if err != nil {
		return nil, err
	}
	newRel, err := serverRel(server, newFullPath)
	if err != nil {
		return nil, err
	}
	if err := files.RenameUnder(server.DataPath, oldRel, newRel); err != nil {
		s.log.Error("Failed to rename file: %v", err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to rename file"))
	}
	s.rec.Record(ctx, server.Id, v1.ServerActionKind_SERVER_ACTION_KIND_FILE_RENAME, metrics.Attrs{"from": msg.Path, "to": newPath}, "renamed %s to %s", msg.Path, msg.NewName)

	return connect.NewResponse(&v1.RenameFileResponse{
		Message: "File renamed successfully",
		NewPath: newPath,
	}), nil
}

// Reports whether name is a safe single extraction folder segment
func isSafeExtractFolder(name string) bool {
	if name == "" || name == "." || name == ".." || files.IsStatePath(name) {
		return false
	}
	if strings.ContainsAny(name, "/\\") || filepath.Base(name) != name {
		return false
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

// Extracts an archive asynchronously into a sibling folder
func (s *FileService) ExtractArchive(ctx context.Context, req *connect.Request[v1.ExtractArchiveRequest]) (*connect.Response[v1.ExtractArchiveResponse], error) {
	msg := req.Msg

	server, err := getServer(ctx, s.store, msg.ServerId)
	if err != nil {
		return nil, err
	}

	fullArchivePath, err := files.ResolveUserPath(server.DataPath, msg.Path)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid archive path"))
	}
	archiveRel, err := serverRel(server, fullArchivePath)
	if err != nil {
		return nil, err
	}

	f, info, err := files.OpenUserFileUnder(server.DataPath, archiveRel)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, connect.NewError(connect.CodeNotFound, errors.New("archive not found"))
		}
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to access archive"))
	}
	f.Close()

	if info.IsDir() {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("path is a directory, not an archive"))
	}
	if !info.Mode().IsRegular() {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("path is not a regular file"))
	}

	archiveName := filepath.Base(archiveRel)
	folderName := strings.TrimSuffix(archiveName, filepath.Ext(archiveName))
	// Strip double extensions like .tar.gz case-insensitively
	if strings.HasSuffix(strings.ToLower(folderName), ".tar") {
		folderName = folderName[:len(folderName)-4]
	}
	if !isSafeExtractFolder(folderName) {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid archive name"))
	}

	destRel := filepath.Join(filepath.Dir(archiveRel), folderName)
	destFull, err := files.ResolveUserPath(server.DataPath, destRel)
	if err != nil || destFull == filepath.Clean(server.DataPath) || files.LinkEscapes(server.DataPath, destRel) {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid extraction destination"))
	}
	if linfo, lerr := os.Lstat(destFull); lerr == nil && linfo.Mode()&os.ModeSymlink != 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid extraction destination"))
	}

	opID := uuid.New().String()
	op := &extractionOp{ServerID: server.Id, State: v1.ExtractionState_EXTRACTION_STATE_EXTRACTING}
	s.extractions.Store(opID, op)

	bgCtx := detach(ctx)
	go func() {
		_, err := files.ExtractArchiveUnder(bgCtx, server.DataPath, archiveRel, destRel, &op.FilesExtracted)
		op.mu.Lock()
		if err != nil {
			op.Error = err.Error()
			op.State = v1.ExtractionState_EXTRACTION_STATE_FAILED
		} else {
			op.State = v1.ExtractionState_EXTRACTION_STATE_COMPLETED
		}
		op.CompletedAt = time.Now()
		op.mu.Unlock()
		if err != nil {
			s.log.Error("Extraction %s failed: %v", opID, err)
		} else {
			s.rec.Record(bgCtx, server.Id, v1.ServerActionKind_SERVER_ACTION_KIND_FILE_EXTRACT, metrics.Attrs{"archive": msg.Path, "files": strconv.Itoa(int(op.FilesExtracted.Load()))}, "extracted %s (%d files)", msg.Path, op.FilesExtracted.Load())
			s.log.Info("Extraction %s completed: %d files", opID, op.FilesExtracted.Load())
		}
	}()

	return connect.NewResponse(&v1.ExtractArchiveResponse{
		OperationId: opID,
	}), nil
}

// Returns progress for an async archive extraction
func (s *FileService) GetExtractionStatus(ctx context.Context, req *connect.Request[v1.GetExtractionStatusRequest]) (*connect.Response[v1.GetExtractionStatusResponse], error) {
	val, ok := s.extractions.Load(req.Msg.OperationId)
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("extraction operation not found"))
	}
	op := val.(*extractionOp)

	// Enforce server scope on extraction status lookups
	if op.ServerID != req.Msg.ServerId {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("extraction operation not found"))
	}

	op.mu.Lock()
	state, opErr := op.State, op.Error
	op.mu.Unlock()
	return connect.NewResponse(&v1.GetExtractionStatusResponse{
		State:          state,
		FilesExtracted: op.FilesExtracted.Load(),
		Error:          opErr,
	}), nil
}

// Removes finished extraction ops after 1 hour
func (s *FileService) cleanupExtractions() {
	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()
	for range ticker.C {
		cutoff := time.Now().Add(-1 * time.Hour)
		s.extractions.Range(func(key, value any) bool {
			op := value.(*extractionOp)
			op.mu.Lock()
			expired := !op.CompletedAt.IsZero() && op.CompletedAt.Before(cutoff)
			op.mu.Unlock()
			if expired {
				s.extractions.Delete(key)
			}
			return true
		})
	}
}

// Computes relative path inside server dir for safe operations
func serverRel(server *v1.Server, full string) (string, error) {
	rel, err := filepath.Rel(server.DataPath, full)
	if err != nil {
		return "", connect.NewError(connect.CodeInvalidArgument, errors.New("invalid path"))
	}
	return rel, nil
}

// Creates a new directory
func (s *FileService) CreateFolder(ctx context.Context, req *connect.Request[v1.CreateFolderRequest]) (*connect.Response[v1.CreateFolderResponse], error) {
	msg := req.Msg

	server, err := getServer(ctx, s.store, msg.ServerId)
	if err != nil {
		return nil, err
	}

	fullPath, err := files.ResolveUserPath(server.DataPath, msg.Path)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid path"))
	}

	rel, err := serverRel(server, fullPath)
	if err != nil {
		return nil, err
	}
	if err := files.MkdirAllUnder(server.DataPath, rel); err != nil {
		s.log.Error("Failed to create folder: %v", err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to create folder"))
	}
	s.rec.Record(ctx, server.Id, v1.ServerActionKind_SERVER_ACTION_KIND_FILE_MKDIR, metrics.Attrs{"path": msg.Path}, "created folder %s", msg.Path)

	return connect.NewResponse(&v1.CreateFolderResponse{
		Message: "Folder created successfully",
	}), nil
}

// Moves a file or directory to a new location
func (s *FileService) MoveFile(ctx context.Context, req *connect.Request[v1.MoveFileRequest]) (*connect.Response[v1.MoveFileResponse], error) {
	msg := req.Msg

	server, err := getServer(ctx, s.store, msg.ServerId)
	if err != nil {
		return nil, err
	}

	srcFull, err := files.ResolveUserPath(server.DataPath, msg.SourcePath)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid path"))
	}
	dstFull, err := files.ResolveUserPath(server.DataPath, msg.DestinationPath)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid path"))
	}

	if _, err := os.Stat(srcFull); err != nil {
		if os.IsNotExist(err) {
			return nil, connect.NewError(connect.CodeNotFound, errors.New("source not found"))
		}
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to access source"))
	}

	// Prevent moving a directory inside itself
	if files.Within(srcFull, dstFull) {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("destination is inside the source"))
	}

	if _, err := os.Stat(dstFull); err == nil {
		return nil, connect.NewError(connect.CodeAlreadyExists, errors.New("a file or folder with that name already exists"))
	}

	srcRel, err := serverRel(server, srcFull)
	if err != nil {
		return nil, err
	}
	dstRel, err := serverRel(server, dstFull)
	if err != nil {
		return nil, err
	}

	// Fall back to copy and delete across filesystems
	if err := files.RenameUnder(server.DataPath, srcRel, dstRel); err != nil {
		if copyErr := files.CopyUnder(server.DataPath, srcRel, dstRel); copyErr != nil {
			s.log.Error("Failed to move %s: %v, copy fallback: %v", msg.SourcePath, err, copyErr)
			return nil, connect.NewError(connect.CodeInternal, errors.New("failed to move file"))
		}
		if rmErr := files.RemoveUnder(server.DataPath, srcRel); rmErr != nil {
			s.log.Error("Failed to remove %s after moving it: %v", msg.SourcePath, rmErr)
		}
	}
	s.rec.Record(ctx, server.Id, v1.ServerActionKind_SERVER_ACTION_KIND_FILE_MOVE, metrics.Attrs{"from": msg.SourcePath, "to": msg.DestinationPath}, "moved %s to %s", msg.SourcePath, msg.DestinationPath)

	return connect.NewResponse(&v1.MoveFileResponse{
		Message: "File moved successfully",
	}), nil
}

// Copies a file or directory
func (s *FileService) CopyFile(ctx context.Context, req *connect.Request[v1.CopyFileRequest]) (*connect.Response[v1.CopyFileResponse], error) {
	msg := req.Msg

	server, err := getServer(ctx, s.store, msg.ServerId)
	if err != nil {
		return nil, err
	}

	srcFull, err := files.ResolveUserPath(server.DataPath, msg.SourcePath)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid path"))
	}
	dstFull, err := files.ResolveUserPath(server.DataPath, msg.DestinationPath)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid path"))
	}

	srcInfo, err := os.Stat(srcFull)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, connect.NewError(connect.CodeNotFound, errors.New("source not found"))
		}
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to access source"))
	}

	// Generate unique copy name when source equals destination
	if srcFull == dstFull {
		dstFull = uniqueCopyPath(dstFull, srcInfo.IsDir())
	}

	// Prevent infinite recursion when copying directory into itself
	if srcInfo.IsDir() && files.Within(srcFull, dstFull) {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("destination is inside the source"))
	}

	srcRel, err := serverRel(server, srcFull)
	if err != nil {
		return nil, err
	}
	dstRel, err := serverRel(server, dstFull)
	if err != nil {
		return nil, err
	}
	if err := files.CopyUnder(server.DataPath, srcRel, dstRel); err != nil {
		s.log.Error("Failed to copy %s: %v", msg.SourcePath, err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to copy file"))
	}

	return connect.NewResponse(&v1.CopyFileResponse{
		Message: "File copied successfully",
	}), nil
}

// Creates a zip archive from selected paths
func (s *FileService) CreateArchive(ctx context.Context, req *connect.Request[v1.CreateArchiveRequest]) (*connect.Response[v1.CreateArchiveResponse], error) {
	msg := req.Msg

	server, err := getServer(ctx, s.store, msg.ServerId)
	if err != nil {
		return nil, err
	}

	if len(msg.Paths) == 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("no paths specified"))
	}

	for _, p := range msg.Paths {
		if _, err := files.ResolveUserPath(server.DataPath, p); err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid path: %s", p))
		}
	}

	archiveName := msg.ArchiveName
	if archiveName == "" {
		archiveName = fmt.Sprintf("archive_%s.zip", time.Now().Format("20060102_150405"))
	}
	if files.IsStatePath(archiveName) || files.IsStatePath(msg.DestinationPath) {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid archive path"))
	}
	if !strings.HasSuffix(archiveName, ".zip") {
		archiveName += ".zip"
	}

	destDir := msg.DestinationPath
	if destDir == "" {
		destDir = "."
	}
	destFull, err := files.ResolveUserPath(server.DataPath, filepath.Join(destDir, archiveName))
	if err != nil || destFull == filepath.Clean(server.DataPath) {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid destination path"))
	}

	destRel, err := serverRel(server, destFull)
	if err != nil {
		return nil, err
	}

	// Stage zip inside os.Root to prevent symlink TOCTOU writes
	count, err := files.CreateZipArchiveUnder(msg.Paths, server.DataPath, destRel, true)
	if err != nil {
		s.log.Error("Failed to create archive: %v", err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to create archive"))
	}

	s.rec.Record(ctx, server.Id, v1.ServerActionKind_SERVER_ACTION_KIND_FILE_ARCHIVE, metrics.Attrs{"path": destRel}, "created archive %s", destRel)
	return connect.NewResponse(&v1.CreateArchiveResponse{
		Message:       "Archive created successfully",
		ArchivePath:   destRel,
		FilesArchived: int32(count),
	}), nil
}

// Creates a temporary zip archive and returns a download session
func (s *FileService) DownloadArchive(ctx context.Context, req *connect.Request[v1.DownloadArchiveRequest]) (*connect.Response[v1.DownloadArchiveResponse], error) {
	msg := req.Msg

	server, err := getServer(ctx, s.store, msg.ServerId)
	if err != nil {
		return nil, err
	}

	if len(msg.Paths) == 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("no paths specified"))
	}

	for _, p := range msg.Paths {
		if _, err := files.ResolveUserPath(server.DataPath, p); err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid path: %s", p))
		}
	}

	filename := "download.zip"
	if len(msg.Paths) == 1 {
		base := filepath.Base(msg.Paths[0])
		filename = strings.TrimSuffix(base, filepath.Ext(base)) + ".zip"
	}

	tempPath := filepath.Join(s.downloadManager.TempDir(), fmt.Sprintf("download-%s.zip", time.Now().Format("20060102-150405.000")))
	_, err = files.CreateZipArchive(msg.Paths, server.DataPath, tempPath, true)
	if err != nil {
		s.log.Error("Failed to create download archive: %v", err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to create archive"))
	}

	info, err := os.Stat(tempPath)
	if err != nil {
		os.Remove(tempPath)
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to stat archive"))
	}

	// Register temporary archive for cleanup after session expires
	session := s.downloadManager.InitSession(tempPath, filename, info.Size(), true)
	handlers.BindDownloadRoot(session.ID, s.downloadManager.TempDir(), session.ExpiresAt)

	return connect.NewResponse(&v1.DownloadArchiveResponse{
		SessionId: session.ID,
		Filename:  filename,
		TotalSize: info.Size(),
	}), nil
}

// Initializes a download session for a single server file
func (s *FileService) InitFileDownload(ctx context.Context, req *connect.Request[v1.InitFileDownloadRequest]) (*connect.Response[v1.InitFileDownloadResponse], error) {
	msg := req.Msg

	server, err := getServer(ctx, s.store, msg.ServerId)
	if err != nil {
		return nil, err
	}

	fullPath, err := files.ResolveUserPath(server.DataPath, msg.Path)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid path"))
	}
	rel, err := serverRel(server, fullPath)
	if err != nil {
		return nil, err
	}

	f, info, err := files.OpenUserFileUnder(server.DataPath, rel)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, connect.NewError(connect.CodeNotFound, errors.New("file not found"))
		}
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to access file"))
	}
	f.Close()

	if info.IsDir() {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("path is a directory, use DownloadArchive instead"))
	}
	if !info.Mode().IsRegular() {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("path is not a regular file"))
	}

	filename := filepath.Base(msg.Path)
	session := s.downloadManager.InitSession(fullPath, filename, info.Size(), false)
	handlers.BindDownloadRoot(session.ID, server.DataPath, session.ExpiresAt)

	return connect.NewResponse(&v1.InitFileDownloadResponse{
		SessionId: session.ID,
		Filename:  filename,
		TotalSize: info.Size(),
	}), nil
}

// Lists a host directory for the admin path picker
func (s *FileService) ListHostFiles(ctx context.Context, req *connect.Request[v1.ListHostFilesRequest]) (*connect.Response[v1.ListHostFilesResponse], error) {
	path := req.Msg.Path
	if files.IsStatePath(path) {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid path"))
	}
	if path == "" {
		path = string(filepath.Separator)
	}
	// Resolve relative paths from panel working directory
	if !filepath.IsAbs(path) {
		abs, err := filepath.Abs(path)
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid path"))
		}
		path = abs
	}
	path = filepath.Clean(path)

	if resolved, err := filepath.EvalSymlinks(path); err == nil && files.IsStatePath(resolved) {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid path"))
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, connect.NewError(connect.CodeNotFound, errors.New("directory not found"))
		}
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("failed to read directory"))
	}

	lsFiles := make([]*v1.FileInfo, 0, len(entries))
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil {
			continue
		}
		if files.IsStatePath(entry.Name()) {
			continue
		}
		full := filepath.Join(path, entry.Name())
		isDir := entry.IsDir()
		// Follow symlinks so admins can browse symlinked directories
		if entry.Type()&fs.ModeSymlink != 0 {
			if resolved, err := filepath.EvalSymlinks(full); err == nil && files.IsStatePath(resolved) {
				continue
			}
			if target, terr := os.Stat(full); terr == nil {
				isDir = target.IsDir()
			}
		}
		lsFiles = append(lsFiles, &v1.FileInfo{
			Name:     entry.Name(),
			Path:     full,
			IsDir:    isDir,
			Size:     info.Size(),
			Modified: info.ModTime().Unix(),
		})
	}

	return connect.NewResponse(&v1.ListHostFilesResponse{
		Path:  path,
		Files: lsFiles,
	}), nil
}

// Lists a directory inside a running container
func (s *FileService) ListContainerFiles(ctx context.Context, req *connect.Request[v1.ListContainerFilesRequest]) (*connect.Response[v1.ListContainerFilesResponse], error) {
	msg := req.Msg

	path := msg.Path
	if path == "" {
		path = "/"
	}
	if !strings.HasPrefix(path, "/") || files.IsStatePath(path) {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("path must be absolute"))
	}
	path = filepath.Clean(path)

	var containerID string
	if msg.ModuleId != "" {
		module, err := s.store.GetModule(ctx, msg.ModuleId)
		if err != nil {
			return nil, connect.NewError(connect.CodeNotFound, errors.New("module not found"))
		}
		// Verify module belongs to the requested server scope
		if module.ServerId != msg.ServerId {
			return nil, connect.NewError(connect.CodeNotFound, errors.New("module not found"))
		}
		containerID = module.ContainerId
	} else {
		server, err := getServer(ctx, s.store, msg.ServerId)
		if err != nil {
			return nil, err
		}
		containerID = server.ContainerId
	}
	if containerID == "" {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("the container has not been created yet, type the path instead"))
	}

	// Resolve aliases inside the container, where the panel cannot use EvalSymlinks.
	resolved, _, err := s.docker.Exec(ctx, containerID, []string{"readlink", "-f", "--", path})
	if err != nil || files.IsStatePath(strings.TrimSuffix(resolved, "\n")) || strings.HasPrefix(resolved, docker.ExecTruncatedPrefix) {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid directory path"))
	}
	stdout, _, err := s.docker.Exec(ctx, containerID, []string{"ls", "-1Ap", "--", path})
	if err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("the container is not running or cannot list this path"))
	}
	// Fail rather than returning a truncated directory listing
	if strings.HasPrefix(stdout, docker.ExecTruncatedPrefix) {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("this path holds too many entries to list, type the path instead"))
	}

	var lsFiles []*v1.FileInfo
	for _, line := range strings.Split(stdout, "\n") {
		name := strings.TrimRight(line, "\r")
		if name == "" || files.IsStatePath(name) {
			continue
		}
		isDir := strings.HasSuffix(name, "/")
		name = strings.TrimSuffix(name, "/")
		lsFiles = append(lsFiles, &v1.FileInfo{
			Name:  name,
			Path:  filepath.Join(path, name),
			IsDir: isDir,
		})
	}

	return connect.NewResponse(&v1.ListContainerFilesResponse{
		Path:  path,
		Files: lsFiles,
	}), nil
}

// Generates a unique copy filename avoiding collisions
func uniqueCopyPath(fullPath string, isDir bool) string {
	dir := filepath.Dir(fullPath)
	base := filepath.Base(fullPath)

	var stem, ext string
	if isDir {
		stem = base
	} else {
		ext = filepath.Ext(base)
		stem = strings.TrimSuffix(base, ext)
	}

	candidate := filepath.Join(dir, stem+" (copy)"+ext)
	for i := 2; ; i++ {
		if _, err := os.Lstat(candidate); os.IsNotExist(err) {
			return candidate
		}
		candidate = filepath.Join(dir, fmt.Sprintf("%s (copy %d)%s", stem, i, ext))
	}
}

func (s *FileService) listDirectoryTree(jail *os.Root, path string, depth, maxDepth int) ([]*v1.FileInfo, error) {
	dir, err := jail.Open(path)
	if err != nil {
		return nil, err
	}
	entries, err := dir.ReadDir(-1)
	dir.Close()
	if err != nil {
		return nil, err
	}
	slices.SortFunc(entries, func(a, b fs.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
	lsFiles := make([]*v1.FileInfo, 0, len(entries))
	for _, entry := range entries {
		relPath := filepath.Join(path, entry.Name())
		if _, err := files.ResolveUserEntryPath(jail.Name(), relPath); err != nil {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		fileInfo := &v1.FileInfo{
			Name:       entry.Name(),
			Path:       relPath,
			IsDir:      entry.IsDir(),
			Size:       info.Size(),
			Modified:   info.ModTime().Unix(),
			IsEditable: !entry.IsDir() && files.IsTextFileIn(jail, relPath),
		}

		if entry.IsDir() && depth < maxDepth {
			children, err := s.listDirectoryTree(jail, relPath, depth+1, maxDepth)
			if err == nil {
				fileInfo.Children = children
			}
		}

		lsFiles = append(lsFiles, fileInfo)
	}

	return lsFiles, nil
}
