// Limbo and standalone server installers with their config quirks
package provisioner

import (
	"archive/zip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"slices"
	"strconv"
	"strings"

	storage "github.com/discohaus/discopanel/internal/db"
	pkgfiles "github.com/discohaus/discopanel/pkg/files"
	"github.com/discohaus/discopanel/pkg/hub"
	"github.com/discohaus/discopanel/pkg/minecraft"
	v1 "github.com/discohaus/discopanel/pkg/proto/discopanel/v1"
	"github.com/discohaus/discopanel/pkg/runtimespec"
)

// GitHub repositories publishing standalone server releases
const (
	nanoLimboRepo = "BoomEaro/NanoLimbo"
	glowstoneRepo = "GlowstoneMC/Glowstone"
)

// Jenkins job publishing Limbo builds
const limboJob = "Limbo"

// Only Minecraft version Glowstone releases implement
const glowstoneMCVersion = "1.12.2"

// Lowest Java release current NanoLimbo builds run on
const nanoLimboMinJava = 21

// Loader config files the panel keeps on the game port
const (
	nanoLimboSettingsFile = "settings.yml"
	glowstoneConfigFile   = "config/glowstone.yml"
)

// Schematic Limbo generates when the world has none
const limboDefaultSchematic = "spawn.schem"

// Largest loader config file read into memory
const maxLoaderConfigBytes = 1 << 20

// Limbo CI base URL
func limboCIURL() string { return hub.LimboCI() }

// Installs the newest Limbo CI build for a version
func (p *Provisioner) installLimbo(ctx context.Context, server *v1.Server) (*Result, error) {
	mc := server.McVersion
	builds, err := p.jenkinsBuilds(ctx, limboCIURL(), limboJob)
	if err != nil {
		return nil, fmt.Errorf("failed to list Limbo builds: %w", err)
	}

	// Artifact names end with the Minecraft version they implement
	suffix := "-" + strings.ToLower(mc) + ".jar"
	build, artifact := pickJenkinsArtifact(builds, func(name string) bool {
		lower := strings.ToLower(name)
		return strings.HasPrefix(lower, "limbo-") && strings.HasSuffix(lower, suffix)
	})
	if artifact == nil {
		return nil, noBuildf("Limbo has no builds for MC %s", mc)
	}

	p.progress(server, "resolved Limbo build %d for MC %s", build.Number, mc)
	jar := serverJar{
		name: artifact.FileName,
		url:  jenkinsArtifactURL(limboCIURL(), limboJob, build.Number, artifact.RelativePath),
	}
	return p.installServerJar(ctx, server, v1.ModLoader_MOD_LOADER_LIMBO, jar, strconv.Itoa(build.Number))
}

// Installs the newest NanoLimbo release
func (p *Provisioner) installNanoLimbo(ctx context.Context, server *v1.Server) (*Result, error) {
	loader := v1.ModLoader_MOD_LOADER_NANO_LIMBO
	release, err := p.githubLatestRelease(ctx, nanoLimboRepo)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve the NanoLimbo release: %w", err)
	}
	asset := release.asset(func(name string) bool {
		lower := strings.ToLower(name)
		return strings.HasPrefix(lower, "nanolimbo") && strings.HasSuffix(lower, ".jar") &&
			!strings.HasSuffix(lower, "-sources.jar")
	})
	if asset == nil {
		return nil, fmt.Errorf("NanoLimbo release %s ships no server jar", release.Tag)
	}

	p.progress(server, "resolved NanoLimbo %s", release.Tag)
	name, err := p.fetchServerJar(ctx, server, loader, asset.serverJar())
	if err != nil {
		return nil, err
	}
	// NanoLimbo serves every client version on one modern JVM
	return p.finishLaunchJava(server, jarLaunch(name), loader, release.Tag, server.McVersion, nanoLimboMinJava)
}

// Installs the newest Glowstone release
func (p *Provisioner) installGlowstone(ctx context.Context, server *v1.Server) (*Result, error) {
	if server.McVersion != glowstoneMCVersion {
		return nil, noBuildf("Glowstone only implements MC %s, set the server to that version", glowstoneMCVersion)
	}
	release, err := p.githubLatestRelease(ctx, glowstoneRepo)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve the Glowstone release: %w", err)
	}
	asset := release.asset(func(name string) bool {
		lower := strings.ToLower(name)
		return strings.HasPrefix(lower, "glowstone") && strings.HasSuffix(lower, ".jar")
	})
	if asset == nil {
		return nil, fmt.Errorf("Glowstone release %s ships no server jar", release.Tag)
	}
	p.progress(server, "resolved Glowstone %s", release.Tag)
	return p.installServerJar(ctx, server, v1.ModLoader_MOD_LOADER_GLOWSTONE, asset.serverJar(), release.Tag)
}

// Syncs config files of loaders that ignore server.properties
func (p *Provisioner) writeLoaderConfig(server *v1.Server) error {
	port := storage.InContainerPort(server)
	switch server.ModLoader {
	case v1.ModLoader_MOD_LOADER_NANO_LIMBO:
		return syncNanoLimboSettings(server.DataPath, port)
	case v1.ModLoader_MOD_LOADER_GLOWSTONE:
		return syncGlowstoneConfig(server.DataPath, port)
	}
	return nil
}

// Keeps NanoLimbo bound to the container game port
func syncNanoLimboSettings(dataPath string, port int) error {
	current, err := readDataFile(dataPath, nanoLimboSettingsFile)
	seeded := errors.Is(err, fs.ErrNotExist)
	if seeded {
		// Seed from the defaults bundled inside the server jar
		current, err = launchJarFile(dataPath, nanoLimboSettingsFile)
		// Custom launches without bundled defaults write their own
		if err != nil {
			return nil
		}
	}
	if err != nil {
		return fmt.Errorf("failed to read NanoLimbo %s: %w", nanoLimboSettingsFile, err)
	}
	updated := setYAMLBlockValue(current, "bind", "ip", `"0.0.0.0"`)
	updated = setYAMLBlockValue(updated, "bind", "port", strconv.Itoa(port))
	if !seeded && updated == current {
		return nil
	}
	return pkgfiles.WriteFileUnder(dataPath, nanoLimboSettingsFile, []byte(updated), 0644)
}

// Keeps an existing Glowstone config on the container game port
func syncGlowstoneConfig(dataPath string, port int) error {
	current, err := readDataFile(dataPath, glowstoneConfigFile)
	// First boot imports the port from server.properties itself
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("failed to read Glowstone %s: %w", glowstoneConfigFile, err)
	}
	updated := setYAMLBlockValue(current, "server", "port", strconv.Itoa(port))
	if updated == current {
		return nil
	}
	return pkgfiles.WriteFileUnder(dataPath, glowstoneConfigFile, []byte(updated), 0644)
}

// Reads a small text file from inside the data directory
func readDataFile(dataPath, rel string) (string, error) {
	file, info, err := pkgfiles.OpenFileUnder(dataPath, rel)
	if err != nil {
		return "", err
	}
	defer file.Close()
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("%s is not a regular file", rel)
	}
	data, err := io.ReadAll(io.LimitReader(file, maxLoaderConfigBytes))
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// Reads a default config file bundled in the launch jar
func launchJarFile(dataPath, name string) (string, error) {
	spec, err := runtimespec.ReadLaunchSpec(dataPath)
	if err != nil {
		return "", err
	}
	if spec.Kind != v1.LaunchKind_LAUNCH_KIND_JAR || spec.Jar == "" {
		return "", fmt.Errorf("server does not launch from a jar")
	}
	reader, err := zip.OpenReader(joinData(dataPath, spec.Jar))
	if err != nil {
		return "", err
	}
	defer reader.Close()
	for _, entry := range reader.File {
		if entry.Name != name {
			continue
		}
		data, err := readZipFileLimit(entry, maxLoaderConfigBytes)
		if err != nil {
			return "", err
		}
		return string(data), nil
	}
	return "", fmt.Errorf("%s bundles no %s", spec.Jar, name)
}

// Sets one key inside a top-level YAML block
func setYAMLBlockValue(content, block, key, value string) string {
	entry := key + ": " + value
	lines := strings.Split(content, "\n")
	start := slices.IndexFunc(lines, func(line string) bool {
		return strings.TrimRight(line, " \t\r") == block+":"
	})
	if start < 0 {
		body := strings.TrimRight(content, "\n")
		if body != "" {
			body += "\n"
		}
		return body + block + ":\n  " + entry + "\n"
	}

	indent := ""
	for i := start + 1; i < len(lines); i++ {
		body := strings.TrimLeft(lines[i], " \t")
		if strings.TrimSpace(body) == "" || strings.HasPrefix(body, "#") {
			continue
		}
		lead := lines[i][:len(lines[i])-len(body)]
		// Unindented content ends the block
		if lead == "" {
			break
		}
		if indent == "" {
			indent = lead
		}
		if lead == indent && strings.HasPrefix(body, key+":") {
			lines[i] = indent + entry
			return strings.Join(lines, "\n")
		}
	}
	if indent == "" {
		indent = "  "
	}
	return strings.Join(slices.Insert(lines, start+1, indent+entry), "\n")
}

// Rewrites shared server.properties values into Limbo formats
func adaptLimboProperties(props minecraft.PropertiesFile, dataPath string) {
	existing, err := minecraft.LoadPropertiesFile(dataPath)
	if err != nil {
		existing = minecraft.PropertiesFile{}
	}

	level := props["level-name"]
	if level == "" {
		level = existing["level-name"]
	}
	props["level-name"] = limboLevelName(level)

	// Limbo parses these values as JSON text components
	for _, key := range []string{"motd", "resource-pack-prompt"} {
		value, managed := props[key]
		if !managed {
			// Leave components Limbo or the admin already wrote
			value = existing[key]
			if strings.HasPrefix(value, "{") || strings.HasPrefix(value, "[") || strings.HasPrefix(value, `"`) {
				continue
			}
		}
		if value != "" {
			props[key] = limboComponent(value)
		}
	}
}

// Pairs a Limbo world key with its schematic file
func limboLevelName(level string) string {
	name, schematic, _ := strings.Cut(level, ";")
	var key strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(name)) {
		// World keys only allow lowercase resource characters
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || strings.ContainsRune("._-/", r) {
			key.WriteRune(r)
		} else {
			key.WriteRune('_')
		}
	}
	if key.Len() == 0 {
		key.WriteString("world")
	}
	if schematic = strings.TrimSpace(schematic); schematic == "" {
		schematic = limboDefaultSchematic
	}
	return key.String() + ";" + schematic
}

// Converts plain text into the JSON component Limbo parses
func limboComponent(text string) string {
	component := strings.TrimSpace(text)
	if !(strings.HasPrefix(component, "{") || strings.HasPrefix(component, "[")) || !json.Valid([]byte(component)) {
		encoded, err := json.Marshal(map[string]string{"text": text})
		if err != nil {
			return ""
		}
		component = string(encoded)
	}
	// Java properties files treat backslashes as escapes
	return strings.ReplaceAll(component, `\`, `\\`)
}
