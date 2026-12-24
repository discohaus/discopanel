// Modpack install pipeline driven by detected archive format
package provisioner

import (
	"archive/zip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/discohaus/discopanel/internal/docker"
	"github.com/discohaus/discopanel/internal/metrics"
	pkgfiles "github.com/discohaus/discopanel/pkg/files"
	"github.com/discohaus/discopanel/pkg/minecraft"
	optionsv1 "github.com/discohaus/discopanel/pkg/proto/discopanel/options/v1"
	v1 "github.com/discohaus/discopanel/pkg/proto/discopanel/v1"
	"github.com/discohaus/discopanel/pkg/protometa"
	"github.com/discohaus/discopanel/pkg/runtimespec"
)

// Maximum concurrent modpack file downloads
const packDownloadConcurrency = 8

// Returned when an extracted pack has no launch target
var errNoLaunchTarget = errors.New("could not determine how to launch this server pack: no known server jar, args file, or bundled installer found")

// Single downloadable modpack archive candidate
type packPayload struct {
	label string
	fetch func(ctx context.Context) (string, error)
}

// Resolves a desired pack into ordered archive candidates
type payloadResolver func(p *Provisioner, ctx context.Context, server *v1.Server, cfg *v1.ServerProperties, desired *desiredModpack) ([]packPayload, error)

// Payload resolvers keyed by modpack source
var packPayloadResolvers = map[optionsv1.PackSource]payloadResolver{
	optionsv1.PackSource_PACK_SOURCE_ZIP:        resolveZipPayload,
	optionsv1.PackSource_PACK_SOURCE_CURSEFORGE: resolveCurseForgePayloads,
	optionsv1.PackSource_PACK_SOURCE_MODRINTH:   resolveModrinthPayloads,
}

// Loader and Minecraft version metadata extracted from a pack
type packEvidence struct {
	loaderID      string
	loader        v1.ModLoader
	loaderVersion string
	mcVersion     string
}

// Parses loader evidence from an ID like forge-47.2.0
func loaderIDEvidence(loaderID, mcVersion string) packEvidence {
	ev := packEvidence{loaderID: loaderID, mcVersion: mcVersion}
	if loader, version, ok := minecraft.CutPackLoaderID(loaderID); ok {
		ev.loader, ev.loaderVersion = loader, version
	}
	return ev
}

// Builds loader evidence from loader name and version
func loaderEvidence(name, version, mcVersion string) packEvidence {
	name = strings.ToLower(name)
	return loaderIDEvidence(name+"-"+cleanLoaderVersion(version, mcVersion, name), mcVersion)
}

// Splits Minecraft version prefix from strings like 1.20.1-47.2.0
func splitMCPrefix(version string) (string, string) {
	if mc, rest, ok := strings.Cut(version, "-"); ok && minecraft.IsReleaseVersion(mc) {
		return mc, rest
	}
	return "", version
}

// Options passed through modpack format handlers
type packInstallOpts struct {
	force    bool
	depth    int          // Nested pack reference depth
	excludes []string     // Extra excludes injected by wrapping formats
	files    *packFileSet // Tracks files written by this pack install
}

// Thread-safe set of relative paths installed by a pack
type packFileSet struct {
	root  string
	mu    sync.Mutex
	paths map[string]struct{}
}

func newPackFileSet(root string) *packFileSet {
	return &packFileSet{root: root, paths: make(map[string]struct{})}
}

// Records an absolute file path relative to root
func (s *packFileSet) claim(abs string) {
	if s == nil {
		return
	}
	rel, err := filepath.Rel(s.root, abs)
	if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
		return
	}
	s.mu.Lock()
	s.paths[filepath.ToSlash(rel)] = struct{}{}
	s.mu.Unlock()
}

// Returns sorted list of tracked relative paths
func (s *packFileSet) list() []string {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.paths))
	for rel := range s.paths {
		out = append(out, rel)
	}
	slices.Sort(out)
	return out
}

// Panel-managed root files excluded from stale pack sweeps
var panelOwnedFiles = map[string]bool{
	"server.properties": true, "eula.txt": true, "ops.json": true, "whitelist.json": true,
	"banned-players.json": true, "banned-ips.json": true, "usercache.json": true, "server-icon.png": true,
}

// Returns directory prefixes protected from stale file cleanup
func protectedPackPrefixes(dataPath string) []string {
	prefixes := []string{runtimespec.StateDir + "/"}
	entries, err := os.ReadDir(dataPath)
	if err != nil {
		return prefixes
	}
	for _, entry := range entries {
		if entry.IsDir() && fileExists(filepath.Join(dataPath, entry.Name(), "level.dat")) {
			prefixes = append(prefixes, entry.Name()+"/")
		}
	}
	return prefixes
}

func protectedPackPath(rel string, prefixes []string) bool {
	if panelOwnedFiles[rel] {
		return true
	}
	for _, prefix := range prefixes {
		if strings.HasPrefix(rel, prefix) {
			return true
		}
	}
	return false
}

// Removes files shipped by previous pack absent in current
func (p *Provisioner) sweepStalePackFiles(ctx context.Context, server *v1.Server, previous, current []string) {
	if len(previous) == 0 {
		return
	}
	keep := make(map[string]struct{}, len(current))
	for _, rel := range current {
		keep[rel] = struct{}{}
	}
	protected := protectedPackPrefixes(server.DataPath)
	removed := 0
	for _, rel := range previous {
		if _, ok := keep[rel]; ok || protectedPackPath(rel, protected) {
			continue
		}
		if os.Remove(joinData(server.DataPath, rel)) == nil {
			removed++
		}
		// Also remove matching disabled copy in sibling directory
		if dir := path.Dir(rel); dir != "." {
			if os.Remove(joinData(server.DataPath, path.Join(dir+"_disabled", path.Base(rel)))) == nil {
				removed++
			}
		}
	}
	if removed == 0 {
		return
	}
	p.action(ctx, server, "provisioner", v1.ServerActionKind_SERVER_ACTION_KIND_PROVISION_SWEEP,
		metrics.Attrs{"removed": strconv.Itoa(removed)}, "removed %d files the previous pack version shipped", removed)
}

// Disables older duplicate mod jars superseded by pack jars
func (p *Provisioner) sweepSupersededMods(ctx context.Context, server *v1.Server, claimed []string) {
	modsDir := minecraft.GetModsPath(server.DataPath, server.ModLoader)
	if modsDir == "" || len(claimed) == 0 {
		return
	}
	modsRel, err := filepath.Rel(server.DataPath, modsDir)
	if err != nil {
		return
	}
	modsRel = filepath.ToSlash(modsRel) + "/"
	packJars := make(map[string]bool, len(claimed))
	for _, rel := range claimed {
		if strings.HasPrefix(rel, modsRel) && !strings.Contains(strings.TrimPrefix(rel, modsRel), "/") {
			packJars[strings.TrimPrefix(rel, modsRel)] = true
		}
	}
	if len(packJars) == 0 {
		return
	}
	dialects := minecraft.ResolveDialects(server.ModLoader, server.DataPath, modsDir)
	losers := minecraft.SupersededJars(minecraft.ScanModsDir(modsDir), dialects, packJars)
	for _, name := range slices.Sorted(maps.Keys(losers)) {
		if err := minecraft.DisableModJar(modsDir, name); err != nil {
			p.progress(server, "could not disable superseded mod %s (%v)", name, err)
			continue
		}
		p.action(ctx, server, "provisioner", v1.ServerActionKind_SERVER_ACTION_KIND_MOD_DISABLE,
			metrics.Attrs{"file": name, "reason": "superseded", "by": losers[name]},
			"disabled %s, %s wins the same mod id", name, losers[name])
	}
}

// Fetches and installs the first usable archive candidate
func (p *Provisioner) installPack(ctx context.Context, server *v1.Server, cfg *v1.ServerProperties, desired *desiredModpack, force bool) (*Result, error) {
	resolve, ok := packPayloadResolvers[desired.source]
	if !ok {
		return nil, fmt.Errorf("no modpack configured for this server, set the modpack properties or upload a pack archive")
	}
	payloads, err := resolve(p, ctx, server, cfg, desired)
	if err != nil {
		return nil, err
	}
	if len(payloads) == 0 {
		return nil, fmt.Errorf("modpack %q offers no downloadable archive", desired.id)
	}

	files := newPackFileSet(server.DataPath)
	var lastErr error
	for i, payload := range payloads {
		archive, err := payload.fetch(ctx)
		if err != nil {
			// Try next candidate when download fails
			if i+1 < len(payloads) && ctx.Err() == nil {
				p.progress(server, "could not fetch %s (%v), trying %s...", payload.label, err, payloads[i+1].label)
				lastErr = err
				continue
			}
			return nil, err
		}
		res, err := p.installPackArchive(ctx, server, cfg, archive, packInstallOpts{force: force, files: files})
		if err != nil && errors.Is(err, errNoLaunchTarget) && i+1 < len(payloads) {
			p.progress(server, "%s has no launchable server, trying %s...", payload.label, payloads[i+1].label)
			lastErr = err
			continue
		}
		if res != nil {
			res.PackFiles = files.list()
		}
		return res, err
	}
	return nil, lastErr
}

// Installs pack archive using format order mirrored in InspectPackArchive
func (p *Provisioner) installPackArchive(ctx context.Context, server *v1.Server, cfg *v1.ServerProperties, zipPath string, opts packInstallOpts) (*Result, error) {
	reader, err := zip.OpenReader(zipPath)
	if err != nil {
		return nil, fmt.Errorf("failed to open pack archive %q: %w", filepath.Base(zipPath), err)
	}
	defer reader.Close()

	// FTB installer scripts reference real files on FTB API
	if packID, versionID, ok := ftbInstallerRef(&reader.Reader); ok {
		p.progress(server, "pack is an FTB installer stub, using the FTB api...")
		return p.installFTBPack(ctx, server, cfg, packID, versionID, opts)
	}
	if manifest, prefix := readFTBServerManifest(&reader.Reader); manifest != nil {
		p.progress(server, "pack carries an FTB server manifest...")
		return p.installFromFTBServerManifest(ctx, server, cfg, reader, manifest, prefix, opts)
	}
	if manifest, prefix := readCFManifest(&reader.Reader); manifest != nil {
		return p.installFromCFManifest(ctx, server, cfg, reader, manifest, prefix, opts)
	}
	if index, prefix := readMrpackIndex(&reader.Reader); index != nil {
		return p.installFromMrpackIndex(ctx, server, cfg, reader, index, prefix, opts)
	}
	if data, prefix := readZipEntry(&reader.Reader, "instance.json"); data != nil {
		if inst := parseATLInstance(data); inst != nil {
			p.progress(server, "pack is an ATLauncher instance export...")
			return p.installFromInstanceRoot(ctx, server, cfg, reader, prefix, atlEvidence(inst), opts)
		}
		if packID, versionID, ok := parseFTBAppInstance(data); ok {
			p.progress(server, "pack is an FTB app instance, using the FTB api...")
			return p.installFTBPack(ctx, server, cfg, packID, versionID, opts)
		}
	}
	if pack, prefix := readMMCPack(&reader.Reader); pack != nil {
		p.progress(server, "pack is a MultiMC style instance export...")
		return p.installFromMMCPack(ctx, server, cfg, reader, pack, prefix, opts)
	}
	if gdl, prefix := readGDLConfig(&reader.Reader); gdl != nil {
		p.progress(server, "pack is a GDLauncher instance export...")
		return p.installFromInstanceRoot(ctx, server, cfg, reader, prefix, gdlEvidence(gdl), opts)
	}
	if ssc, prefix := readServerStarterConfig(&reader.Reader); ssc != nil {
		p.progress(server, "pack uses a ServerStarter config...")
		return p.installFromServerStarter(ctx, server, cfg, reader, ssc, prefix, opts)
	}
	if hasTechnicLayout(&reader.Reader) {
		p.progress(server, "pack looks like a Technic pack, extracting...")
		if err := p.extractServerPack(reader, server.DataPath, !opts.force, p.packRuleExcludes(server, cfg, opts), opts.files); err != nil {
			return nil, err
		}
		return p.installPackRuntime(ctx, server, cfg, technicEvidence(server.DataPath))
	}

	// Fall back to extracting archive directly as server pack
	p.progress(server, "extracting server pack...")
	if err := p.extractServerPack(reader, server.DataPath, !opts.force, p.packRuleExcludes(server, cfg, opts), opts.files); err != nil {
		return nil, err
	}
	return p.installPackRuntime(ctx, server, cfg, packEvidence{})
}

// Combines user exclude rules with format-specific excludes
func (p *Provisioner) packRuleExcludes(server *v1.Server, cfg *v1.ServerProperties, opts packInstallOpts) []string {
	return append(p.packExcludes(server, cfg), opts.excludes...)
}

// Resolves a local modpack archive in the data directory
func resolveZipPayload(p *Provisioner, ctx context.Context, server *v1.Server, cfg *v1.ServerProperties, desired *desiredModpack) ([]packPayload, error) {
	rel := strings.TrimPrefix(filepath.ToSlash(desired.id), "/data/")
	zipPath := joinData(server.DataPath, rel)
	if !fileExists(zipPath) {
		return nil, fmt.Errorf("modpack archive %q not found in the server data directory", rel)
	}
	return []packPayload{{
		label: filepath.Base(rel),
		fetch: func(context.Context) (string, error) { return zipPath, nil },
	}}, nil
}

// Installs pack loader using manifest metadata or disk detection
func (p *Provisioner) installPackRuntime(ctx context.Context, server *v1.Server, cfg *v1.ServerProperties, ev packEvidence) (*Result, error) {
	// Adopt Minecraft version declared by the pack
	if err := p.adoptMCVersion(ctx, server, ev.mcVersion); err != nil {
		return nil, err
	}

	// Install declared loader when a native installer exists
	if ev.loader != v1.ModLoader_MOD_LOADER_UNSPECIFIED {
		if _, ok := packLoaderInstallers[ev.loader]; ok {
			return p.installLoaderForPack(ctx, server, cfg, ev.loader, ev.loaderVersion)
		}
		p.progress(server, "pack declares loader %s with no native installer, checking shipped server files...", ev.loaderID)
	}

	// Prefer explicit custom launch settings over auto-detection
	if strVal(cfg.CustomServer) != "" || strVal(cfg.CustomJarExec) != "" {
		p.progress(server, "using the configured custom launch settings...")
		return p.installCustom(ctx, server, cfg)
	}

	// Use runnable server files shipped inside the pack
	if spec := detectPackLaunch(server.DataPath, server.ModLoader); spec != nil {
		if err := p.adoptServerPackVersion(ctx, server, spec); err != nil {
			return nil, err
		}
		return p.finishLaunch(server, spec, server.ModLoader, ev.loaderVersion, server.McVersion)
	}

	// Run bundled installer jar if shipped in pack
	if installer := bundledInstaller(server.DataPath); installer != "" {
		p.progress(server, "running bundled installer %s...", installer)
		cmd := []string{"java", "-jar", installer, "--installServer"}
		if err := p.runInstallerContainer(ctx, server, cfg, cmd); err != nil {
			return nil, fmt.Errorf("bundled installer failed: %w", err)
		}
		if spec := detectPackLaunch(server.DataPath, server.ModLoader); spec != nil {
			if err := p.adoptServerPackVersion(ctx, server, spec); err != nil {
				return nil, err
			}
			return p.finishLaunch(server, spec, server.ModLoader, ev.loaderVersion, server.McVersion)
		}
	}

	// Check start scripts and variable files for loader pins
	if sev := scriptPackEvidence(server.DataPath, server.McVersion); sev.loader != v1.ModLoader_MOD_LOADER_UNSPECIFIED {
		if _, ok := packLoaderInstallers[sev.loader]; ok {
			if err := p.adoptMCVersion(ctx, server, sev.mcVersion); err != nil {
				return nil, err
			}
			p.progress(server, "pack scripts pin %s %s, installing...", protometa.Name(sev.loader), sev.loaderVersion)
			return p.installLoaderForPack(ctx, server, cfg, sev.loader, sev.loaderVersion)
		}
	}

	// Infer loader family from installed mod jars as fallback
	if ev.loaderID == "" {
		loader := minecraft.InferModsLoader(minecraft.GetModsPath(server.DataPath, server.ModLoader))
		if _, ok := packLoaderInstallers[loader]; ok {
			p.progress(server, "mods declare %s, installing the latest for MC %s...", protometa.Name(loader), server.McVersion)
			return p.installLoaderForPack(ctx, server, cfg, loader, "")
		}
	}

	if ev.loaderID != "" {
		return nil, fmt.Errorf("pack needs loader %q which has no native DiscoPanel installer and the pack ships no launchable server: upload the loader's server files or set the Custom Server JAR or Custom JAR Execution properties (%w)", ev.loaderID, errNoLaunchTarget)
	}
	return nil, errNoLaunchTarget
}

// Detects an existing runnable server inside the data directory
func detectPackLaunch(dataPath string, loader v1.ModLoader) *v1.LaunchSpec {
	// Prefer a root jar matching the configured loader
	if jar := rootLoaderJar(dataPath, protometa.Name(loader)); jar != "" {
		return jarLaunch(jar)
	}
	rows := minecraft.Loaders()
	for _, row := range rows {
		if spec := markerLaunch(dataPath, row.Markers); spec != nil {
			return spec
		}
	}
	for _, row := range rows {
		if jar := rootLoaderJar(dataPath, protometa.Name(row.Loader())); jar != "" {
			return jarLaunch(jar)
		}
	}
	if fileExists(filepath.Join(dataPath, "server.jar")) {
		return jarLaunch("server.jar")
	}
	if jar := loneRootJar(dataPath); jar != "" {
		return jarLaunch(jar)
	}
	return nil
}

// Resolves launch spec from loader marker paths
func markerLaunch(dataPath string, markers []string) *v1.LaunchSpec {
	for _, marker := range markers {
		if strings.HasSuffix(marker, ".jar") {
			if fileExists(filepath.Join(dataPath, filepath.FromSlash(marker))) {
				return jarLaunch(marker)
			}
			continue
		}
		// Library markers point to artifact/version/unix_args.txt files
		if spec := argsFileLaunch(dataPath, filepath.Join(filepath.FromSlash(marker), "*"), ""); spec != nil {
			return spec
		}
	}
	return nil
}

// Builds a JAR launch spec for a relative path
func jarLaunch(jar string) *v1.LaunchSpec {
	return &v1.LaunchSpec{Kind: v1.LaunchKind_LAUNCH_KIND_JAR, Jar: jar}
}

// Returns single non-installer jar in data directory root
func loneRootJar(dataPath string) string {
	entries, err := os.ReadDir(dataPath)
	if err != nil {
		return ""
	}
	jar := ""
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.EqualFold(filepath.Ext(name), ".jar") {
			continue
		}
		if strings.Contains(strings.ToLower(name), "installer") {
			continue
		}
		// Return empty when multiple candidate jars exist
		if jar != "" {
			return ""
		}
		jar = name
	}
	return jar
}

// Finds first installer jar in data directory root
func bundledInstaller(dataPath string) string {
	matches, _ := filepath.Glob(filepath.Join(dataPath, "*installer*.jar"))
	if len(matches) == 0 {
		return ""
	}
	return filepath.Base(matches[0])
}

// Combines user exclude patterns and doctor-held files
func (p *Provisioner) packExcludes(server *v1.Server, cfg *v1.ServerProperties) []string {
	out := minecraft.SplitPatterns(strVal(cfg.CfExcludeMods))
	out = append(out, minecraft.SplitPatterns(strVal(cfg.ModrinthExcludeFiles))...)
	for _, held := range append(runtimespec.DoctorExcludes(server.DataPath), runtimespec.IncidentHeldFiles(server.DataPath)...) {
		out = append(out, strings.ToLower(held))
	}
	return out
}

// Combines CurseForge and Modrinth force-include patterns
func packForceIncludes(cfg *v1.ServerProperties) []string {
	out := minecraft.SplitPatterns(strVal(cfg.CfForceIncludeMods))
	return append(out, minecraft.SplitPatterns(strVal(cfg.ModrinthForceIncludeFiles))...)
}

// Builds scratch path keeping upstream archive extension
func stagedArchivePath(dataPath, upstreamName string) string {
	ext := strings.ToLower(path.Ext(path.Base(strings.ReplaceAll(upstreamName, "\\", "/"))))
	if !isSafeArchiveExt(ext) {
		ext = ".zip"
	}
	return joinData(dataPath, path.Join(".discopanel", "installers", "modpack"+ext))
}

// Reports whether ext is a short alphanumeric file extension
func isSafeArchiveExt(ext string) bool {
	if len(ext) < 2 || len(ext) > 8 || ext[0] != '.' {
		return false
	}
	for _, r := range ext[1:] {
		if !((r >= 'a' && r <= 'z') || (r >= '0' && r <= '9')) {
			return false
		}
	}
	return true
}

// Extracts server pack zip stripping any single wrapper directory
func (p *Provisioner) extractServerPack(reader *zip.ReadCloser, dataPath string, skipExisting bool, excludes []string, files *packFileSet) error {
	prefix := commonZipRoot(&reader.Reader)
	return p.extractZipPrefix(reader, prefix, dataPath, skipExisting, excludes, files)
}

// Returns wrapper directory prefix if all entries share one
func commonZipRoot(reader *zip.Reader) string {
	contentDirs := map[string]bool{
		"mods": true, "config": true, "overrides": true, "world": true,
		"libraries": true, "plugins": true, "defaultconfigs": true,
		"kubejs": true, "scripts": true, "resourcepacks": true,
	}
	root := ""
	for _, f := range reader.File {
		name := strings.TrimPrefix(f.Name, "./")
		if name == "" {
			continue
		}
		idx := strings.Index(name, "/")
		if idx < 0 {
			return "" // Root file means no wrapper directory
		}
		dir := name[:idx]
		if root == "" {
			root = dir
		} else if root != dir {
			return ""
		}
	}
	if root == "" || contentDirs[strings.ToLower(root)] {
		return ""
	}
	return root + "/"
}

// Extracts zip entries under prefix into destDir
func (p *Provisioner) extractZipPrefix(reader *zip.ReadCloser, prefix, destDir string, skipExisting bool, excludes []string, files *packFileSet) error {
	return p.extractZipFiltered(reader, prefix, destDir, skipExisting, excludes, nil, files)
}

// Extracts filtered zip entries under prefix and records paths
func (p *Provisioner) extractZipFiltered(reader *zip.ReadCloser, prefix, destDir string, skipExisting bool, excludes []string, skip func(rel string) bool, files *packFileSet) error {
	if err := os.MkdirAll(destDir, 0755); err != nil {
		return err
	}
	jail, err := os.OpenRoot(destDir)
	if err != nil {
		return err
	}
	defer jail.Close()

	entriesExtracted := 0
	var totalBytes int64

	for _, f := range reader.File {
		if !strings.HasPrefix(f.Name, prefix) || f.Name == prefix {
			continue
		}
		rel := strings.TrimPrefix(f.Name, prefix)
		if skip != nil && skip(rel) {
			continue
		}
		isDir := f.FileInfo().IsDir()
		if !isDir && !f.Mode().IsRegular() {
			continue
		}
		if !isDir && minecraft.MatchesPatterns(path.Base(f.Name), excludes) {
			continue
		}
		target := joinData(destDir, rel)
		if err := refusedPath(target); err != nil {
			return err
		}
		relTarget, err := filepath.Rel(destDir, target)
		if err != nil || relTarget == ".." || strings.HasPrefix(relTarget, ".."+string(filepath.Separator)) {
			return fmt.Errorf("illegal file path in archive: %s", f.Name)
		}

		entriesExtracted++
		if entriesExtracted > pkgfiles.MaxExtractFiles {
			return fmt.Errorf("archive exceeds maximum entry count (%d)", pkgfiles.MaxExtractFiles)
		}

		if isDir {
			if relTarget != "." {
				if err := jail.MkdirAll(relTarget, 0755); err != nil {
					return err
				}
			}
			continue
		}
		files.claim(target)
		if skipExisting {
			if _, err := jail.Stat(relTarget); err == nil {
				continue
			}
		}
		if parent := filepath.Dir(relTarget); parent != "." {
			if err := jail.MkdirAll(parent, 0755); err != nil {
				return err
			}
		}
		rc, err := f.Open()
		if err != nil {
			return err
		}
		out, err := jail.OpenFile(relTarget, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0644)
		if err != nil {
			rc.Close()
			return err
		}
		remaining := pkgfiles.MaxExtractBytes - totalBytes
		written, copyErr := io.Copy(out, io.LimitReader(rc, remaining+1))
		rc.Close()
		closeErr := out.Close()
		totalBytes += written
		if copyErr != nil {
			_ = jail.Remove(relTarget)
			return copyErr
		}
		if totalBytes > pkgfiles.MaxExtractBytes {
			_ = jail.Remove(relTarget)
			return fmt.Errorf("archive exceeds maximum extracted size (%d bytes)", pkgfiles.MaxExtractBytes)
		}
		if closeErr != nil {
			_ = jail.Remove(relTarget)
			return closeErr
		}
	}
	return nil
}

// Updates server MC version from detected server pack
func (p *Provisioner) adoptServerPackVersion(ctx context.Context, server *v1.Server, spec *v1.LaunchSpec) error {
	return p.adoptMCVersion(ctx, server, serverPackMCVersion(server.DataPath, spec))
}

// Updates server MC and Java versions from pack metadata
func (p *Provisioner) adoptMCVersion(ctx context.Context, server *v1.Server, evidence string) error {
	if evidence == "" || evidence == server.McVersion {
		return nil
	}
	javaMajor, err := docker.RequiredJavaMajor(evidence)
	if err != nil {
		return err
	}
	javaVersion := int32(javaMajor)
	p.action(ctx, server, "provisioner", v1.ServerActionKind_SERVER_ACTION_KIND_PROVISION_MC_VERSION,
		metrics.Attrs{"from": server.McVersion, "to": evidence},
		"pack ships MC %s, replacing configured %s", evidence, server.McVersion)
	if p.store != nil {
		if err := p.store.UpdateServerFields(ctx, server.Id, map[string]any{
			"mc_version":   evidence,
			"java_version": javaVersion,
		}); err != nil {
			p.progress(server, "warning: could not persist detected MC version: %v", err)
		}
	}
	server.McVersion = evidence
	server.JavaVersion = javaVersion
	return nil
}

// Detects Minecraft version from extracted server pack files
func serverPackMCVersion(dataPath string, spec *v1.LaunchSpec) string {
	switch spec.Kind {
	case v1.LaunchKind_LAUNCH_KIND_JAR:
		if v := jarMCVersion(joinData(dataPath, spec.Jar)); v != "" {
			return v
		}
		if spec.Jar != "server.jar" {
			return jarMCVersion(joinData(dataPath, "server.jar"))
		}
	case v1.LaunchKind_LAUNCH_KIND_ARGS_FILE:
		return forgeArgsMCVersion(spec.ArgsFile)
	}
	return ""
}

// Reads MC version from a vanilla jar version.json
func jarMCVersion(jarPath string) string {
	r, err := zip.OpenReader(jarPath)
	if err != nil {
		return ""
	}
	defer r.Close()
	for _, f := range r.File {
		if f.Name != "version.json" {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			return ""
		}
		var v struct {
			ID           string `json:"id"`
			WorldVersion int    `json:"world_version"`
		}
		err = json.NewDecoder(io.LimitReader(rc, 1<<20)).Decode(&v)
		rc.Close()
		if err != nil || v.WorldVersion <= 0 {
			return ""
		}
		return strings.TrimSpace(v.ID)
	}
	return ""
}

// Parses MC version from a forge libraries args path
func forgeArgsMCVersion(argsFile string) string {
	segs := strings.Split(filepath.ToSlash(argsFile), "/")
	if len(segs) < 2 {
		return ""
	}
	mc, _ := splitMCPrefix(segs[len(segs)-2])
	return mc
}

// Known modpack format identifiers
const (
	PackFormatFTB           = "ftb"
	PackFormatCurseForge    = "curseforge"
	PackFormatModrinth      = "modrinth"
	PackFormatATLauncher    = "atlauncher"
	PackFormatMultiMC       = "multimc"
	PackFormatGDLauncher    = "gdlauncher"
	PackFormatServerStarter = "serverstarter"
	PackFormatTechnic       = "technic"
	PackFormatServerPack    = "server-pack"
)

// Metadata detected by inspecting a pack archive
type PackInspection struct {
	Format        string
	Name          string
	Version       string
	Author        string
	Summary       string
	McVersion     string
	LoaderID      string
	Loader        v1.ModLoader
	LoaderVersion string
}

// Builds PackInspection from format name and loader evidence
func evidenceInspection(format, name, version string, ev packEvidence) *PackInspection {
	return &PackInspection{
		Format:        format,
		Name:          name,
		Version:       version,
		McVersion:     ev.mcVersion,
		LoaderID:      ev.loaderID,
		Loader:        ev.loader,
		LoaderVersion: ev.loaderVersion,
	}
}

// Inspects pack archive format matching installPackArchive detection order
func InspectPackArchive(archivePath string) (*PackInspection, error) {
	reader, err := zip.OpenReader(archivePath)
	if err != nil {
		return nil, fmt.Errorf("not a readable pack archive: %w", err)
	}
	defer reader.Close()

	if packID, versionID, ok := ftbInstallerRef(&reader.Reader); ok {
		return &PackInspection{
			Format:  PackFormatFTB,
			Name:    fmt.Sprintf("FTB pack %d", packID),
			Version: strconv.Itoa(versionID),
		}, nil
	}
	if manifest, _ := readFTBServerManifest(&reader.Reader); manifest != nil {
		return evidenceInspection(PackFormatFTB, manifest.Name, manifest.VersionName, ftbServerManifestEvidence(manifest)), nil
	}
	if manifest, _ := readCFManifest(&reader.Reader); manifest != nil {
		insp := evidenceInspection(PackFormatCurseForge, manifest.Name, manifest.Version, cfManifestEvidence(manifest))
		insp.Author = manifest.Author
		insp.Summary = manifest.Description
		return insp, nil
	}
	if index, _ := readMrpackIndex(&reader.Reader); index != nil {
		insp := evidenceInspection(PackFormatModrinth, index.Name, index.VersionID, mrpackEvidence(index))
		insp.Summary = index.Summary
		return insp, nil
	}
	if data, _ := readZipEntry(&reader.Reader, "instance.json"); data != nil {
		if inst := parseATLInstance(data); inst != nil {
			name := inst.Launcher.Pack
			if name == "" {
				name = inst.Launcher.Name
			}
			return evidenceInspection(PackFormatATLauncher, name, inst.Launcher.Version, atlEvidence(inst)), nil
		}
		if packID, versionID, ok := parseFTBAppInstance(data); ok {
			return &PackInspection{
				Format:  PackFormatFTB,
				Name:    fmt.Sprintf("FTB pack %d", packID),
				Version: strconv.Itoa(versionID),
			}, nil
		}
	}
	if pack, prefix := readMMCPack(&reader.Reader); pack != nil {
		return evidenceInspection(PackFormatMultiMC, mmcInstanceName(&reader.Reader, prefix), "", mmcEvidence(pack)), nil
	}
	if gdl, _ := readGDLConfig(&reader.Reader); gdl != nil {
		return evidenceInspection(PackFormatGDLauncher, "", "", gdlEvidence(gdl)), nil
	}
	if ssc, _ := readServerStarterConfig(&reader.Reader); ssc != nil {
		return evidenceInspection(PackFormatServerStarter, ssc.Modpack.Name, "", ssEvidence(ssc)), nil
	}
	if hasTechnicLayout(&reader.Reader) {
		return &PackInspection{Format: PackFormatTechnic}, nil
	}

	insp := &PackInspection{Format: PackFormatServerPack}
	ev := zipScriptEvidence(&reader.Reader, "")
	if ev.mcVersion == "" {
		ev.mcVersion = zipForgeArgsMC(&reader.Reader)
	}
	insp.McVersion = ev.mcVersion
	insp.LoaderID, insp.Loader, insp.LoaderVersion = ev.loaderID, ev.loader, ev.loaderVersion
	return insp, nil
}

// Start script filenames inspected for loader version pins
var packScriptNames = map[string]bool{
	"startserver.sh": true, "startserver.bat": true,
	"serverstart.sh": true, "serverstart.bat": true,
	"start.sh": true, "run.sh": true,
	"variables.txt": true,
	"settings.cfg":  true, "settings.bat": true, "settings.sh": true,
}

// Extracts literal value of a shell variable assignment
func scriptVar(s, key string) string {
	for from := 0; ; {
		i := strings.Index(s[from:], key+"=")
		if i < 0 {
			return ""
		}
		i += from
		from = i + len(key) + 1
		// Ensure key is not a suffix of another identifier
		if i > 0 && isShellWordChar(s[i-1]) {
			continue
		}
		rest := s[from:]
		rest = strings.TrimLeft(rest, "\"'")
		if end := strings.IndexAny(rest, " \t\r\n\"'"); end >= 0 {
			rest = rest[:end]
		}
		val := strings.TrimSpace(rest)
		// Ignore empty or unexpanded shell variable references
		if val == "" || strings.HasPrefix(val, "$") {
			continue
		}
		return val
	}
}

// Reports whether byte is valid in shell variable names
func isShellWordChar(c byte) bool {
	return c == '_' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

// Parses loader and MC version pins from script text
func scriptEvidence(content, mcHint string) packEvidence {
	for _, name := range minecraft.PackLoaderNames() {
		if v := scriptVar(content, strings.ToUpper(name)+"_VERSION"); v != "" {
			mc, v := splitMCPrefix(cleanLoaderVersion(v, mcHint, name))
			return loaderEvidence(name, v, mc)
		}
	}
	// Handle ServerPackCreator variables.txt format
	if ml := scriptVar(content, "MODLOADER"); ml != "" {
		return loaderEvidence(ml, scriptVar(content, "MODLOADER_VERSION"), scriptVar(content, "MINECRAFT_VERSION"))
	}
	// Handle legacy FTB settings.cfg variables
	if v := scriptVar(content, "FORGEVER"); v != "" {
		return loaderEvidence("forge", v, scriptVar(content, "MCVER"))
	}
	return packEvidence{}
}

// Scans root start scripts for loader version pins
func scriptPackEvidence(dataPath, mcHint string) packEvidence {
	entries, err := os.ReadDir(dataPath)
	if err != nil {
		return packEvidence{}
	}
	for _, e := range entries {
		if e.IsDir() || !packScriptNames[strings.ToLower(e.Name())] {
			continue
		}
		if info, err := e.Info(); err != nil || info.Size() > 1<<20 {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dataPath, e.Name()))
		if err != nil {
			continue
		}
		if ev := scriptEvidence(string(data), mcHint); ev.loaderID != "" {
			return ev
		}
	}
	return packEvidence{}
}

// Scans zip start scripts for loader version pins
func zipScriptEvidence(reader *zip.Reader, mcHint string) packEvidence {
	for _, f := range reader.File {
		if !packScriptNames[strings.ToLower(path.Base(f.Name))] || f.UncompressedSize64 > 1<<20 {
			continue
		}
		data, err := readZipFileLimit(f, 1<<20)
		if err != nil {
			continue
		}
		if ev := scriptEvidence(string(data), mcHint); ev.loaderID != "" {
			return ev
		}
	}
	return packEvidence{}
}

// Extracts MC version from Forge unix_args.txt paths in zip
func zipForgeArgsMC(reader *zip.Reader) string {
	for _, f := range reader.File {
		name := filepath.ToSlash(f.Name)
		if !strings.HasSuffix(name, "unix_args.txt") {
			continue
		}
		if v := forgeArgsMCVersion(name); v != "" {
			return v
		}
	}
	return ""
}
