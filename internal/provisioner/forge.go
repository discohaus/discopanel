package provisioner

import (
	"context"
	"encoding/xml"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/discohaus/discopanel/pkg/hub"
	v1 "github.com/discohaus/discopanel/pkg/proto/discopanel/v1"
)

// Forge and NeoForge API base URLs
func forgePromotionsURL() string {
	return hub.ForgeFiles() + "/net/minecraftforge/forge/promotions_slim.json"
}
func forgeMavenURL() string    { return hub.ForgeMaven() + "/net/minecraftforge/forge" }
func neoforgeMavenURL() string { return hub.NeoForge() + "/releases/net/neoforged/neoforge" }
func neoforgeVersionAPI() string {
	return hub.NeoForge() + "/api/maven/versions/releases/net/neoforged/neoforge"
}
func neoforgeLegacyURL() string { return hub.NeoForge() + "/releases/net/neoforged/forge" }
func neoforgeLegacyAPI() string {
	return hub.NeoForge() + "/api/maven/versions/releases/net/neoforged/forge"
}

// Runs Forge installer then detects launch layout
func (p *Provisioner) installForge(ctx context.Context, server *v1.Server, cfg *v1.ServerProperties, forgeVersion string) (*Result, error) {
	mc := server.McVersion

	installerRel, resolvedVersion, err := p.fetchForgeInstaller(ctx, server, cfg, mc, forgeVersion)
	if err != nil {
		return nil, err
	}

	treeKey := libTreeKey("forge", mc, resolvedVersion)
	p.restoreLibTree(server, treeKey)

	p.progress(server, "running Forge %s installer (this can take a few minutes)...", resolvedVersion)
	cmd := []string{"java", "-jar", filepath.ToSlash(installerRel), "--installServer"}
	if err := p.runInstallerContainer(ctx, server, cfg, cmd); err != nil {
		return nil, fmt.Errorf("Forge installer failed: %w", err)
	}

	spec, err := detectForgeLaunch(server.DataPath, "minecraftforge/forge", resolvedVersion)
	if err != nil {
		return nil, err
	}
	p.saveLibTree(server, treeKey)
	return p.finishLaunch(server, spec, v1.ModLoader_MOD_LOADER_FORGE, resolvedVersion, mc)
}

// Resolves Forge version and downloads the installer jar
func (p *Provisioner) fetchForgeInstaller(ctx context.Context, server *v1.Server, cfg *v1.ServerProperties, mc, forgeVersion string) (string, string, error) {
	installerRel := filepath.Join(".discopanel", "installers", "forge-installer.jar")

	// Use local Forge installer path if configured
	if local := strVal(cfg.ForgeInstaller); local != "" {
		rel := strings.TrimPrefix(filepath.ToSlash(local), "/data/")
		if !fileExists(joinData(server.DataPath, rel)) {
			return "", "", fmt.Errorf("forge installer %q not found in the server data directory", rel)
		}
		return rel, forgeVersion, nil
	}

	// Download Forge installer from custom URL if configured
	if u := strVal(cfg.ForgeInstallerUrl); u != "" {
		p.progress(server, "downloading Forge installer from %s...", u)
		if err := p.download(ctx, u, joinData(server.DataPath, installerRel), nil, nil, p.reporter(server, "forge installer")); err != nil {
			return "", "", err
		}
		return installerRel, forgeVersion, nil
	}

	if forgeVersion == "" {
		var promotions struct {
			Promos map[string]string `json:"promos"`
		}
		if err := p.getJSON(ctx, forgePromotionsURL(), &promotions); err != nil {
			return "", "", fmt.Errorf("failed to fetch Forge promotions: %w", err)
		}
		forgeVersion = promotions.Promos[mc+"-recommended"]
		if forgeVersion == "" {
			forgeVersion = promotions.Promos[mc+"-latest"]
		}
		if forgeVersion == "" {
			return "", "", fmt.Errorf("Forge has no builds for MC %s", mc)
		}
	}

	// Resolve exact Maven version directory including legacy suffixes
	artifactVersion, err := p.resolveForgeMavenVersion(ctx, mc, forgeVersion)
	if err != nil {
		return "", "", err
	}

	installerURL := fmt.Sprintf("%s/%s/forge-%s-installer.jar", forgeMavenURL(), artifactVersion, artifactVersion)
	sum, _ := p.fetchChecksumSidecar(ctx, installerURL, "sha256")

	p.progress(server, "downloading Forge %s installer...", forgeVersion)
	if err := p.download(ctx, installerURL, joinData(server.DataPath, installerRel), sum, nil, p.reporter(server, "forge installer")); err != nil {
		return "", "", err
	}
	return installerRel, forgeVersion, nil
}

// Resolves exact Maven version directory for Forge
func (p *Provisioner) resolveForgeMavenVersion(ctx context.Context, mc, forgeVersion string) (string, error) {
	want := mc + "-" + forgeVersion

	body, err := p.getText(ctx, forgeMavenURL()+"/maven-metadata.xml")
	if err != nil {
		// Fall back to plain version name when metadata fails
		return want, nil
	}

	versions := mavenVersions(body)
	for _, v := range versions {
		if v == want {
			return v, nil
		}
	}
	for _, v := range versions {
		if strings.HasPrefix(v, want+"-") {
			return v, nil
		}
	}
	return want, nil
}

// Parses published versions from Maven metadata oldest first
func mavenVersions(body string) []string {
	var metadata struct {
		Versioning struct {
			Versions struct {
				Version []string `xml:"version"`
			} `xml:"versions"`
		} `xml:"versioning"`
	}
	if err := xml.Unmarshal([]byte(body), &metadata); err != nil {
		return nil
	}
	return metadata.Versioning.Versions.Version
}

// Resolves and runs the NeoForge installer
func (p *Provisioner) installNeoForge(ctx context.Context, server *v1.Server, cfg *v1.ServerProperties, neoVersion string) (*Result, error) {
	mc := server.McVersion

	mavenBase, artifact, artifactVersion := neoforgeCoordinates(mc, neoVersion)
	if neoVersion == "" {
		var err error
		neoVersion, mavenBase, artifact, err = p.resolveNeoForgeVersion(ctx, mc)
		if err != nil {
			return nil, err
		}
		artifactVersion = neoVersion
	}

	installerRel := filepath.Join(".discopanel", "installers", "neoforge-installer.jar")
	installerURL := fmt.Sprintf("%s/%s/%s-%s-installer.jar", mavenBase, artifactVersion, artifact, artifactVersion)
	sum, _ := p.fetchChecksumSidecar(ctx, installerURL, "sha256")

	p.progress(server, "downloading NeoForge %s installer...", neoVersion)
	if err := p.download(ctx, installerURL, joinData(server.DataPath, installerRel), sum, nil, p.reporter(server, "neoforge installer")); err != nil {
		return nil, err
	}

	treeKey := libTreeKey("neoforge", mc, neoVersion)
	p.restoreLibTree(server, treeKey)

	p.progress(server, "running NeoForge %s installer (this can take a few minutes)...", neoVersion)
	cmd := []string{"java", "-jar", filepath.ToSlash(installerRel), "--installServer"}
	if err := p.runInstallerContainer(ctx, server, cfg, cmd); err != nil {
		return nil, fmt.Errorf("NeoForge installer failed: %w", err)
	}

	spec, err := detectForgeLaunch(server.DataPath, "neoforged/neoforge", neoVersion)
	if err != nil {
		// Legacy NeoForge builds install under neoforged/forge
		spec, err = detectForgeLaunch(server.DataPath, "neoforged/forge", neoVersion)
		if err != nil {
			return nil, err
		}
	}
	p.saveLibTree(server, treeKey)
	return p.finishLaunch(server, spec, v1.ModLoader_MOD_LOADER_NEOFORGE, neoVersion, mc)
}

// Only Minecraft version NeoForge published as a Forge fork
const neoforgeLegacyMC = "1.20.1"

// Maps a pinned NeoForge version to its Maven coordinates
func neoforgeCoordinates(mc, version string) (string, string, string) {
	if mc != neoforgeLegacyMC {
		return neoforgeMavenURL(), "neoforge", version
	}
	// Legacy builds carry the Minecraft version as a prefix
	return neoforgeLegacyURL(), "forge", mc + "-" + strings.TrimPrefix(version, mc+"-")
}

// Picks the newest NeoForge version for an MC version
func (p *Provisioner) resolveNeoForgeVersion(ctx context.Context, mc string) (string, string, string, error) {
	api, maven, artifact := neoforgeVersionAPI(), neoforgeMavenURL(), "neoforge"

	prefix := neoforgePrefix(mc)
	if mc == neoforgeLegacyMC {
		api, maven, artifact = neoforgeLegacyAPI(), neoforgeLegacyURL(), "forge"
		prefix = neoforgeLegacyMC + "-"
	}

	var listing struct {
		Versions []string `json:"versions"`
	}
	if err := p.getJSON(ctx, api, &listing); err != nil {
		return "", "", "", fmt.Errorf("failed to list NeoForge versions: %w", err)
	}

	var matches []string
	for _, v := range listing.Versions {
		if strings.HasPrefix(v, prefix) {
			matches = append(matches, v)
		}
	}
	if len(matches) == 0 {
		return "", "", "", fmt.Errorf("NeoForge has no builds for MC %s", mc)
	}

	// Prefer newest stable release then newest beta
	pick := ""
	for i := len(matches) - 1; i >= 0; i-- {
		if !strings.Contains(matches[i], "-beta") {
			pick = matches[i]
			break
		}
	}
	if pick == "" {
		pick = matches[len(matches)-1]
	}
	return pick, maven, artifact, nil
}

// Maps an MC version to its NeoForge prefix
func neoforgePrefix(mc string) string {
	parts := strings.Split(mc, ".")
	if strings.HasPrefix(mc, "1.") {
		// Legacy 1.x versions map to minor.patch prefix
		if len(parts) == 2 {
			return parts[1] + ".0."
		}
		return parts[1] + "." + parts[2] + "."
	}
	// Date-based versions pad two-part numbers with zero
	if len(parts) == 2 {
		return mc + ".0."
	}
	return mc + "."
}

// Fetches optional Maven checksum sidecar file
func (p *Provisioner) fetchChecksumSidecar(ctx context.Context, artifactURL, algo string) (*checksum, error) {
	body, err := p.getText(ctx, artifactURL+"."+algo)
	if err != nil {
		return nil, err
	}
	value := strings.Fields(strings.TrimSpace(body))
	if len(value) == 0 {
		return nil, fmt.Errorf("empty checksum sidecar")
	}
	return &checksum{algo: algo, value: value[0]}, nil
}

// Locates the launch entry produced by a Forge installer
func detectForgeLaunch(dataPath, vendorPath, version string) (*v1.LaunchSpec, error) {
	if spec := argsFileLaunch(dataPath, filepath.Join("libraries", "net", filepath.FromSlash(vendorPath)), version); spec != nil {
		return spec, nil
	}
	// Legacy Forge installs a runnable jar in root
	for _, name := range []string{"forge", "neoforge"} {
		if jar := rootLoaderJar(dataPath, name); jar != "" {
			return jarLaunch(jar), nil
		}
	}
	return nil, fmt.Errorf("installer completed but no launchable server was found (expected libraries/net/%s/*/unix_args.txt or a forge server jar)", vendorPath)
}

// Finds unix_args.txt for pinned or newest Forge version
func argsFileLaunch(dataPath, artifactDir, version string) *v1.LaunchSpec {
	matches, err := filepath.Glob(filepath.Join(dataPath, artifactDir, "*", "unix_args.txt"))
	if err != nil || len(matches) == 0 {
		return nil
	}
	rel, err := filepath.Rel(dataPath, pickForgeArgs(matches, version))
	if err != nil {
		return nil
	}
	return &v1.LaunchSpec{Kind: v1.LaunchKind_LAUNCH_KIND_ARGS_FILE, ArgsFile: filepath.ToSlash(rel)}
}

// Finds root loader jar preferring universal builds
func rootLoaderJar(dataPath, loaderName string) string {
	matches, _ := filepath.Glob(filepath.Join(dataPath, loaderName+"-*.jar"))
	jar := ""
	for _, m := range matches {
		name := filepath.Base(m)
		lower := strings.ToLower(name)
		if strings.Contains(lower, "installer") {
			continue
		}
		if jar == "" || strings.Contains(lower, "universal") {
			jar = name
		}
	}
	return jar
}

// Selects matching version args file or most recently modified
func pickForgeArgs(matches []string, version string) string {
	if version != "" {
		for _, m := range matches {
			dir := filepath.Base(filepath.Dir(m))
			if dir == version || strings.HasSuffix(dir, "-"+version) {
				return m
			}
		}
	}
	// Pick newest by mtime since lexical version sorting fails
	best := matches[0]
	var bestTime time.Time
	for _, m := range matches {
		info, err := os.Stat(m)
		if err != nil {
			continue
		}
		if info.ModTime().After(bestTime) {
			bestTime = info.ModTime()
			best = m
		}
	}
	return best
}
