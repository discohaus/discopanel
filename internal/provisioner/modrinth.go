// Modrinth modpack resolution and mrpack installation
package provisioner

import (
	"archive/zip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"path"
	"path/filepath"
	"strings"
	"sync/atomic"

	pkgfiles "github.com/discohaus/discopanel/pkg/files"
	"github.com/discohaus/discopanel/pkg/indexers/modrinth"
	"github.com/discohaus/discopanel/pkg/minecraft"
	optionsv1 "github.com/discohaus/discopanel/pkg/proto/discopanel/options/v1"
	v1 "github.com/discohaus/discopanel/pkg/proto/discopanel/v1"
	"golang.org/x/sync/errgroup"
)

// Validates name is a single safe filename without traversal
func safePlainFilename(name string) (string, error) {
	if name == "" || name == "." || name == ".." || strings.HasPrefix(name, ".") {
		return "", fmt.Errorf("invalid filename %q", name)
	}
	if strings.ContainsAny(name, "/\\") || filepath.Base(name) != name {
		return "", fmt.Errorf("invalid filename %q", name)
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return "", fmt.Errorf("invalid filename %q", name)
		}
	}
	return name, nil
}

// Schema for modrinth.index.json inside mrpack archives
type mrpackIndex struct {
	FormatVersion int               `json:"formatVersion"`
	VersionID     string            `json:"versionId"`
	Name          string            `json:"name"`
	Summary       string            `json:"summary"`
	Dependencies  map[string]string `json:"dependencies"`
	Files         []mrpackFile      `json:"files"`
}

type mrpackFile struct {
	Path      string            `json:"path"`
	Hashes    map[string]string `json:"hashes"`
	Downloads []string          `json:"downloads"`
	FileSize  int64             `json:"fileSize"`
	Env       *struct {
		Client string `json:"client"`
		Server string `json:"server"`
	} `json:"env"`
}

// Resolves a Modrinth pack into ordered archive candidates
func resolveModrinthPayloads(p *Provisioner, ctx context.Context, server *v1.Server, cfg *v1.ServerProperties, desired *desiredModpack) ([]packPayload, error) {
	client := modrinth.NewClient(p.cfg.Server.UserAgent)

	version, err := p.resolveModrinthVersion(ctx, client, cfg, desired)
	if err != nil {
		return nil, err
	}
	desired.versionID = version.ID

	files := orderedPackFiles(version)
	if len(files) == 0 {
		return nil, fmt.Errorf("Modrinth version %s has no files", version.ID)
	}

	var payloads []packPayload
	for _, file := range files {
		safeName, err := safePlainFilename(file.Filename)
		if err != nil {
			return nil, fmt.Errorf("Modrinth version %s has invalid filename: %w", version.ID, err)
		}
		payloads = append(payloads, packPayload{
			label: safeName,
			fetch: func(ctx context.Context) (string, error) {
				p.progress(server, "downloading modpack %s (%s)...", desired.id, safeName)
				dest := stagedArchivePath(server.DataPath, safeName)
				if err := p.download(ctx, file.URL, dest, mrChecksum(file.Hashes), nil, p.reporter(server, safeName)); err != nil {
					return "", err
				}
				return dest, nil
			},
		})
	}
	return payloads, nil
}

// Orders version archives preferring primary and server packs
func orderedPackFiles(version *modrinth.Version) []modrinth.File {
	var out []modrinth.File
	seen := map[string]bool{}
	add := func(f modrinth.File) {
		if f.URL == "" || seen[f.URL] {
			return
		}
		seen[f.URL] = true
		out = append(out, f)
	}
	if primary := primaryFile(version); primary != nil && isArchiveFile(primary.Filename) {
		add(*primary)
	}
	for _, f := range version.Files {
		if isArchiveFile(f.Filename) && strings.Contains(strings.ToLower(f.Filename), "server") {
			add(f)
		}
	}
	for _, f := range version.Files {
		if isArchiveFile(f.Filename) {
			add(f)
		}
	}
	// Fall back to primary file when no archives match
	if len(out) == 0 {
		if primary := primaryFile(version); primary != nil {
			add(*primary)
		}
	}
	return out
}

// Reports whether filename has a pack archive extension
func isArchiveFile(name string) bool {
	lower := strings.ToLower(name)
	return strings.HasSuffix(lower, ".zip") || strings.HasSuffix(lower, ".mrpack")
}

// Normalizes version number pin to installed version ID
func (p *Provisioner) settleModrinthPin(ctx context.Context, cfg *v1.ServerProperties, desired *desiredModpack, manifest *v1.Manifest) {
	if p.cfg == nil || desired == nil || desired.source != optionsv1.PackSource_PACK_SOURCE_MODRINTH || desired.versionID == "" {
		return
	}
	if manifest == nil || manifest.Modpack == nil {
		return
	}
	installed := manifest.Modpack
	if installed.Source != desired.source || installed.Id != desired.id || installed.VersionId == "" || installed.VersionId == desired.versionID {
		return
	}
	// Resolve version number to compare against installed ID
	version, err := p.resolveModrinthVersion(ctx, modrinth.NewClient(p.cfg.Server.UserAgent), cfg, desired)
	if err != nil || version.ID != installed.VersionId {
		return
	}
	desired.versionID = version.ID
}

// Resolves Modrinth pack version to install
func (p *Provisioner) resolveModrinthVersion(ctx context.Context, client *modrinth.Client, cfg *v1.ServerProperties, desired *desiredModpack) (*modrinth.Version, error) {
	if desired.id == "" {
		return nil, fmt.Errorf("no Modrinth modpack configured")
	}

	// Try direct lookup for explicit version ID
	if desired.versionID != "" {
		if v, err := client.GetVersion(ctx, desired.versionID); err == nil {
			return v, nil
		}
	}

	versions, err := client.GetProjectVersionsFiltered(ctx, desired.id, nil, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to list versions for Modrinth pack %q: %w", desired.id, err)
	}
	if len(versions) == 0 {
		return nil, fmt.Errorf("Modrinth pack %q has no versions", desired.id)
	}

	// Match pinned version by ID or version number
	if desired.versionID != "" {
		for i := range versions {
			if versions[i].ID == desired.versionID || versions[i].VersionNumber == desired.versionID {
				return &versions[i], nil
			}
		}
		return nil, fmt.Errorf("version %q not found for Modrinth pack %q", desired.versionID, desired.id)
	}

	// Pick newest version matching configured release channel
	channel := strVal(cfg.ModrinthModpackVersionType)
	if channel == "" {
		channel = "release"
	}
	if pick := pickAllowedVersion(versions, channel); pick != nil {
		return pick, nil
	}
	return nil, fmt.Errorf("Modrinth pack %q has no %s versions (available: %s), adjust the Modrinth Modpack Version Type property",
		desired.id, channel, strings.Join(versionTypesOf(versions), ", "))
}

// Returns newest version matching allowed release channels
func pickAllowedVersion(versions []modrinth.Version, channel string) *modrinth.Version {
	allowed := map[string]bool{"release": true}
	switch channel {
	case "beta":
		allowed["beta"] = true
	case "alpha":
		allowed["beta"] = true
		allowed["alpha"] = true
	}
	for i := range versions {
		if allowed[versions[i].VersionType] {
			return &versions[i]
		}
	}
	return nil
}

// Lists distinct release channels with stable first
func versionTypesOf(versions []modrinth.Version) []string {
	seen := map[string]bool{}
	var out []string
	add := func(t string) {
		if t != "" && !seen[t] {
			seen[t] = true
			out = append(out, t)
		}
	}
	for _, want := range []string{"release", "beta", "alpha"} {
		for i := range versions {
			if versions[i].VersionType == want {
				add(want)
			}
		}
	}
	for i := range versions {
		add(versions[i].VersionType)
	}
	return out
}

// Reads modrinth.index.json at archive root or one directory deep
func readMrpackIndex(reader *zip.Reader) (*mrpackIndex, string) {
	for _, f := range reader.File {
		name := f.Name
		prefix := ""
		if idx := strings.Index(name, "/"); idx >= 0 && strings.Count(name, "/") == 1 {
			prefix = name[:idx+1]
			name = name[idx+1:]
		}
		if name != "modrinth.index.json" {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			continue
		}
		var index mrpackIndex
		err = json.NewDecoder(rc).Decode(&index)
		rc.Close()
		if err == nil {
			return &index, prefix
		}
	}
	return nil, ""
}

// Extracts loader metadata from a Modrinth pack index
func mrpackEvidence(index *mrpackIndex) packEvidence {
	mc := index.Dependencies["minecraft"]
	// Dependency keys use loader name with optional -loader suffix
	for _, name := range minecraft.PackLoaderNames() {
		for _, key := range []string{name, name + "-loader"} {
			if version := index.Dependencies[key]; version != "" {
				return loaderEvidence(name, version, mc)
			}
		}
	}
	// Preserve unknown loader dependency keys for error messages
	ev := packEvidence{mcVersion: mc}
	for key, version := range index.Dependencies {
		if key != "minecraft" {
			ev.loaderID = key + "-" + version
		}
	}
	return ev
}

// Downloads mrpack files, applies overrides, and installs loader
func (p *Provisioner) installFromMrpackIndex(ctx context.Context, server *v1.Server, cfg *v1.ServerProperties, reader *zip.ReadCloser, index *mrpackIndex, prefix string, opts packInstallOpts) (*Result, error) {
	force := opts.force
	excludes := p.packRuleExcludes(server, cfg, opts)
	forceIncludes := packForceIncludes(cfg)

	// Queue wanted files and flag client mods for sweep
	var pending []mrpackFile
	var packFlagged []string
	total := 0
	for _, file := range index.Files {
		wanted, clientReason := mrpackFileWanted(file, excludes, forceIncludes)
		if !wanted {
			p.progress(server, "skipping excluded file %s", file.Path)
			continue
		}
		if clientReason != "" {
			rel := path.Clean(filepath.ToSlash(file.Path))
			// Skip client-only non-mod files immediately
			if !strings.HasPrefix(rel, "mods/") {
				p.progress(server, "skipping %s %s", clientReason, file.Path)
				continue
			}
			packFlagged = append(packFlagged, strings.ToLower(filepath.Base(file.Path)))
		}
		total++
		if len(file.Downloads) == 0 {
			return nil, fmt.Errorf("mrpack file %q has no download URLs", file.Path)
		}
		if strings.HasPrefix(filepath.ToSlash(file.Path), "/") || filepath.IsAbs(file.Path) {
			return nil, fmt.Errorf("mrpack file %q has an illegal path", file.Path)
		}
		if _, err := pkgfiles.ResolveUnder(server.DataPath, filepath.FromSlash(file.Path)); err != nil {
			return nil, fmt.Errorf("mrpack file %q escapes server directory: %w", file.Path, err)
		}
		dest := joinData(server.DataPath, file.Path)
		if err := refusedPath(dest); err != nil {
			return nil, err
		}
		opts.files.claim(dest)
		if !force && fileExists(dest) {
			continue
		}
		pending = append(pending, file)
	}
	p.progress(server, "installing %s: downloading %d files (%d already present)...",
		index.Name, len(pending), total-len(pending))

	var done atomic.Int64
	done.Store(int64(total - len(pending)))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(packDownloadConcurrency)
	for _, file := range pending {
		g.Go(func() error {
			dest := joinData(server.DataPath, file.Path)
			sum := mrpackChecksum(file.Hashes)

			var err error
			for _, u := range file.Downloads {
				if err = p.download(gctx, u, dest, sum, nil, nil); err == nil {
					break
				}
			}
			if err != nil {
				return fmt.Errorf("failed to download %q: %w", file.Path, err)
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

	// Apply overrides then server-overrides on top
	for _, dir := range []string{"overrides/", "server-overrides/"} {
		if err := p.extractZipPrefix(reader, prefix+dir, server.DataPath, !force, excludes, opts.files); err != nil {
			return nil, fmt.Errorf("failed to apply %s: %w", strings.TrimSuffix(dir, "/"), err)
		}
	}

	p.disableClientOnlyMods(ctx, server, forceIncludes, packFlagged)

	return p.installPackRuntime(ctx, server, cfg, mrpackEvidence(index))
}

// Evaluates include/exclude rules and flags client-only files for sweep
func mrpackFileWanted(file mrpackFile, excludes, forceIncludes []string) (bool, string) {
	name := strings.ToLower(filepath.Base(file.Path))
	for _, pattern := range forceIncludes {
		if strings.Contains(name, pattern) {
			return true, ""
		}
	}
	for _, pattern := range excludes {
		if strings.Contains(name, pattern) {
			return false, ""
		}
	}
	// Flag known client mods even without env metadata
	if knownClientMod(name) {
		return true, "known client-only file"
	}
	if file.Env != nil && file.Env.Server == "unsupported" {
		return true, "client-only file"
	}
	return true, ""
}

// Persisted install metadata for one Modrinth project
type modrinthProjectState struct {
	VersionID    string   `json:"version_id"`
	FileName     string   `json:"file_name"`
	McVersion    string   `json:"mc_version"`
	Loader       string   `json:"loader"`
	RequiredDeps []string `json:"required_deps,omitempty"`
	OptionalDeps []string `json:"optional_deps,omitempty"`
}

type modrinthInstallState struct {
	Version  int                             `json:"version"`
	Projects map[string]modrinthProjectState `json:"projects"`
}

const modrinthStateRel = ".discopanel/modrinth-projects.json"

func readModrinthState(dataPath string) *modrinthInstallState {
	empty := &modrinthInstallState{Version: 1, Projects: map[string]modrinthProjectState{}}
	f, info, err := pkgfiles.OpenFileUnder(dataPath, modrinthStateRel)
	if err != nil {
		return empty
	}
	defer f.Close()
	if !info.Mode().IsRegular() {
		return empty
	}
	data, err := io.ReadAll(io.LimitReader(f, 10<<20))
	if err != nil {
		return empty
	}
	var state modrinthInstallState
	if json.Unmarshal(data, &state) != nil || state.Projects == nil {
		return empty
	}
	return &state
}

func writeModrinthState(dataPath string, state *modrinthInstallState) error {
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	return pkgfiles.WriteFileUnder(dataPath, modrinthStateRel, data, 0644)
}

// Installs configured Modrinth mods skipping already installed ones
func (p *Provisioner) installModrinthProjects(ctx context.Context, server *v1.Server, cfg *v1.ServerProperties, mcVersion string, force bool) error {
	projects := minecraft.SplitPatterns(strVal(cfg.ModrinthProjects))
	if len(projects) == 0 {
		return nil
	}
	modsDir := minecraft.GetModsPath(server.DataPath, server.ModLoader)
	if modsDir == "" {
		return fmt.Errorf("modrinth projects need a server type with a mods directory")
	}
	modsRel, err := filepath.Rel(server.DataPath, modsDir)
	if err != nil || modsRel == ".." || strings.HasPrefix(modsRel, ".."+string(filepath.Separator)) {
		return fmt.Errorf("mods directory escapes server data directory")
	}

	// Prefer configured Modrinth loader override over detected dialect
	facets := []string{strVal(cfg.ModrinthLoader)}
	if facets[0] == "" {
		facets = minecraft.DialectFacets(minecraft.ResolveDialects(server.ModLoader, server.DataPath, modsDir))
	}
	if len(facets) == 0 {
		return fmt.Errorf("modrinth projects need the Modrinth Loader property set for this server")
	}
	loaderName := facets[0]

	depMode := strVal(cfg.ModrinthDownloadDependencies)
	versionType := strVal(cfg.ModrinthProjectsDefaultVersionType)
	if versionType == "" {
		versionType = "release"
	}

	state := readModrinthState(server.DataPath)
	stateDirty := false
	var client *modrinth.Client
	visited := map[string]bool{}
	queue := append([]string{}, projects...)
	var installErr error

	for len(queue) > 0 {
		project := queue[0]
		queue = queue[1:]
		if project == "" || visited[project] {
			continue
		}
		visited[project] = true

		// Skip network lookup when recorded jar exists on disk
		if !force {
			if entry, ok := state.Projects[project]; ok &&
				entry.McVersion == mcVersion && entry.Loader == loaderName {
				if safeCached, serr := safePlainFilename(entry.FileName); serr == nil {
					cachedDest := joinData(server.DataPath, filepath.Join(modsRel, safeCached))
					if refusedPath(cachedDest) == nil && fileExists(cachedDest) {
						if depMode == "required" || depMode == "optional" {
							queue = append(queue, entry.RequiredDeps...)
							if depMode == "optional" {
								queue = append(queue, entry.OptionalDeps...)
							}
						}
						continue
					}
				}
			}
		}

		if client == nil {
			client = modrinth.NewClient(p.cfg.Server.UserAgent)
		}
		versions, err := client.GetProjectVersionsFiltered(ctx, project, facets, []string{mcVersion})
		if err != nil {
			installErr = fmt.Errorf("failed to resolve Modrinth project %q: %w", project, err)
			break
		}
		if len(versions) == 0 {
			installErr = fmt.Errorf("Modrinth project %q has no version for %s %s", project, loaderName, mcVersion)
			break
		}
		pick := pickAllowedVersion(versions, versionType)
		if pick == nil {
			installErr = fmt.Errorf("Modrinth project %q has no %s versions for %s %s (available: %s), adjust the Modrinth Default Version Type property",
				project, versionType, loaderName, mcVersion, strings.Join(versionTypesOf(versions), ", "))
			break
		}

		file := primaryFile(pick)
		if file == nil {
			continue
		}

		safeName, err := safePlainFilename(file.Filename)
		if err != nil {
			installErr = fmt.Errorf("Modrinth project %q returned invalid filename: %w", project, err)
			break
		}

		dest := joinData(server.DataPath, filepath.Join(modsRel, safeName))
		if err := refusedPath(dest); err != nil {
			installErr = err
			break
		}
		if force || !fileExists(dest) {
			p.progress(server, "installing mod %s (%s)...", project, pick.VersionNumber)
			if err := p.download(ctx, file.URL, dest, mrChecksum(file.Hashes), nil, nil); err != nil {
				installErr = fmt.Errorf("failed to download Modrinth project %q: %w", project, err)
				break
			}
		}

		var requiredDeps, optionalDeps []string
		for _, dep := range pick.Dependencies {
			if dep.ProjectID == nil {
				continue
			}
			switch dep.DependencyType {
			case "required":
				requiredDeps = append(requiredDeps, *dep.ProjectID)
			case "optional":
				optionalDeps = append(optionalDeps, *dep.ProjectID)
			}
		}
		state.Projects[project] = modrinthProjectState{
			VersionID:    pick.ID,
			FileName:     safeName,
			McVersion:    mcVersion,
			Loader:       loaderName,
			RequiredDeps: requiredDeps,
			OptionalDeps: optionalDeps,
		}
		stateDirty = true

		if depMode == "required" || depMode == "optional" {
			queue = append(queue, requiredDeps...)
			if depMode == "optional" {
				queue = append(queue, optionalDeps...)
			}
		}
	}

	if stateDirty {
		if err := writeModrinthState(server.DataPath, state); err != nil && installErr == nil {
			installErr = fmt.Errorf("failed to record installed Modrinth projects: %w", err)
		}
	}
	return installErr
}
