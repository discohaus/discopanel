package handlers

import (
	"errors"
	"io/fs"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/discohaus/discopanel/pkg/files"
	"github.com/discohaus/discopanel/pkg/logger"
	"github.com/discohaus/discopanel/pkg/transfer"
)

type boundDownloadRoot struct {
	root      string
	expiresAt time.Time
}

var (
	downloadRootsMu sync.Mutex
	downloadRoots   = map[string]boundDownloadRoot{}
)

// Records the jail root directory for a download session
func BindDownloadRoot(sessionID, rootDir string, expiresAt time.Time) {
	if sessionID == "" || rootDir == "" {
		return
	}
	now := time.Now()
	downloadRootsMu.Lock()
	for id, entry := range downloadRoots {
		if !entry.expiresAt.IsZero() && now.After(entry.expiresAt) {
			delete(downloadRoots, id)
		}
	}
	downloadRoots[sessionID] = boundDownloadRoot{
		root:      filepath.Clean(rootDir),
		expiresAt: expiresAt,
	}
	downloadRootsMu.Unlock()
}

func lookupDownloadRoot(sessionID string) string {
	now := time.Now()
	downloadRootsMu.Lock()
	defer downloadRootsMu.Unlock()
	for id, entry := range downloadRoots {
		if !entry.expiresAt.IsZero() && now.After(entry.expiresAt) {
			delete(downloadRoots, id)
		}
	}
	if entry, ok := downloadRoots[sessionID]; ok {
		return entry.root
	}
	return ""
}

// Opens a download session file jailed inside its root directory
func openDownloadFile(session *transfer.DownloadSession, tempDir string) (*os.File, os.FileInfo, error) {
	rootDir := lookupDownloadRoot(session.ID)
	if rootDir == "" {
		if session.DeleteAfter && tempDir != "" && files.Within(tempDir, session.FilePath) {
			rootDir = filepath.Clean(tempDir)
		} else {
			// Reject leaf symlinks when no explicit root was registered
			linfo, err := os.Lstat(session.FilePath)
			if err != nil {
				return nil, nil, err
			}
			if linfo.Mode()&os.ModeSymlink != 0 {
				return nil, nil, fs.ErrPermission
			}
			rootDir = filepath.Dir(session.FilePath)
		}
	}

	rel, err := filepath.Rel(rootDir, session.FilePath)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return nil, nil, fs.ErrPermission
	}
	if files.LinkEscapes(rootDir, rel) {
		return nil, nil, fs.ErrPermission
	}

	file, stat, err := files.OpenFileUnder(rootDir, rel)
	if err != nil {
		return nil, nil, err
	}
	if !stat.Mode().IsRegular() {
		file.Close()
		return nil, nil, fs.ErrPermission
	}
	return file, stat, nil
}

// Handles GET download streaming with range resume
func NewDownloadStreamHandler(downloadManager *transfer.DownloadManager, log *logger.Logger) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}

		sessionID := strings.TrimPrefix(r.URL.Path, "/api/v1/download/")
		if sessionID == "" || strings.Contains(sessionID, "/") {
			http.Error(w, "invalid session_id", http.StatusBadRequest)
			return
		}

		// Expiring session ID from an authenticated RPC grants access
		session, err := downloadManager.GetSession(sessionID)
		if err != nil {
			http.Error(w, "download session not found or expired", http.StatusNotFound)
			return
		}

		file, stat, err := openDownloadFile(session, downloadManager.TempDir())
		if err != nil {
			log.Error("Failed to open download file %s: %v", session.Filename, err)
			switch {
			case errors.Is(err, fs.ErrNotExist):
				http.Error(w, "download file not found", http.StatusNotFound)
			case errors.Is(err, fs.ErrPermission):
				http.Error(w, "download file not allowed", http.StatusForbidden)
			default:
				http.Error(w, "download file not available", http.StatusInternalServerError)
			}
			return
		}
		defer file.Close()

		// Extend write deadline for large downloads
		rc := http.NewResponseController(w)
		if err := rc.SetWriteDeadline(time.Now().Add(30 * time.Minute)); err != nil {
			log.Warn("Failed to set write deadline: %v", err)
		}

		// Format Content-Disposition safely to prevent header injection
		disposition := mime.FormatMediaType("attachment", map[string]string{"filename": filepath.Base(session.Filename)})
		if disposition == "" {
			disposition = "attachment"
		}
		w.Header().Set("Content-Disposition", disposition)

		// Serve file with range and conditional request support
		http.ServeContent(w, r, session.Filename, stat.ModTime(), file)
	})
}
