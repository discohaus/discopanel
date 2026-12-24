// Launcher instance exports and FTB server file formats
package provisioner

import (
	"archive/zip"
	"context"
	"encoding/json"
	"io"
	"path"
	"path/filepath"
	"strings"

	"github.com/discohaus/discopanel/pkg/minecraft"
	v1 "github.com/discohaus/discopanel/pkg/proto/discopanel/v1"
	"github.com/discohaus/discopanel/pkg/protometa"
)

// Finds a zip entry at root or one directory deep
func findZipEntry(reader *zip.Reader, name string) (*zip.File, string) {
	for _, f := range reader.File {
		entry := f.Name
		prefix := ""
		if idx := strings.Index(entry, "/"); idx >= 0 && strings.Count(entry, "/") == 1 {
			prefix = entry[:idx+1]
			entry = entry[idx+1:]
		}
		if entry == name {
			return f, prefix
		}
	}
	return nil, ""
}

// Reads zip entry bytes up to limit
func readZipFileLimit(f *zip.File, limit int64) ([]byte, error) {
	rc, err := f.Open()
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	return io.ReadAll(io.LimitReader(rc, limit))
}

// Reads a zip entry at root or one directory deep
func readZipEntry(reader *zip.Reader, name string) ([]byte, string) {
	// Cap at 16 MB for large ATLauncher manifests
	const capBytes = 16 << 20
	f, prefix := findZipEntry(reader, name)
	if f == nil || f.UncompressedSize64 > capBytes {
		return nil, ""
	}
	data, err := readZipFileLimit(f, capBytes)
	if err != nil {
		return nil, ""
	}
	return data, prefix
}

// Reports whether the zip has entries under prefix
func zipHasPrefix(reader *zip.Reader, prefix string) bool {
	for _, f := range reader.File {
		if strings.HasPrefix(f.Name, prefix) && f.Name != prefix {
			return true
		}
	}
	return false
}

// Launcher directories excluded during archive extraction
var instanceJunkDirs = []string{
	"logs/", "screenshots/", "crash-reports/", "natives/",
	"cache/", ".fabric/", ".mixin.out/", "assets/", "icons/",
}

// Reports whether a relative path is launcher metadata
func instanceJunk(rel string) bool {
	lower := strings.ToLower(rel)
	for _, dir := range instanceJunkDirs {
		if strings.HasPrefix(lower, dir) {
			return true
		}
	}
	switch lower {
	case "instance.json", "instance.cfg", "mmc-pack.json", "config.json", ".packignore":
		return true
	}
	return false
}

// Extracts instance game files then provisions the runtime
func (p *Provisioner) installFromInstanceRoot(ctx context.Context, server *v1.Server, cfg *v1.ServerProperties, reader *zip.ReadCloser, prefix string, ev packEvidence, opts packInstallOpts) (*Result, error) {
	excludes := p.packRuleExcludes(server, cfg, opts)
	if err := p.extractZipFiltered(reader, prefix, server.DataPath, !opts.force, excludes, instanceJunk, opts.files); err != nil {
		return nil, err
	}
	return p.installPackRuntime(ctx, server, cfg, ev)
}

// Strips Minecraft and loader prefixes from version strings
func cleanLoaderVersion(version, mc, loaderName string) string {
	if mc != "" {
		version = strings.TrimPrefix(version, mc+"-")
	}
	if loaderName != "" {
		version = strings.TrimPrefix(version, strings.ToLower(loaderName)+"-")
	}
	return version
}

// Schema for ATLauncher instance.json files
type atlInstance struct {
	ID       string `json:"id"`
	Launcher *struct {
		Name          string `json:"name"`
		Pack          string `json:"pack"`
		Version       string `json:"version"`
		LoaderVersion *struct {
			Type    string `json:"type"`
			Version string `json:"version"`
		} `json:"loaderVersion"`
	} `json:"launcher"`
}

// Parses instance.json bytes as an ATLauncher instance
func parseATLInstance(data []byte) *atlInstance {
	var inst atlInstance
	if json.Unmarshal(data, &inst) != nil || inst.Launcher == nil {
		return nil
	}
	return &inst
}

// Extracts loader metadata from an ATLauncher instance
func atlEvidence(inst *atlInstance) packEvidence {
	ev := packEvidence{}
	if minecraft.IsReleaseVersion(inst.ID) {
		ev.mcVersion = inst.ID
	}
	if l := inst.Launcher.LoaderVersion; l != nil && l.Type != "" {
		return loaderEvidence(l.Type, l.Version, ev.mcVersion)
	}
	return ev
}

// Extracts pack and version IDs from FTB app JSON
func parseFTBAppInstance(data []byte) (int, int, bool) {
	var inst struct {
		ID        int             `json:"id"`
		VersionID int             `json:"versionId"`
		Launcher  json.RawMessage `json:"launcher"`
	}
	if json.Unmarshal(data, &inst) != nil || inst.Launcher != nil {
		return 0, 0, false
	}
	if inst.ID <= 0 || inst.VersionID <= 0 {
		return 0, 0, false
	}
	return inst.ID, inst.VersionID, true
}

// Schema for FTB server .manifest.json files
type ftbServerManifest struct {
	ID             int    `json:"id"`
	Name           string `json:"name"`
	VersionName    string `json:"versionName"`
	VersionID      int    `json:"versionId"`
	ModPackTargets *struct {
		ModLoader struct {
			Name    string `json:"name"`
			Version string `json:"version"`
		} `json:"modLoader"`
		McVersion string `json:"mcVersion"`
	} `json:"modPackTargets"`
}

// Reads .manifest.json at archive root or one directory deep
func readFTBServerManifest(reader *zip.Reader) (*ftbServerManifest, string) {
	data, prefix := readZipEntry(reader, ".manifest.json")
	if data == nil {
		return nil, ""
	}
	var m ftbServerManifest
	if json.Unmarshal(data, &m) != nil || m.ModPackTargets == nil {
		return nil, ""
	}
	return &m, prefix
}

// Extracts loader metadata from an FTB server manifest
func ftbServerManifestEvidence(m *ftbServerManifest) packEvidence {
	if m.ModPackTargets == nil {
		return packEvidence{}
	}
	mc := m.ModPackTargets.McVersion
	if name := m.ModPackTargets.ModLoader.Name; name != "" {
		return loaderEvidence(name, m.ModPackTargets.ModLoader.Version, mc)
	}
	return packEvidence{mcVersion: mc}
}

// Extracts FTB server files then provisions the declared loader
func (p *Provisioner) installFromFTBServerManifest(ctx context.Context, server *v1.Server, cfg *v1.ServerProperties, reader *zip.ReadCloser, manifest *ftbServerManifest, prefix string, opts packInstallOpts) (*Result, error) {
	excludes := p.packRuleExcludes(server, cfg, opts)
	if err := p.extractZipFiltered(reader, prefix, server.DataPath, !opts.force, excludes, nil, opts.files); err != nil {
		return nil, err
	}
	return p.installPackRuntime(ctx, server, cfg, ftbServerManifestEvidence(manifest))
}

// Schema for MultiMC mmc-pack.json component versions
type mmcPack struct {
	Components []struct {
		UID     string `json:"uid"`
		Version string `json:"version"`
	} `json:"components"`
}

// Maps MultiMC component UIDs to mod loaders
var mmcComponentLoaders = map[string]v1.ModLoader{
	"net.minecraftforge":         v1.ModLoader_MOD_LOADER_FORGE,
	"net.neoforged":              v1.ModLoader_MOD_LOADER_NEOFORGE,
	"net.fabricmc.fabric-loader": v1.ModLoader_MOD_LOADER_FABRIC,
	"org.quiltmc.quilt-loader":   v1.ModLoader_MOD_LOADER_QUILT,
}

// Reads mmc-pack.json at archive root or one directory deep
func readMMCPack(reader *zip.Reader) (*mmcPack, string) {
	data, prefix := readZipEntry(reader, "mmc-pack.json")
	if data == nil {
		return nil, ""
	}
	var pack mmcPack
	if json.Unmarshal(data, &pack) != nil || len(pack.Components) == 0 {
		return nil, ""
	}
	return &pack, prefix
}

// Extracts loader metadata from MultiMC components
func mmcEvidence(pack *mmcPack) packEvidence {
	mc, loader, version := "", v1.ModLoader_MOD_LOADER_UNSPECIFIED, ""
	for _, c := range pack.Components {
		if c.UID == "net.minecraft" {
			mc = c.Version
		} else if l, ok := mmcComponentLoaders[c.UID]; ok {
			loader, version = l, c.Version
		}
	}
	if loader == v1.ModLoader_MOD_LOADER_UNSPECIFIED {
		return packEvidence{mcVersion: mc}
	}
	return loaderEvidence(protometa.Name(loader), version, mc)
}

// Reads the instance display name from instance.cfg
func mmcInstanceName(reader *zip.Reader, prefix string) string {
	f, cfgPrefix := findZipEntry(reader, "instance.cfg")
	if f == nil || cfgPrefix != prefix || f.UncompressedSize64 > 1<<20 {
		return ""
	}
	data, err := readZipFileLimit(f, 1<<20)
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(data), "\n") {
		if value, ok := strings.CutPrefix(strings.TrimSpace(line), "name="); ok {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

// Extracts the instance game dir then provisions the runtime
func (p *Provisioner) installFromMMCPack(ctx context.Context, server *v1.Server, cfg *v1.ServerProperties, reader *zip.ReadCloser, pack *mmcPack, prefix string, opts packInstallOpts) (*Result, error) {
	content := ""
	for _, sub := range []string{".minecraft/", "minecraft/"} {
		if zipHasPrefix(&reader.Reader, prefix+sub) {
			content = prefix + sub
			break
		}
	}
	if content != "" {
		excludes := p.packRuleExcludes(server, cfg, opts)
		if err := p.extractZipFiltered(reader, content, server.DataPath, !opts.force, excludes, instanceJunk, opts.files); err != nil {
			return nil, err
		}
	}
	return p.installPackRuntime(ctx, server, cfg, mmcEvidence(pack))
}

// Schema for legacy GDLauncher config.json files
type gdlConfig struct {
	Loader *struct {
		LoaderType    string `json:"loaderType"`
		McVersion     string `json:"mcVersion"`
		LoaderVersion string `json:"loaderVersion"`
	} `json:"loader"`
}

// Reads GDLauncher config.json at root or one directory deep
func readGDLConfig(reader *zip.Reader) (*gdlConfig, string) {
	data, prefix := readZipEntry(reader, "config.json")
	if data == nil {
		return nil, ""
	}
	var gdl gdlConfig
	if json.Unmarshal(data, &gdl) != nil || gdl.Loader == nil || gdl.Loader.LoaderType == "" {
		return nil, ""
	}
	return &gdl, prefix
}

// Extracts loader metadata from a GDLauncher config
func gdlEvidence(gdl *gdlConfig) packEvidence {
	return loaderEvidence(gdl.Loader.LoaderType, gdl.Loader.LoaderVersion, gdl.Loader.McVersion)
}

// Reports whether zip uses a Technic pack layout
func hasTechnicLayout(reader *zip.Reader) bool {
	for _, entry := range reader.File {
		name := strings.TrimPrefix(entry.Name, "./")
		if name == "bin/modpack.jar" {
			return true
		}
		// Allow one wrapping directory above bin/modpack.jar
		if strings.Count(name, "/") == 2 && strings.HasSuffix(name, "/bin/modpack.jar") {
			return true
		}
	}
	return false
}

// Extracts Forge version from an extracted Technic modpack.jar
func technicEvidence(dataPath string) packEvidence {
	jarPath := filepath.Join(dataPath, "bin", "modpack.jar")
	r, err := zip.OpenReader(jarPath)
	if err != nil {
		return packEvidence{}
	}
	defer r.Close()
	for _, f := range r.File {
		if path.Base(f.Name) != "version.json" {
			continue
		}
		data, err := readZipFileLimit(f, 1<<20)
		if err != nil {
			return packEvidence{}
		}
		var profile struct {
			Libraries []struct {
				Name string `json:"name"`
			} `json:"libraries"`
		}
		if json.Unmarshal(data, &profile) != nil {
			return packEvidence{}
		}
		for _, lib := range profile.Libraries {
			version, ok := strings.CutPrefix(lib.Name, "net.minecraftforge:forge:")
			if !ok {
				continue
			}
			// Format is mc-forge with an optional trailing suffix
			mc, forgeVersion := splitMCPrefix(version)
			if mc == "" {
				continue
			}
			return loaderEvidence("forge", strings.TrimSuffix(forgeVersion, "-"+mc), mc)
		}
	}
	return packEvidence{}
}
