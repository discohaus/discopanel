package hub

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// Filename storing the persisted install ID under data dir
const InstallIDFile = "install_id"

var installIDPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

// Reports whether id is 32 lowercase hex characters
func ValidInstallID(id string) bool {
	return installIDPattern.MatchString(id)
}

// Generates a random 32-character hex install ID
func NewInstallID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("draw install id: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}

// Loads or generates a persisted install ID file
func LoadInstallID(dataDir string) (string, error) {
	path := filepath.Join(dataDir, InstallIDFile)
	raw, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("read %s: %w", path, err)
	}
	if err == nil {
		id := strings.TrimSpace(string(raw))
		if ValidInstallID(id) {
			if err := os.Chmod(path, 0o600); err != nil {
				return "", fmt.Errorf("chmod %s: %w", path, err)
			}
			return id, nil
		}
	}
	id, err := NewInstallID()
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return "", fmt.Errorf("create %s: %w", dataDir, err)
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(id+"\n"), 0o600); err != nil {
		return "", fmt.Errorf("write %s: %w", tmp, err)
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		os.Remove(tmp)
		return "", fmt.Errorf("chmod %s: %w", tmp, err)
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return "", fmt.Errorf("persist %s: %w", path, err)
	}
	return id, nil
}
