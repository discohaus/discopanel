package provisioner

import (
	"archive/zip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/discohaus/discopanel/pkg/hub"
	"github.com/discohaus/discopanel/pkg/minecraft"
	v1 "github.com/discohaus/discopanel/pkg/proto/discopanel/v1"
	"golang.org/x/sync/errgroup"
)

// Public FTB modpack API base URL
func ftbAPIBase() string {
	return hub.FTB() + "/v1/modpacks/public/modpack"
}

// FTB modpack version manifest payload
type ftbVersionManifest struct {
	Status  string `json:"status"`
	Message string `json:"message"`
	Name    string `json:"name"`
	Targets []struct {
		Type    string `json:"type"`
		Name    string `json:"name"`
		Version string `json:"version"`
	} `json:"targets"`
	Files []ftbFile `json:"files"`
}

// Single file entry in an FTB manifest
type ftbFile struct {
	Path       string   `json:"path"`
	Name       string   `json:"name"`
	URL        string   `json:"url"`
	Mirrors    []string `json:"mirrors"`
	Sha1       string   `json:"sha1"`
	ClientOnly bool     `json:"clientonly"`
}

// Patterns matching pack and version IDs in FTB scripts
var (
	ftbPackIDRe    = regexp.MustCompile(`pack_id\W{0,3}(\d+)`)
	ftbVersionIDRe = regexp.MustCompile(`version_id\W{0,3}(\d+)`)
)

// Extracts FTB pack and version IDs from zip scripts
func ftbInstallerRef(reader *zip.Reader) (int, int, bool) {
	for _, f := range reader.File {
		base := strings.ToLower(path.Base(f.Name))
		if base != "install.sh" && base != "install.bat" {
			continue
		}
		if f.UncompressedSize64 > 1<<20 {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			continue
		}
		data, err := io.ReadAll(io.LimitReader(rc, 1<<20))
		rc.Close()
		if err != nil {
			continue
		}
		if packID, versionID, ok := ftbStubIDs(string(data)); ok {
			return packID, versionID, true
		}
	}
	return 0, 0, false
}

// Extracts FTB pack and version IDs from data dir
func ftbInstallerRefDir(dataPath string) (int, int, bool) {
	for _, name := range []string{"install.sh", "install.bat"} {
		info, err := os.Stat(filepath.Join(dataPath, name))
		if err != nil || info.Size() > 1<<20 {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dataPath, name))
		if err != nil {
			continue
		}
		if packID, versionID, ok := ftbStubIDs(string(data)); ok {
			return packID, versionID, true
		}
	}
	return 0, 0, false
}

// Marker older container images left naming the installed pack
const legacyFTBMarker = ".ftb-installed"

// Manifest the FTB server installer leaves beside the pack
const ftbInstalledManifest = ".manifest.json"

// Extracts FTB pack and version IDs from earlier install records
func ftbInstalledRef(dataPath string) (int, int, bool) {
	if marker, err := readDataFile(dataPath, legacyFTBMarker); err == nil {
		pack, version, _ := strings.Cut(strings.TrimSpace(marker), "=")
		packID, _ := strconv.Atoi(strings.TrimSpace(pack))
		versionID, _ := strconv.Atoi(strings.TrimSpace(version))
		if packID > 0 && versionID > 0 {
			return packID, versionID, true
		}
	}
	if raw, err := readDataFile(dataPath, ftbInstalledManifest); err == nil {
		var manifest ftbServerManifest
		if json.Unmarshal([]byte(raw), &manifest) == nil && manifest.ID > 0 && manifest.VersionID > 0 {
			return manifest.ID, manifest.VersionID, true
		}
	}
	return 0, 0, false
}

// Finds the FTB pack a data directory refers to
func ftbDataDirRef(dataPath string) (int, int, bool) {
	// Uploaded installer scripts win over earlier install records
	if packID, versionID, ok := ftbInstallerRefDir(dataPath); ok {
		return packID, versionID, true
	}
	return ftbInstalledRef(dataPath)
}

// Installs the FTB pack the data directory refers to
func (p *Provisioner) installFTBA(ctx context.Context, server *v1.Server, cfg *v1.ServerProperties, force bool) (*Result, error) {
	packID, versionID, ok := ftbDataDirRef(server.DataPath)
	if !ok {
		return nil, noBuildf("no FTB pack is referenced in the server data directory: upload the installer script from the pack's server files (install.sh or install.bat), or import the pack on the Modpacks page and create the server from it")
	}
	return p.installFTBRef(ctx, server, cfg, packID, versionID, force)
}

// Installs one FTB pack version and records its files
func (p *Provisioner) installFTBRef(ctx context.Context, server *v1.Server, cfg *v1.ServerProperties, packID, versionID int, force bool) (*Result, error) {
	p.progress(server, "installing FTB pack %d version %d from the FTB api...", packID, versionID)
	files := newPackFileSet(server.DataPath)
	result, err := p.installFTBPack(ctx, server, cfg, packID, versionID, packInstallOpts{force: force, files: files})
	if result != nil {
		result.PackFiles = files.list()
	}
	return result, err
}

// Parses FTB pack and version IDs from script content
func ftbStubIDs(content string) (int, int, bool) {
	content = strings.ToLower(content)
	if !strings.Contains(content, "ftb") {
		return 0, 0, false
	}
	packMatch := ftbPackIDRe.FindStringSubmatch(content)
	versionMatch := ftbVersionIDRe.FindStringSubmatch(content)
	if packMatch == nil || versionMatch == nil {
		return 0, 0, false
	}
	packID, _ := strconv.Atoi(packMatch[1])
	versionID, _ := strconv.Atoi(versionMatch[1])
	if packID <= 0 || versionID <= 0 {
		return 0, 0, false
	}
	return packID, versionID, true
}

// Installs modpack files directly from the FTB API
func (p *Provisioner) installFTBPack(ctx context.Context, server *v1.Server, cfg *v1.ServerProperties, packID, versionID int, opts packInstallOpts) (*Result, error) {
	force := opts.force
	manifestURL := fmt.Sprintf("%s/%d/%d", ftbAPIBase(), packID, versionID)
	var manifest ftbVersionManifest
	if err := p.getJSON(ctx, manifestURL, &manifest); err != nil {
		return nil, fmt.Errorf("failed to fetch FTB manifest for pack %d version %d: %w", packID, versionID, err)
	}
	if manifest.Status != "" && manifest.Status != "success" {
		return nil, fmt.Errorf("FTB api rejected pack %d version %d: %s", packID, versionID, manifest.Message)
	}

	excludes := p.packExcludes(server, cfg)
	forceIncludes := packForceIncludes(cfg)

	// Queue wanted files and flag client mods for sweep
	var pending []ftbFile
	var packFlagged []string
	total := 0
	for _, file := range manifest.Files {
		wanted, clientFlag := ftbFileWanted(&file, excludes, forceIncludes)
		if !wanted {
			p.progress(server, "skipping excluded file %s", file.Name)
			continue
		}
		if clientFlag {
			// Skip client-only non-mod files immediately
			if filepath.Dir(ftbDest(server.DataPath, &file)) != joinData(server.DataPath, "mods") {
				p.progress(server, "skipping client-only file %s", file.Name)
				continue
			}
			packFlagged = append(packFlagged, strings.ToLower(file.Name))
		}
		total++
		opts.files.claim(ftbDest(server.DataPath, &file))
		if !force && fileExists(ftbDest(server.DataPath, &file)) {
			continue
		}
		pending = append(pending, file)
	}
	p.progress(server, "installing FTB server files %s: downloading %d files (%d already present)...",
		manifest.Name, len(pending), total-len(pending))

	var done atomic.Int64
	done.Store(int64(total - len(pending)))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(packDownloadConcurrency)
	for _, file := range pending {
		g.Go(func() error {
			if err := p.downloadFTBFile(gctx, &file, ftbDest(server.DataPath, &file)); err != nil {
				return fmt.Errorf("failed to download %q: %w", file.Name, err)
			}
			if n := done.Add(1); n%25 == 0 {
				p.progress(server, "downloaded %d/%d files...", n, total)
			}
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	if len(pending) > 0 {
		p.progress(server, "pack downloads complete (%d/%d)", done.Load(), total)
	}

	p.disableClientOnlyMods(ctx, server, forceIncludes, packFlagged)

	return p.installPackRuntime(ctx, server, cfg, ftbEvidence(&manifest))
}

// Downloads FTB file trying primary URL then mirrors
func (p *Provisioner) downloadFTBFile(ctx context.Context, file *ftbFile, dest string) error {
	var sum *checksum
	if file.Sha1 != "" {
		sum = &checksum{algo: "sha1", value: file.Sha1}
	}
	err := fmt.Errorf("file %q has no download url", file.Name)
	for _, u := range append([]string{file.URL}, file.Mirrors...) {
		if u == "" {
			continue
		}
		if err = p.download(ctx, u, dest, sum, nil, nil); err == nil {
			return nil
		}
	}
	return err
}

// Extracts loader metadata from an FTB manifest
func ftbEvidence(manifest *ftbVersionManifest) packEvidence {
	mc, name, version := "", "", ""
	for _, t := range manifest.Targets {
		switch t.Type {
		case "game":
			mc = t.Version
		case "modloader":
			name, version = t.Name, t.Version
		}
	}
	if name == "" {
		return packEvidence{mcVersion: mc}
	}
	return loaderEvidence(name, version, mc)
}

// Evaluates include/exclude rules and returns client-only flag
func ftbFileWanted(file *ftbFile, excludes, forceIncludes []string) (bool, bool) {
	if minecraft.MatchesPatterns(file.Name, forceIncludes) {
		return true, false
	}
	if minecraft.MatchesPatterns(file.Name, excludes) {
		return false, false
	}
	return true, file.ClientOnly
}

// Resolves destination path for an FTB file entry
func ftbDest(dataPath string, file *ftbFile) string {
	rel := path.Join(strings.TrimPrefix(file.Path, "./"), file.Name)
	return joinData(dataPath, rel)
}
