package services

import (
	"archive/zip"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	storage "github.com/nickheyer/discopanel/internal/db"
)

// mrpackIndexFile is the metadata file at the root of a Modrinth .mrpack archive.
// See https://support.modrinth.com/en/articles/8802351-modrinth-modpack-format-mrpack
const mrpackIndexFile = "modrinth.index.json"

// maxMrpackIndexSize caps how much of modrinth.index.json is read.
const maxMrpackIndexSize = 32 << 20

// mrpackIndex holds the fields of modrinth.index.json that DiscoPanel uses.
type mrpackIndex struct {
	FormatVersion int               `json:"formatVersion"`
	Game          string            `json:"game"`
	VersionID     string            `json:"versionId"`
	Name          string            `json:"name"`
	Summary       string            `json:"summary,omitempty"`
	Dependencies  map[string]string `json:"dependencies"`
}

// mrpackLoaders maps Modrinth dependency keys to mod loaders, in priority order.
var mrpackLoaders = []struct {
	key    string
	loader storage.ModLoader
}{
	{"neoforge", storage.ModLoaderNeoForge},
	{"forge", storage.ModLoaderForge},
	{"quilt-loader", storage.ModLoaderQuilt},
	{"fabric-loader", storage.ModLoaderFabric},
}

// isMrpackPath reports whether a file name or path refers to a Modrinth .mrpack.
func isMrpackPath(name string) bool {
	return strings.HasSuffix(strings.ToLower(name), ".mrpack")
}

// readMrpackIndex finds and parses modrinth.index.json in an opened .mrpack archive.
func readMrpackIndex(zr *zip.Reader) (*mrpackIndex, error) {
	var indexFile *zip.File
	for _, f := range zr.File {
		if f.Name == mrpackIndexFile {
			indexFile = f
			break
		}
	}
	if indexFile == nil {
		return nil, fmt.Errorf("no %s found in modpack", mrpackIndexFile)
	}

	rc, err := indexFile.Open()
	if err != nil {
		return nil, fmt.Errorf("failed to read %s", mrpackIndexFile)
	}
	defer rc.Close()

	return parseMrpackIndex(io.LimitReader(rc, maxMrpackIndexSize))
}

// parseMrpackIndex decodes and validates the contents of modrinth.index.json.
func parseMrpackIndex(r io.Reader) (*mrpackIndex, error) {
	var index mrpackIndex
	if err := json.NewDecoder(r).Decode(&index); err != nil {
		return nil, fmt.Errorf("invalid %s", mrpackIndexFile)
	}
	if index.Game != "" && index.Game != "minecraft" {
		return nil, fmt.Errorf("unsupported game %q in %s", index.Game, mrpackIndexFile)
	}
	if index.Name == "" {
		return nil, fmt.Errorf("missing name in %s", mrpackIndexFile)
	}
	if index.Dependencies["minecraft"] == "" {
		return nil, fmt.Errorf("missing minecraft dependency in %s", mrpackIndexFile)
	}
	return &index, nil
}

// MinecraftVersion returns the Minecraft version the pack depends on.
func (m *mrpackIndex) MinecraftVersion() string {
	return m.Dependencies["minecraft"]
}

// ModLoader returns the mod loader declared in the pack dependencies, if any.
func (m *mrpackIndex) ModLoader() (storage.ModLoader, bool) {
	for _, l := range mrpackLoaders {
		if m.Dependencies[l.key] != "" {
			return l.loader, true
		}
	}
	return "", false
}
