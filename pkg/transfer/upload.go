package transfer

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/discohaus/discopanel/pkg/logger"
	"github.com/google/uuid"
)

// Active chunked or streamed upload session
type UploadSession struct {
	ID             string
	Filename       string
	TotalSize      int64
	ChunkSize      int32
	TotalChunks    int32
	ReceivedChunks map[int32]bool
	BytesReceived  int64
	TempPath       string
	ExpiresAt      time.Time
	Completed      bool
	mu             sync.Mutex
	file           *os.File
	streaming      bool
	released       bool
	removeOnClose  bool
}

func (s *UploadSession) expiry() time.Time {
	return s.ExpiresAt
}

// Invalidate the session immediately. A stream blocked in Read owns the
// file until it returns, so cancellation and cleanup never wait on the client.
func (s *UploadSession) release(remove bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.released = true
	s.removeOnClose = remove
	if !s.streaming {
		s.closeFile()
	}
}

// Caller holds mu and no stream is using the file.
func (s *UploadSession) closeFile() {
	if s.file != nil {
		s.file.Close()
		s.file = nil
	}
	if s.removeOnClose {
		os.Remove(s.TempPath)
	}
}

// Manages active upload sessions and temporary files
type UploadManager struct {
	store         *store[*UploadSession]
	tempDir       string
	sessionTTL    time.Duration
	maxUploadSize int64
	log           *logger.Logger
}

func NewUploadManager(tempDir string, sessionTTL time.Duration, maxUploadSize int64, log *logger.Logger) *UploadManager {
	if err := os.MkdirAll(tempDir, 0755); err != nil {
		log.Error("Failed to create upload temp directory: %v", err)
	}
	return &UploadManager{
		store: newStore("upload", log, func(s *UploadSession) {
			s.release(true)
		}),
		tempDir:       tempDir,
		sessionTTL:    sessionTTL,
		maxUploadSize: maxUploadSize,
		log:           log,
	}
}

func (m *UploadManager) InitSession(filename string, totalSize int64, chunkSize int32) (*UploadSession, error) {
	if m.maxUploadSize > 0 && totalSize > m.maxUploadSize {
		return nil, ErrFileTooLarge
	}

	totalChunks := int32((totalSize + int64(chunkSize) - 1) / int64(chunkSize))
	if totalChunks == 0 {
		totalChunks = 1
	}

	sessionID := uuid.New().String()
	tempPath := filepath.Join(m.tempDir, fmt.Sprintf("upload-%s-%s", sessionID, sanitizeFilename(filename)))

	file, err := os.Create(tempPath)
	if err != nil {
		return nil, fmt.Errorf("failed to create temp file: %w", err)
	}

	// Pre-allocate file size for efficient random writes
	if err := file.Truncate(totalSize); err != nil {
		file.Close()
		os.Remove(tempPath)
		return nil, fmt.Errorf("failed to allocate file space: %w", err)
	}

	session := &UploadSession{
		ID:             sessionID,
		Filename:       filename,
		TotalSize:      totalSize,
		ChunkSize:      chunkSize,
		TotalChunks:    totalChunks,
		ReceivedChunks: make(map[int32]bool),
		TempPath:       tempPath,
		ExpiresAt:      time.Now().Add(m.sessionTTL),
		file:           file,
	}
	m.store.put(sessionID, session)
	m.log.Info("Upload session created: %s (file: %s, size: %d, chunks: %d)", sessionID, filename, totalSize, totalChunks)
	return session, nil
}

func (m *UploadManager) GetSession(id string) (*UploadSession, error) {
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

// Writes an indexed chunk to the session temp file
func (m *UploadManager) WriteChunk(sessionID string, chunkIndex int32, data []byte) (completed bool, err error) {
	session, err := m.GetSession(sessionID)
	if err != nil {
		return false, err
	}

	session.mu.Lock()
	defer session.mu.Unlock()

	if session.Completed {
		return true, ErrSessionCompleted
	}
	if session.released {
		return false, ErrSessionNotFound
	}
	// Indexed bytes may be discontiguous. Keep them separate from a stream's resume offset.
	if session.streaming || (session.BytesReceived > 0 && len(session.ReceivedChunks) == 0) {
		return false, ErrUploadConflict
	}
	if chunkIndex < 0 || chunkIndex >= session.TotalChunks {
		return false, ErrInvalidChunk
	}
	// Non-final chunks must match the configured chunk size
	expected := int64(session.ChunkSize)
	if chunkIndex == session.TotalChunks-1 {
		expected = session.TotalSize - int64(session.ChunkSize)*int64(session.TotalChunks-1)
	}
	if int64(len(data)) != expected {
		return false, ErrInvalidChunk
	}
	// Ignore duplicate uploads of already received chunks
	if session.ReceivedChunks[chunkIndex] {
		return session.Completed, nil
	}

	offset := int64(chunkIndex) * int64(session.ChunkSize)
	if _, err = session.file.WriteAt(data, offset); err != nil {
		return false, fmt.Errorf("failed to write chunk: %w", err)
	}

	session.ReceivedChunks[chunkIndex] = true
	session.BytesReceived += int64(len(data))

	if session.BytesReceived == session.TotalSize {
		m.finishFile(session)
	}
	return session.Completed, nil
}

// Syncs and closes completed session file while holding mu
func (m *UploadManager) finishFile(session *UploadSession) {
	sessionID := session.ID
	session.Completed = true
	if err := session.file.Sync(); err != nil {
		m.log.Error("Failed to sync file for session %s: %v", sessionID, err)
	}
	if err := session.file.Close(); err != nil {
		m.log.Error("Failed to close file for session %s: %v", sessionID, err)
	}
	session.file = nil
	m.log.Info("Upload session completed: %s", sessionID)
}

// A stream's BytesReceived is a contiguous prefix, unlike indexed chunks.
func (s *UploadSession) beginStream(offset int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case s.Completed:
		return ErrSessionCompleted
	case s.released:
		return ErrSessionNotFound
	case s.streaming || len(s.ReceivedChunks) != 0:
		return ErrUploadConflict
	case offset < 0 || offset > s.TotalSize || offset != s.BytesReceived:
		return ErrInvalidOffset
	}
	s.streaming = true
	return nil
}

func (s *UploadSession) endStream() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.streaming = false
	if s.released {
		s.closeFile()
	}
}

// Writes reader data at the resume offset reported by GetSessionStatus.
func (m *UploadManager) WriteStream(sessionID string, r io.Reader, offset int64) (bytesWritten int64, completed bool, err error) {
	session, err := m.GetSession(sessionID)
	if err != nil {
		return 0, false, err
	}
	if err := session.beginStream(offset); err != nil {
		return 0, err == ErrSessionCompleted, err
	}
	defer session.endStream()

	buf := make([]byte, 256*1024)
	for {
		n, readErr := r.Read(buf)
		if time.Now().After(session.ExpiresAt) {
			m.store.remove(sessionID)
			return bytesWritten, false, ErrSessionExpired
		}
		written, completed, err := m.appendStream(session, buf[:n], readErr == io.EOF)
		bytesWritten += int64(written)
		if err != nil {
			return bytesWritten, false, err
		}
		if readErr == io.EOF {
			return bytesWritten, completed, nil
		}
		if readErr != nil {
			return bytesWritten, false, readErr
		}
	}
}

// Recheck cancellation after each read, including EOF with no data.
func (m *UploadManager) appendStream(s *UploadSession, data []byte, eof bool) (int, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.released {
		return 0, false, ErrSessionNotFound
	}
	if int64(len(data)) > s.TotalSize-s.BytesReceived {
		return 0, false, ErrFileTooLarge
	}
	if len(data) > 0 {
		n, err := s.file.WriteAt(data, s.BytesReceived)
		s.BytesReceived += int64(n)
		if err != nil {
			return n, false, fmt.Errorf("failed to write: %w", err)
		}
	}
	if eof && s.BytesReceived == s.TotalSize {
		m.finishFile(s)
	}
	return len(data), s.Completed, nil
}

// Returns chunk indices not yet received for a session
func (m *UploadManager) GetMissingChunks(sessionID string) ([]int32, error) {
	session, err := m.GetSession(sessionID)
	if err != nil {
		return nil, err
	}

	session.mu.Lock()
	defer session.mu.Unlock()

	var missing []int32
	for i := int32(0); i < session.TotalChunks; i++ {
		if !session.ReceivedChunks[i] {
			missing = append(missing, i)
		}
	}
	return missing, nil
}

// Returns the temp file path for a completed session
func (m *UploadManager) GetTempPath(sessionID string) (string, string, error) {
	session, err := m.GetSession(sessionID)
	if err != nil {
		return "", "", err
	}

	session.mu.Lock()
	defer session.mu.Unlock()

	if !session.Completed {
		return "", "", errors.New("upload not completed")
	}
	return session.TempPath, session.Filename, nil
}

func (m *UploadManager) GetSessionStatus(sessionID string) (bytesReceived int64, totalBytes int64, chunksReceived int32, totalChunks int32, completed bool, tempPath string, err error) {
	session, err := m.GetSession(sessionID)
	if err != nil {
		return 0, 0, 0, 0, false, "", err
	}

	session.mu.Lock()
	defer session.mu.Unlock()

	tempPathResult := ""
	if session.Completed {
		tempPathResult = session.TempPath
	}
	return session.BytesReceived, session.TotalSize, int32(len(session.ReceivedChunks)), session.TotalChunks, session.Completed, tempPathResult, nil
}

// Cancels an upload session and removes its temp file
func (m *UploadManager) Cancel(sessionID string) error {
	session, ok := m.store.take(sessionID)
	if !ok {
		return ErrSessionNotFound
	}
	session.release(true)
	m.log.Info("Upload session cancelled: %s", sessionID)
	return nil
}

// Removes session state after caller moves the temp file
func (m *UploadManager) CleanupSession(sessionID string) error {
	session, ok := m.store.take(sessionID)
	if !ok {
		return nil
	}
	session.release(false)
	m.log.Info("Upload session cleaned up: %s", sessionID)
	return nil
}

func (m *UploadManager) Stop() {
	m.store.stop()
}

// Strips non-alphanumeric characters from uploaded filenames
func sanitizeFilename(filename string) string {
	result := make([]byte, 0, len(filename))
	for i := 0; i < len(filename); i++ {
		c := filename[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '.' || c == '-' || c == '_' {
			result = append(result, c)
		}
	}
	if len(result) == 0 {
		return "upload"
	}
	return string(result)
}
