// Sponge platform installers backed by the Sponge downloads API
package provisioner

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/discohaus/discopanel/pkg/hub"
	"github.com/discohaus/discopanel/pkg/minecraft"
	v1 "github.com/discohaus/discopanel/pkg/proto/discopanel/v1"
	"github.com/discohaus/discopanel/pkg/protometa"
)

// Sponge downloads API base for published artifacts
func spongeArtifactsURL() string {
	return hub.Sponge() + "/v2/groups/org.spongepowered/artifacts"
}

// Resolved Sponge build with its jar and version tags
type spongeBuild struct {
	version string
	tags    map[string]string
	jar     serverJar
}

// Fetches the newest build tagged for a Minecraft version
func (p *Provisioner) newestSpongeVersion(ctx context.Context, artifact, mc string, recommended bool) (string, map[string]string, error) {
	query := url.Values{"tags": {",minecraft:" + mc}, "limit": {"1"}}
	if recommended {
		query.Set("recommended", "true")
	}
	var listing struct {
		Artifacts map[string]struct {
			TagValues map[string]string `json:"tagValues"`
		} `json:"artifacts"`
	}
	listURL := fmt.Sprintf("%s/%s/versions?%s", spongeArtifactsURL(), artifact, query.Encode())
	if err := p.getJSON(ctx, listURL, &listing); err != nil {
		return "", nil, err
	}
	for version, entry := range listing.Artifacts {
		if entry.TagValues["minecraft"] == mc {
			return version, entry.TagValues, nil
		}
	}
	return "", nil, nil
}

// Resolves the newest Sponge jar for a Minecraft version
func (p *Provisioner) resolveSpongeBuild(ctx context.Context, artifact string, loader v1.ModLoader, mc string) (*spongeBuild, error) {
	label := protometa.Label(loader)

	// Prefer recommended builds then fall back to any build
	version, tags, err := p.newestSpongeVersion(ctx, artifact, mc, true)
	if err == nil && version == "" {
		version, tags, err = p.newestSpongeVersion(ctx, artifact, mc, false)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to list %s builds for MC %s: %w", label, mc, err)
	}
	if version == "" {
		return nil, noBuildf("%s has no builds for MC %s", label, mc)
	}

	var detail struct {
		Assets []struct {
			Classifier  string `json:"classifier"`
			Extension   string `json:"extension"`
			DownloadURL string `json:"downloadUrl"`
			SHA1        string `json:"sha1"`
		} `json:"assets"`
	}
	detailURL := fmt.Sprintf("%s/%s/versions/%s", spongeArtifactsURL(), artifact, url.PathEscape(version))
	if err := p.getJSON(ctx, detailURL, &detail); err != nil {
		return nil, fmt.Errorf("failed to resolve %s %s: %w", label, version, err)
	}

	// Modern builds ship a universal jar, legacy ones plain
	for _, classifier := range []string{"universal", ""} {
		for _, asset := range detail.Assets {
			if asset.Extension != "jar" || asset.Classifier != classifier || asset.DownloadURL == "" {
				continue
			}
			parsed, err := url.Parse(asset.DownloadURL)
			if err != nil {
				return nil, fmt.Errorf("%s lists an unusable download for %s: %w", label, version, err)
			}
			var sum *checksum
			if asset.SHA1 != "" {
				sum = &checksum{algo: "sha1", value: asset.SHA1}
			}
			return &spongeBuild{
				version: version,
				tags:    tags,
				jar:     serverJar{name: path.Base(parsed.Path), url: asset.DownloadURL, sum: sum},
			}, nil
		}
	}
	return nil, fmt.Errorf("%s %s publishes no server jar", label, version)
}

// Installs the newest SpongeVanilla build for a version
func (p *Provisioner) installSpongeVanilla(ctx context.Context, server *v1.Server) (*Result, error) {
	loader := v1.ModLoader_MOD_LOADER_SPONGE_VANILLA
	build, err := p.resolveSpongeBuild(ctx, "spongevanilla", loader, server.McVersion)
	if err != nil {
		return nil, err
	}
	p.progress(server, "resolved SpongeVanilla %s", build.version)
	return p.installServerJar(ctx, server, loader, build.jar, build.version)
}

// Installs Forge then adds the matching SpongeForge mod
func (p *Provisioner) installSpongeForge(ctx context.Context, server *v1.Server, cfg *v1.ServerProperties) (*Result, error) {
	loader := v1.ModLoader_MOD_LOADER_SPONGE_FORGE
	build, err := p.resolveSpongeBuild(ctx, "spongeforge", loader, server.McVersion)
	if err != nil {
		return nil, err
	}

	// Explicit Forge pins win over the build Sponge targets
	forgeVersion := strVal(cfg.ForgeVersion)
	if forgeVersion == "" {
		forgeVersion = spongeForgeTarget(build.tags["forge"])
	}
	p.progress(server, "resolved SpongeForge %s", build.version)

	result, err := p.installForge(ctx, server, cfg, forgeVersion)
	if err != nil {
		return nil, err
	}
	if err := p.installSpongeForgeMod(ctx, server, loader, build); err != nil {
		return nil, err
	}
	// Keep the Sponge loader while Forge launches the server
	result.Loader = loader
	result.LoaderVersion = build.version
	return result, nil
}

// Keeps full Forge versions and drops bare legacy build numbers
func spongeForgeTarget(tag string) string {
	if strings.Contains(tag, ".") {
		return tag
	}
	return ""
}

// Places the SpongeForge jar into the mods directory
func (p *Provisioner) installSpongeForgeMod(ctx context.Context, server *v1.Server, loader v1.ModLoader, build *spongeBuild) error {
	name, err := safePlainFilename(build.jar.name)
	if err != nil || !strings.EqualFold(filepath.Ext(name), ".jar") {
		return fmt.Errorf("upstream offered %q, which is not a usable mod jar name", build.jar.name)
	}
	modsDir := minecraft.LoaderFor(loader).ModsDirectory

	// Remove older SpongeForge jars so only one loads
	stale, _ := filepath.Glob(filepath.Join(joinData(server.DataPath, modsDir), "spongeforge-*.jar"))
	for _, old := range stale {
		if filepath.Base(old) != name {
			_ = os.Remove(old)
		}
	}

	p.progress(server, "downloading %s...", name)
	dest := joinData(server.DataPath, path.Join(modsDir, name))
	return p.download(ctx, build.jar.url, dest, build.jar.sum, nil, p.reporter(server, name))
}
