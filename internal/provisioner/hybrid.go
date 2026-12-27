// Hybrid mod and plugin server installers
package provisioner

import (
	"archive/zip"
	"context"
	"fmt"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"

	pkgfiles "github.com/discohaus/discopanel/pkg/files"
	"github.com/discohaus/discopanel/pkg/hub"
	"github.com/discohaus/discopanel/pkg/minecraft"
	v1 "github.com/discohaus/discopanel/pkg/proto/discopanel/v1"
	"github.com/discohaus/discopanel/pkg/protometa"
)

// GitHub repositories publishing hybrid server releases
const (
	arclightRepo        = "IzzelAliz/Arclight"
	catServerRepo       = "Luohuayu/CatServer"
	kettingLauncherRepo = "kettingpowered/kettinglauncher"
	crucibleRepo        = "CrucibleMC/Crucible"
	magmaMaintainedOrg  = "magmamaintained"
)

// Only version the unversioned CatServer universal jar targets
const catServerUniversalMC = "1.12.2"

// Hybrid project API base URLs
func mohistAPIURL() string { return hub.Mohist() }
func magmaAPIURL() string  { return hub.Magma() + "/api/versions" }
func kettingMavenURL() string {
	return hub.Ketting() + "/Ketting-Server-Releases/org/kettingpowered/server/forge"
}

// Installs the newest MohistMC project build for a version
func (p *Provisioner) installMohistProject(ctx context.Context, server *v1.Server, project string, loader v1.ModLoader) (*Result, error) {
	mc := server.McVersion
	label := protometa.Label(loader)

	var builds []struct {
		ID     int    `json:"id"`
		SHA256 string `json:"file_sha256"`
	}
	buildsURL := fmt.Sprintf("%s/project/%s/%s/builds", mohistAPIURL(), project, url.PathEscape(mc))
	if err := p.getJSON(ctx, buildsURL, &builds); err != nil && !isNotFound(err) {
		return nil, fmt.Errorf("failed to list %s builds for MC %s: %w", label, mc, err)
	}
	if len(builds) == 0 {
		return nil, noBuildf("%s has no builds for MC %s", label, mc)
	}
	newest := builds[0]
	for _, build := range builds[1:] {
		if build.ID > newest.ID {
			newest = build
		}
	}

	var sum *checksum
	if newest.SHA256 != "" {
		sum = &checksum{algo: "sha256", value: newest.SHA256}
	}
	p.progress(server, "resolved %s build %d for MC %s", label, newest.ID, mc)
	jar := serverJar{
		name: fmt.Sprintf("%s-%s-%d-server.jar", project, mc, newest.ID),
		url:  fmt.Sprintf("%s/%d/download", buildsURL, newest.ID),
		sum:  sum,
	}
	return p.installServerJar(ctx, server, loader, jar, strconv.Itoa(newest.ID))
}

// Arclight platform flavors in default preference order
var arclightFlavors = []string{"neoforge", "forge", "fabric"}

// Maps the mods already installed to an Arclight flavor
func arclightFlavorFor(server *v1.Server) string {
	switch minecraft.InferModsLoader(minecraft.GetModsPath(server.DataPath, server.ModLoader)) {
	case v1.ModLoader_MOD_LOADER_NEOFORGE:
		return "neoforge"
	case v1.ModLoader_MOD_LOADER_FORGE:
		return "forge"
	case v1.ModLoader_MOD_LOADER_FABRIC, v1.ModLoader_MOD_LOADER_QUILT:
		return "fabric"
	}
	return ""
}

// Finds the preferred flavor jar a release ships
func arclightAsset(release *githubRelease, flavors []string, mc string) (*githubAsset, string) {
	for _, flavor := range flavors {
		prefix := "arclight-" + flavor + "-" + strings.ToLower(mc) + "-"
		asset := release.asset(func(name string) bool {
			lower := strings.ToLower(name)
			return strings.HasPrefix(lower, prefix) && strings.HasSuffix(lower, ".jar")
		})
		if asset != nil {
			return asset, flavor
		}
	}
	return nil, ""
}

// Installs the newest Arclight release for a version
func (p *Provisioner) installArclight(ctx context.Context, server *v1.Server) (*Result, error) {
	mc := server.McVersion
	flavors := arclightFlavors
	if inferred := arclightFlavorFor(server); inferred != "" {
		p.progress(server, "installed mods target %s, selecting that Arclight flavor", inferred)
		flavors = []string{inferred}
	}

	var preview *githubAsset
	previewFlavor := ""
	for page := 1; page <= githubMaxPages; page++ {
		releases, err := p.githubReleases(ctx, arclightRepo, page)
		if err != nil {
			return nil, fmt.Errorf("failed to list Arclight releases: %w", err)
		}
		for i := range releases {
			if releases[i].Draft {
				continue
			}
			asset, flavor := arclightAsset(&releases[i], flavors, mc)
			if asset == nil {
				continue
			}
			if !releases[i].Prerelease {
				return p.installArclightAsset(ctx, server, asset, flavor)
			}
			// Keep newest prerelease in case no stable build exists
			if preview == nil {
				preview, previewFlavor = asset, flavor
			}
		}
		if len(releases) < githubPageSize {
			break
		}
	}
	if preview != nil {
		p.progress(server, "Arclight has only prerelease builds for MC %s, using the newest", mc)
		return p.installArclightAsset(ctx, server, preview, previewFlavor)
	}
	return nil, noBuildf("Arclight has no %s release for MC %s", strings.Join(flavors, " or "), mc)
}

// Downloads one Arclight jar and records its flavor
func (p *Provisioner) installArclightAsset(ctx context.Context, server *v1.Server, asset *githubAsset, flavor string) (*Result, error) {
	stem := strings.TrimSuffix(asset.Name, filepath.Ext(asset.Name))
	prefix := "arclight-" + flavor + "-" + server.McVersion + "-"
	build := stem
	if len(stem) > len(prefix) && strings.EqualFold(stem[:len(prefix)], prefix) {
		build = stem[len(prefix):]
	}
	p.progress(server, "resolved Arclight %s %s for MC %s", flavor, build, server.McVersion)
	return p.installServerJar(ctx, server, v1.ModLoader_MOD_LOADER_ARCLIGHT, asset.serverJar(), flavor+"-"+build)
}

// Installs the CatServer release built for a version
func (p *Provisioner) installCatServer(ctx context.Context, server *v1.Server) (*Result, error) {
	mc := server.McVersion
	releases, err := p.githubReleases(ctx, catServerRepo, 1)
	if err != nil {
		return nil, fmt.Errorf("failed to list CatServer releases: %w", err)
	}

	versioned := "catserver-" + strings.ToLower(mc) + "-"
	for i := range releases {
		if releases[i].Draft {
			continue
		}
		asset := releases[i].asset(func(name string) bool {
			lower := strings.ToLower(name)
			if !strings.HasSuffix(lower, ".jar") {
				return false
			}
			return strings.HasPrefix(lower, versioned) ||
				(mc == catServerUniversalMC && strings.HasSuffix(lower, "-universal.jar"))
		})
		if asset == nil {
			continue
		}
		p.progress(server, "resolved CatServer %s for MC %s", releases[i].Tag, mc)
		return p.installServerJar(ctx, server, v1.ModLoader_MOD_LOADER_CATSERVER, asset.serverJar(), releases[i].Tag)
	}
	return nil, noBuildf("CatServer has no release for MC %s", mc)
}

// Installs the newest Magma launcher jar for a version
func (p *Provisioner) installMagma(ctx context.Context, server *v1.Server) (*Result, error) {
	mc := server.McVersion

	var listing struct {
		Versions []struct {
			Version     string `json:"version"`
			LauncherURL string `json:"launcherUrl"`
			Stable      bool   `json:"isStable"`
		} `json:"versions"`
	}
	if err := p.getJSON(ctx, magmaAPIURL(), &listing); err != nil {
		return nil, fmt.Errorf("failed to list Magma versions: %w", err)
	}

	// Magma numbers builds like NeoForge does
	prefix := neoforgePrefix(mc)
	version, launcherURL, stable := "", "", false
	for _, candidate := range listing.Versions {
		if candidate.LauncherURL == "" || !strings.HasPrefix(candidate.Version, prefix) {
			continue
		}
		newer := version == "" || minecraft.CompareGameVersions(candidate.Version, version) > 0
		if (candidate.Stable && !stable) || (candidate.Stable == stable && newer) {
			version, launcherURL, stable = candidate.Version, candidate.LauncherURL, candidate.Stable
		}
	}
	if version == "" {
		return nil, noBuildf("Magma has no builds for MC %s", mc)
	}

	parsed, err := url.Parse(launcherURL)
	if err != nil {
		return nil, fmt.Errorf("Magma lists an unusable download for %s: %w", version, err)
	}
	sum, _ := p.fetchChecksumSidecar(ctx, launcherURL, "sha256")
	p.progress(server, "resolved Magma %s for MC %s", version, mc)
	jar := serverJar{name: path.Base(parsed.Path), url: launcherURL, sum: sum}
	return p.installServerJar(ctx, server, v1.ModLoader_MOD_LOADER_MAGMA, jar, version)
}

// Installs the newest Magma Maintained release for a version
func (p *Provisioner) installMagmaMaintained(ctx context.Context, server *v1.Server) (*Result, error) {
	mc := server.McVersion
	repo := magmaMaintainedOrg + "/MagmaMaintained-" + url.PathEscape(mc)

	release, err := p.githubLatestRelease(ctx, repo)
	if err != nil {
		if isNotFound(err) {
			return nil, noBuildf("Magma Maintained has no builds for MC %s", mc)
		}
		return nil, fmt.Errorf("failed to resolve the Magma Maintained release for MC %s: %w", mc, err)
	}
	asset := release.asset(func(name string) bool {
		return strings.HasSuffix(strings.ToLower(name), "-server.jar")
	})
	if asset == nil {
		return nil, fmt.Errorf("Magma Maintained release %s ships no server jar", release.Tag)
	}
	p.progress(server, "resolved Magma Maintained %s for MC %s", release.Tag, mc)
	return p.installServerJar(ctx, server, v1.ModLoader_MOD_LOADER_MAGMA_MAINTAINED, asset.serverJar(), release.Tag)
}

// Installs the Ketting launcher pinned to a version
func (p *Provisioner) installKetting(ctx context.Context, server *v1.Server) (*Result, error) {
	mc := server.McVersion
	kettingVersion, err := p.resolveKettingVersion(ctx, mc)
	if err != nil {
		return nil, err
	}

	release, err := p.githubLatestRelease(ctx, kettingLauncherRepo)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve the Ketting launcher release: %w", err)
	}
	asset := release.asset(func(name string) bool {
		lower := strings.ToLower(name)
		return strings.HasPrefix(lower, "kettinglauncher-") && strings.HasSuffix(lower, ".jar") &&
			!strings.HasSuffix(lower, "-sources.jar")
	})
	if asset == nil {
		return nil, fmt.Errorf("Ketting launcher release %s ships no launcher jar", release.Tag)
	}

	p.progress(server, "resolved Ketting %s for MC %s (launcher %s)", kettingVersion, mc, release.Tag)
	name, err := p.fetchServerJar(ctx, server, v1.ModLoader_MOD_LOADER_KETTING, asset.serverJar())
	if err != nil {
		return nil, err
	}
	// Launcher reads the wanted Minecraft version from this file
	if err := pkgfiles.WriteFileUnder(server.DataPath, "mcversion.txt", []byte(mc), 0644); err != nil {
		return nil, fmt.Errorf("failed to pin the Ketting Minecraft version: %w", err)
	}
	return p.finishLaunch(server, jarLaunch(name), v1.ModLoader_MOD_LOADER_KETTING, kettingVersion, mc)
}

// Finds the newest Ketting build published for a version
func (p *Provisioner) resolveKettingVersion(ctx context.Context, mc string) (string, error) {
	body, err := p.getText(ctx, kettingMavenURL()+"/maven-metadata.xml")
	if err != nil {
		return "", fmt.Errorf("failed to list Ketting builds: %w", err)
	}
	versions := mavenVersions(body)
	for i := len(versions) - 1; i >= 0; i-- {
		if build, ok := strings.CutPrefix(versions[i], mc+"-"); ok {
			return build, nil
		}
	}
	return "", noBuildf("Ketting has no builds for MC %s", mc)
}

// Installs the stable Crucible release with its libraries
func (p *Provisioner) installCrucible(ctx context.Context, server *v1.Server) (*Result, error) {
	mc := server.McVersion
	release, err := p.githubLatestRelease(ctx, crucibleRepo)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve the Crucible release: %w", err)
	}

	versioned := "crucible-" + strings.ToLower(mc) + "-"
	jar := release.asset(func(name string) bool {
		lower := strings.ToLower(name)
		return strings.HasPrefix(lower, versioned) && strings.HasSuffix(lower, ".jar")
	})
	if jar == nil {
		return nil, noBuildf("Crucible %s has no build for MC %s", release.Tag, mc)
	}
	p.progress(server, "resolved Crucible %s for MC %s", release.Tag, mc)

	libraries := release.asset(func(name string) bool { return strings.EqualFold(name, "libraries.zip") })
	if libraries != nil {
		if err := p.installCrucibleLibraries(ctx, server, libraries); err != nil {
			return nil, err
		}
	}
	return p.installServerJar(ctx, server, v1.ModLoader_MOD_LOADER_CRUCIBLE, jar.serverJar(), release.Tag)
}

// Unpacks the Crucible library bundle beside the server jar
func (p *Provisioner) installCrucibleLibraries(ctx context.Context, server *v1.Server, asset *githubAsset) error {
	archive := joinData(server.DataPath, filepath.Join(".discopanel", "installers", "crucible-libraries.zip"))
	p.progress(server, "downloading Crucible libraries...")
	if err := p.download(ctx, asset.URL, archive, asset.checksum(), nil, p.reporter(server, "crucible libraries")); err != nil {
		return err
	}
	defer os.Remove(archive)

	reader, err := zip.OpenReader(archive)
	if err != nil {
		return fmt.Errorf("failed to open the Crucible libraries archive: %w", err)
	}
	defer reader.Close()

	// Bundles either wrap a libraries folder or hold its contents
	dest := joinData(server.DataPath, "libraries")
	if zipHasPrefix(&reader.Reader, "libraries/") {
		dest = server.DataPath
	}
	p.progress(server, "extracting Crucible libraries...")
	if err := p.extractZipPrefix(reader, "", dest, false, nil, nil); err != nil {
		return fmt.Errorf("failed to extract the Crucible libraries: %w", err)
	}
	return nil
}
