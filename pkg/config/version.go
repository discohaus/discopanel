package config

import (
	"debug/buildinfo"
	"os"
	"path/filepath"
	"strings"
)

// Fallback version string when build metadata is missing
const UnknownVersion = "unknown"

// Resolves version from env, ldflags, home file, or VCS
func ResolvedVersion() string {
	if v := AppVersion(); v != "" {
		return v
	}

	// Check ~/.discopanel version file before VCS build info
	if home, err := os.UserHomeDir(); err == nil {
		versionFile := filepath.Join(home, ".discopanel")
		if data, err := os.ReadFile(versionFile); err == nil {
			if v := strings.TrimSpace(string(data)); v != "" {
				return v
			}
		}
	}

	info, err := buildinfo.ReadFile(os.Args[0])
	if err != nil {
		return UnknownVersion
	}
	for _, setting := range info.Settings {
		if setting.Key == "vcs.revision" {
			return setting.Value
		}
	}
	return UnknownVersion
}
