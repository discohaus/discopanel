package transfer

import (
	"os"
	"time"

	"github.com/discohaus/discopanel/pkg/logger"
	"github.com/google/uuid"
)

// Active download session metadata
type DownloadSession struct {
	ID          string
	FilePath    string
	Filename    string
	TotalSize   int64
	DeleteAfter bool // Deletes FilePath when session expires or cleans up
	ExpiresAt   time.Time
}

func (s *DownloadSession) expiry() time.Time {
	return s.ExpiresAt
}

// Manages download sessions and temporary file cleanup
type DownloadManager struct {
	store      *store[*DownloadSession]
	tempDir    string
	sessionTTL time.Duration
	log        *logger.Logger
}

// Creates a download manager with periodic session cleanup
func NewDownloadManager(tempDir string, sessionTTL time.Duration, log *logger.Logger) *DownloadManager {
	if err := os.MkdirAll(tempDir, 0755); err != nil {
		log.Error("Failed to create download temp directory: %v", err)
	}
	return &DownloadManager{
		store: newStore("download", log, func(s *DownloadSession) {
			if s.DeleteAfter && s.FilePath != "" {
				os.Remove(s.FilePath)
			}
		}),
		tempDir:    tempDir,
		sessionTTL: sessionTTL,
		log:        log,
	}
}

func (m *DownloadManager) TempDir() string {
	return m.tempDir
}

// Registers a downloadable file, optionally deleted on cleanup
func (m *DownloadManager) InitSession(filePath, filename string, totalSize int64, deleteAfter bool) *DownloadSession {
	session := &DownloadSession{
		ID:          uuid.New().String(),
		FilePath:    filePath,
		Filename:    filename,
		TotalSize:   totalSize,
		DeleteAfter: deleteAfter,
		ExpiresAt:   time.Now().Add(m.sessionTTL),
	}
	m.store.put(session.ID, session)
	// Log only ID prefix since full ID authorizes download
	m.log.Info("Download session created: %s (file: %s, size: %d)", session.ID[:8], filename, totalSize)
	return session
}

func (m *DownloadManager) GetSession(id string) (*DownloadSession, error) {
	session, ok := m.store.get(id)
	if !ok {
		return nil, ErrSessionNotFound
	}
	if time.Now().After(session.ExpiresAt) {
		m.store.remove(id)
		return nil, ErrSessionExpired
	}
	return session, nil
}

func (m *DownloadManager) CleanupSession(id string) {
	m.store.remove(id)
}

func (m *DownloadManager) Stop() {
	m.store.stop()
}
