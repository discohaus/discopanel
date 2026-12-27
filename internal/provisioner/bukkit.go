// Spigot family installers served by third party build hosts
package provisioner

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/discohaus/discopanel/pkg/hub"
	v1 "github.com/discohaus/discopanel/pkg/proto/discopanel/v1"
	"github.com/discohaus/discopanel/pkg/protometa"
)

// Build host base URLs for Spigot family servers
func getBukkitURL() string    { return hub.GetBukkit() }
func pufferfishCIURL() string { return hub.PufferfishCI() }

// Installs Spigot or CraftBukkit from the getbukkit mirror
func (p *Provisioner) installGetBukkit(ctx context.Context, server *v1.Server, flavor string, loader v1.ModLoader) (*Result, error) {
	mc := server.McVersion
	label := protometa.Label(loader)

	var jars map[string][]struct {
		Version     string `json:"version"`
		FileName    string `json:"fileName"`
		SHA256      string `json:"sha256"`
		DownloadURL string `json:"downloadUrl"`
	}
	if err := p.getJSON(ctx, getBukkitURL()+"/api/jars", &jars); err != nil {
		return nil, fmt.Errorf("failed to list %s builds on getbukkit: %w", label, err)
	}

	for _, jar := range jars[flavor] {
		if jar.Version != mc {
			continue
		}
		downloadURL, err := resolveRef(getBukkitURL(), jar.DownloadURL)
		if err != nil {
			return nil, fmt.Errorf("getbukkit lists an unusable download for %s %s: %w", label, mc, err)
		}
		var sum *checksum
		if jar.SHA256 != "" {
			sum = &checksum{algo: "sha256", value: jar.SHA256}
		}
		p.progress(server, "resolved %s for MC %s on getbukkit", label, mc)
		return p.installServerJar(ctx, server, loader, serverJar{name: jar.FileName, url: downloadURL, sum: sum}, "")
	}
	return nil, noBuildf("getbukkit has no %s build for MC %s", label, mc)
}

// Installs the newest Pufferfish CI build for a version
func (p *Provisioner) installPufferfish(ctx context.Context, server *v1.Server) (*Result, error) {
	mc := server.McVersion
	job := "Pufferfish-" + minorLine(mc)

	builds, err := p.jenkinsBuilds(ctx, pufferfishCIURL(), job)
	if err != nil {
		if isNotFound(err) {
			return nil, noBuildf("Pufferfish has no builds for MC %s", mc)
		}
		return nil, fmt.Errorf("failed to list Pufferfish builds: %w", err)
	}

	// Artifact names embed the exact Minecraft version built
	build, artifact := pickJenkinsArtifact(builds, func(name string) bool {
		lower := strings.ToLower(name)
		return strings.HasPrefix(lower, "pufferfish-") && strings.HasSuffix(lower, ".jar") &&
			strings.Contains(lower, "-"+strings.ToLower(mc)+"-")
	})
	if artifact == nil {
		return nil, noBuildf("Pufferfish has no builds for MC %s", mc)
	}

	p.progress(server, "resolved Pufferfish build %d for MC %s", build.Number, mc)
	jar := serverJar{
		name: artifact.FileName,
		url:  jenkinsArtifactURL(pufferfishCIURL(), job, build.Number, artifact.RelativePath),
	}
	return p.installServerJar(ctx, server, v1.ModLoader_MOD_LOADER_PUFFERFISH, jar, strconv.Itoa(build.Number))
}
