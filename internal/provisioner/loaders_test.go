package provisioner

import (
	"archive/zip"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/discohaus/discopanel/pkg/minecraft"
	v1 "github.com/discohaus/discopanel/pkg/proto/discopanel/v1"
	"github.com/discohaus/discopanel/pkg/protometa"
	"github.com/discohaus/discopanel/pkg/runtimespec"
	"google.golang.org/protobuf/proto"
)

func writeTestFile(t *testing.T, dir, rel, content string) {
	t.Helper()
	full := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
}

func writeTestJar(t *testing.T, path string, entries map[string]string) {
	t.Helper()
	out, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	w := zip.NewWriter(out)
	for name, content := range entries {
		f, err := w.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestEveryLoaderHasNativeInstaller(t *testing.T) {
	for _, loader := range protometa.Values[v1.ModLoader]() {
		if loader == v1.ModLoader_MOD_LOADER_UNSPECIFIED {
			continue
		}
		if !HasNativeInstaller(loader) {
			t.Errorf("%s has no native installer", protometa.Name(loader))
		}
	}
}

func TestCustomLaunchSettingsOverrideLoaderInstaller(t *testing.T) {
	p := testProvisioner(t)
	server := &v1.Server{Id: "s1", Name: "s1", DataPath: t.TempDir(), ModLoader: v1.ModLoader_MOD_LOADER_MOHIST, McVersion: "1.20.1"}
	cfg := &v1.ServerProperties{CustomServer: proto.String("mine.jar")}

	// Missing custom jar proves no upstream download was attempted
	_, err := loaderInstallers[server.ModLoader](p, context.Background(), server, cfg, nil, false)
	if err == nil || !strings.Contains(err.Error(), `custom server jar "mine.jar" not found`) {
		t.Fatalf("custom launch settings must win, got %v", err)
	}
}

func TestPickJenkinsArtifactTakesNewestSuccess(t *testing.T) {
	builds := []jenkinsBuild{
		{Number: 9, Result: "FAILURE", Artifacts: []jenkinsArtifact{{FileName: "Limbo-0.7.12-ALPHA-1.21.4.jar"}}},
		{Number: 7, Result: "SUCCESS", Artifacts: []jenkinsArtifact{{FileName: "spawn.schem"}, {FileName: "Limbo-0.7.11-ALPHA-1.21.4.jar", RelativePath: "target/Limbo-0.7.11-ALPHA-1.21.4.jar"}}},
		{Number: 8, Result: "SUCCESS", Artifacts: []jenkinsArtifact{{FileName: "Limbo-0.7.12-ALPHA-1.21.4.jar", RelativePath: "target/Limbo-0.7.12-ALPHA-1.21.4.jar"}}},
		{Number: 6, Result: "SUCCESS", Artifacts: []jenkinsArtifact{{FileName: "Limbo-0.7.10-ALPHA-1.21.1.jar"}}},
	}
	match := func(name string) bool { return strings.HasSuffix(name, "-1.21.4.jar") }
	build, artifact := pickJenkinsArtifact(builds, match)
	if build == nil || build.Number != 8 || artifact.FileName != "Limbo-0.7.12-ALPHA-1.21.4.jar" {
		t.Fatalf("want build 8, got %+v %+v", build, artifact)
	}
	if got := jenkinsArtifactURL("https://ci.example", "Limbo", build.Number, artifact.RelativePath); got != "https://ci.example/job/Limbo/8/artifact/target/Limbo-0.7.12-ALPHA-1.21.4.jar" {
		t.Errorf("artifact url = %s", got)
	}
	if b, _ := pickJenkinsArtifact(builds, func(string) bool { return false }); b != nil {
		t.Errorf("no match must return nil, got %+v", b)
	}
}

func TestArclightAssetHonorsFlavorOrder(t *testing.T) {
	release := &githubRelease{Assets: []githubAsset{
		{Name: "arclight-fabric-1.21.1-1.0.1-8ec9529.jar"},
		{Name: "arclight-forge-1.21.1-1.0.1-8ec9529.jar"},
		{Name: "arclight-neoforge-1.21.1-1.0.1-8ec9529.jar"},
		{Name: "arclight-forge-1.21.11-1.0.0.jar"},
	}}
	if asset, flavor := arclightAsset(release, arclightFlavors, "1.21.1"); asset == nil || flavor != "neoforge" {
		t.Fatalf("default flavor should be neoforge, got %q", flavor)
	}
	if asset, flavor := arclightAsset(release, []string{"fabric"}, "1.21.1"); asset == nil || flavor != "fabric" || !strings.HasPrefix(asset.Name, "arclight-fabric-1.21.1-") {
		t.Fatalf("pinned flavor ignored, got %q", flavor)
	}
	// Longer versions sharing a prefix must not match
	if asset, _ := arclightAsset(release, []string{"neoforge", "fabric"}, "1.21.11"); asset != nil {
		t.Fatalf("1.21.11 has no neoforge or fabric build here, got %s", asset.Name)
	}
	if asset, _ := arclightAsset(release, arclightFlavors, "1.21"); asset != nil {
		t.Fatalf("1.21 must not match 1.21.1 assets, got %s", asset.Name)
	}
}

func TestGithubAssetChecksum(t *testing.T) {
	asset := githubAsset{Name: "a.jar", Digest: "sha256:ABCDEF"}
	if sum := asset.checksum(); sum == nil || sum.algo != "sha256" || sum.value != "ABCDEF" {
		t.Fatalf("digest not parsed: %+v", sum)
	}
	if sum := (&githubAsset{Name: "a.jar"}).checksum(); sum != nil {
		t.Fatalf("missing digest must yield no checksum, got %+v", sum)
	}
}

func TestReleaseHelpers(t *testing.T) {
	for in, want := range map[string]string{"1.21.10": "1.21", "1.21": "1.21", "26.4.1": "26.4", "26": "26"} {
		if got := minorLine(in); got != want {
			t.Errorf("minorLine(%q) = %q, want %q", in, got, want)
		}
	}
	if got, err := resolveRef("https://getbukkit.org", "/spigot/spigot-1.21.4.jar"); err != nil || got != "https://getbukkit.org/spigot/spigot-1.21.4.jar" {
		t.Errorf("relative ref = %q %v", got, err)
	}
	if got, err := resolveRef("https://getbukkit.org", "https://cdn.getbukkit.org/a.jar"); err != nil || got != "https://cdn.getbukkit.org/a.jar" {
		t.Errorf("absolute ref = %q %v", got, err)
	}
	if got := spongeForgeTarget("52.1.5"); got != "52.1.5" {
		t.Errorf("modern forge tag = %q", got)
	}
	if got := spongeForgeTarget("2838"); got != "" {
		t.Errorf("legacy forge build number must fall back to recommended, got %q", got)
	}
}

func TestDropSupersededJarOnlyRemovesOwnPreviousBuild(t *testing.T) {
	p := testProvisioner(t)
	dataPath := t.TempDir()
	server := &v1.Server{Id: "s1", Name: "s1", DataPath: dataPath}
	writeTestFile(t, dataPath, "mohist-1.20.1-900-server.jar", "old")
	writeTestFile(t, dataPath, "plugins/keep.jar", "plugin")
	spec := &v1.LaunchSpec{Kind: v1.LaunchKind_LAUNCH_KIND_JAR, Jar: "mohist-1.20.1-900-server.jar", Loader: v1.ModLoader_MOD_LOADER_MOHIST}
	if err := runtimespec.WriteLaunchSpec(dataPath, spec); err != nil {
		t.Fatal(err)
	}

	// Another loader's jar is never touched
	p.dropSupersededJar(server, v1.ModLoader_MOD_LOADER_ARCLIGHT, "arclight-forge-1.20.1-1.0.6.jar")
	if !fileExists(filepath.Join(dataPath, "mohist-1.20.1-900-server.jar")) {
		t.Fatal("jar of a different loader was removed")
	}
	p.dropSupersededJar(server, v1.ModLoader_MOD_LOADER_MOHIST, "mohist-1.20.1-900-server.jar")
	if !fileExists(filepath.Join(dataPath, "mohist-1.20.1-900-server.jar")) {
		t.Fatal("current jar was removed")
	}
	p.dropSupersededJar(server, v1.ModLoader_MOD_LOADER_MOHIST, "mohist-1.20.1-1060-server.jar")
	if fileExists(filepath.Join(dataPath, "mohist-1.20.1-900-server.jar")) {
		t.Fatal("superseded jar was kept")
	}
	if !fileExists(filepath.Join(dataPath, "plugins", "keep.jar")) {
		t.Fatal("unrelated jar was removed")
	}
}

func TestSetYAMLBlockValue(t *testing.T) {
	settings := "# NanoLimbo\nbind:\n  ip: \"localhost\"\n  port: 65535\n\nmaxPlayers: 100\nping:\n  port: 1\n"
	got := setYAMLBlockValue(settings, "bind", "port", "25565")
	got = setYAMLBlockValue(got, "bind", "ip", `"0.0.0.0"`)
	want := "# NanoLimbo\nbind:\n  ip: \"0.0.0.0\"\n  port: 25565\n\nmaxPlayers: 100\nping:\n  port: 1\n"
	if got != want {
		t.Fatalf("bind block rewrite:\n%s\nwant:\n%s", got, want)
	}

	// Missing keys join the block and missing blocks are appended
	if got := setYAMLBlockValue("server:\n    ip: ''\nworld:\n    name: w\n", "server", "port", "25570"); got != "server:\n    port: 25570\n    ip: ''\nworld:\n    name: w\n" {
		t.Errorf("missing key insert:\n%s", got)
	}
	if got := setYAMLBlockValue("maxPlayers: 100\n", "bind", "port", "25565"); got != "maxPlayers: 100\nbind:\n  port: 25565\n" {
		t.Errorf("missing block append:\n%s", got)
	}
	// Nested and commented lookalikes stay untouched
	nested := "bind:\n  # port: 1\n  extra:\n    port: 2\n  port: 3\n"
	if got := setYAMLBlockValue(nested, "bind", "port", "9"); got != "bind:\n  # port: 1\n  extra:\n    port: 2\n  port: 9\n" {
		t.Errorf("nested lookalike rewrite:\n%s", got)
	}
}

func TestSyncNanoLimboSettingsSeedsFromJarAndTracksPort(t *testing.T) {
	dataPath := t.TempDir()
	defaults := "bind:\n  ip: \"localhost\"\n  port: 65535\nmaxPlayers: 100\n"
	writeTestJar(t, filepath.Join(dataPath, "NanoLimbo.jar"), map[string]string{"settings.yml": defaults})
	spec := &v1.LaunchSpec{Kind: v1.LaunchKind_LAUNCH_KIND_JAR, Jar: "NanoLimbo.jar", Loader: v1.ModLoader_MOD_LOADER_NANO_LIMBO}
	if err := runtimespec.WriteLaunchSpec(dataPath, spec); err != nil {
		t.Fatal(err)
	}

	if err := syncNanoLimboSettings(dataPath, 25565); err != nil {
		t.Fatalf("seed failed %v", err)
	}
	got, _ := os.ReadFile(filepath.Join(dataPath, "settings.yml"))
	if string(got) != "bind:\n  ip: \"0.0.0.0\"\n  port: 25565\nmaxPlayers: 100\n" {
		t.Fatalf("seeded settings:\n%s", got)
	}

	// Admin edits survive while the port follows the panel
	writeTestFile(t, dataPath, "settings.yml", "bind:\n  ip: \"0.0.0.0\"\n  port: 25565\nmaxPlayers: 7\n")
	if err := syncNanoLimboSettings(dataPath, 25570); err != nil {
		t.Fatalf("resync failed %v", err)
	}
	got, _ = os.ReadFile(filepath.Join(dataPath, "settings.yml"))
	if string(got) != "bind:\n  ip: \"0.0.0.0\"\n  port: 25570\nmaxPlayers: 7\n" {
		t.Fatalf("resynced settings:\n%s", got)
	}
}

func TestSyncGlowstoneConfigLeavesFirstBootAlone(t *testing.T) {
	dataPath := t.TempDir()
	if err := syncGlowstoneConfig(dataPath, 25565); err != nil {
		t.Fatalf("missing config must be fine, got %v", err)
	}
	if fileExists(filepath.Join(dataPath, "config", "glowstone.yml")) {
		t.Fatal("config was created before Glowstone's own first boot")
	}
	writeTestFile(t, dataPath, "config/glowstone.yml", "server:\n  ip: ''\n  port: 25565\n  name: Glowstone Server\n")
	if err := syncGlowstoneConfig(dataPath, 25570); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(filepath.Join(dataPath, "config", "glowstone.yml"))
	if string(got) != "server:\n  ip: ''\n  port: 25570\n  name: Glowstone Server\n" {
		t.Fatalf("glowstone config:\n%s", got)
	}
}

func TestLimboPropertyFormats(t *testing.T) {
	for in, want := range map[string]string{
		"":                  "world;spawn.schem",
		"world":             "world;spawn.schem",
		"My World":          "my_world;spawn.schem",
		"lobby;hub.schem":   "lobby;hub.schem",
		"world;spawn.schem": "world;spawn.schem",
	} {
		if got := limboLevelName(in); got != want {
			t.Errorf("limboLevelName(%q) = %q, want %q", in, got, want)
		}
	}
	if got := limboComponent("A Minecraft Server"); got != `{"text":"A Minecraft Server"}` {
		t.Errorf("plain motd = %s", got)
	}
	if got := limboComponent(`{"text":"hi","color":"yellow"}`); got != `{"text":"hi","color":"yellow"}` {
		t.Errorf("json motd changed = %s", got)
	}
	// Quotes survive the Java properties reader as escaped JSON
	if got := limboComponent(`say "hi"`); got != `{"text":"say \\"hi\\""}` {
		t.Errorf("quoted motd = %s", got)
	}
}

func TestWriteServerPropertiesAdaptsLimbo(t *testing.T) {
	p := testProvisioner(t)
	dataPath := t.TempDir()
	server := &v1.Server{Id: "s1", Name: "s1", DataPath: dataPath, ModLoader: v1.ModLoader_MOD_LOADER_LIMBO, McVersion: "1.21.4", Port: 25570}
	cfg := &v1.ServerProperties{Motd: proto.String("Lobby"), Level: proto.String("World")}
	if err := p.writeServerProperties(server, cfg, server.McVersion); err != nil {
		t.Fatal(err)
	}
	props, err := minecraft.LoadPropertiesFile(dataPath)
	if err != nil {
		t.Fatal(err)
	}
	if props["level-name"] != "world;spawn.schem" {
		t.Errorf("level-name = %q", props["level-name"])
	}
	if props["motd"] != `{"text":"Lobby"}` {
		t.Errorf("motd = %q", props["motd"])
	}
	if props["server-port"] != "25570" {
		t.Errorf("server-port = %q", props["server-port"])
	}

	// Vanilla style leftovers from another loader are repaired
	other := t.TempDir()
	writeTestFile(t, other, "server.properties", "level-name=world\nmotd=Old Server\n")
	server.DataPath = other
	if err := p.writeServerProperties(server, &v1.ServerProperties{}, server.McVersion); err != nil {
		t.Fatal(err)
	}
	props, _ = minecraft.LoadPropertiesFile(other)
	if props["level-name"] != "world;spawn.schem" || props["motd"] != `{"text":"Old Server"}` {
		t.Errorf("leftover values not adapted: %q %q", props["level-name"], props["motd"])
	}

	// Other loaders keep plain values
	plain := t.TempDir()
	server.DataPath, server.ModLoader = plain, v1.ModLoader_MOD_LOADER_PAPER
	if err := p.writeServerProperties(server, cfg, server.McVersion); err != nil {
		t.Fatal(err)
	}
	props, _ = minecraft.LoadPropertiesFile(plain)
	if props["level-name"] != "World" || props["motd"] != "Lobby" {
		t.Errorf("non-limbo values changed: %q %q", props["level-name"], props["motd"])
	}
}

func TestFTBDataDirRef(t *testing.T) {
	dataPath := t.TempDir()
	if _, _, ok := ftbDataDirRef(dataPath); ok {
		t.Fatal("empty data dir must not reference a pack")
	}

	writeTestFile(t, dataPath, ".manifest.json", `{"id":119,"versionId":12252,"name":"FTB Presents Direwolf20 1.20"}`)
	if pack, version, ok := ftbDataDirRef(dataPath); !ok || pack != 119 || version != 12252 {
		t.Fatalf("installer manifest ref = %d %d %v", pack, version, ok)
	}

	writeTestFile(t, dataPath, ".ftb-installed", "119=12300\n")
	if pack, version, ok := ftbDataDirRef(dataPath); !ok || pack != 119 || version != 12300 {
		t.Fatalf("legacy marker ref = %d %d %v", pack, version, ok)
	}

	// An uploaded installer script is the newest intent
	writeTestFile(t, dataPath, "install.sh", "#!/bin/sh\n# FTB server installer\npack_id=126\nversion_id=100001\n")
	if pack, version, ok := ftbDataDirRef(dataPath); !ok || pack != 126 || version != 100001 {
		t.Fatalf("installer script ref = %d %d %v", pack, version, ok)
	}
}

func TestAdoptableKeepsNoBuildErrorWithoutServerFiles(t *testing.T) {
	p := testProvisioner(t)
	cases := map[v1.ModLoader]string{
		v1.ModLoader_MOD_LOADER_GLOWSTONE: "Glowstone only implements MC 1.12.2",
		v1.ModLoader_MOD_LOADER_FTBA:      "no FTB pack is referenced",
	}
	for loader, want := range cases {
		server := &v1.Server{Id: "s1", Name: "s1", DataPath: t.TempDir(), ModLoader: loader, McVersion: "1.21.1"}
		_, err := loaderInstallers[loader](p, context.Background(), server, &v1.ServerProperties{}, nil, false)
		var missing *noBuildError
		if !errors.As(err, &missing) || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: want a no build error mentioning %q, got %v", protometa.Name(loader), want, err)
		}
	}
}

func TestAdoptableRefusesFilesAfterVersionChange(t *testing.T) {
	p := testProvisioner(t)
	dataPath := t.TempDir()
	writeTestFile(t, dataPath, "glowstone.jar", "jar")
	manifest := &v1.Manifest{Version: 1, Loader: v1.ModLoader_MOD_LOADER_GLOWSTONE, McVersion: "1.12.2"}
	if err := runtimespec.WriteManifest(dataPath, manifest); err != nil {
		t.Fatal(err)
	}

	// A provisioned server moved to an unsupported version must fail
	server := &v1.Server{Id: "s1", Name: "s1", DataPath: dataPath, ModLoader: v1.ModLoader_MOD_LOADER_GLOWSTONE, McVersion: "1.21.1"}
	_, err := loaderInstallers[server.ModLoader](p, context.Background(), server, &v1.ServerProperties{}, nil, false)
	var missing *noBuildError
	if !errors.As(err, &missing) {
		t.Fatalf("version change must surface the no build error, got %v", err)
	}
	if _, err := runtimespec.ReadLaunchSpec(dataPath); err == nil {
		t.Fatal("old jar was adopted for a different Minecraft version")
	}
}

func TestNeoForgeCoordinatesForPinnedVersions(t *testing.T) {
	base, artifact, version := neoforgeCoordinates("1.21.1", "21.1.228")
	if base != neoforgeMavenURL() || artifact != "neoforge" || version != "21.1.228" {
		t.Errorf("modern pin = %s %s %s", base, artifact, version)
	}
	// 1.20.1 builds ship as a Forge fork with prefixed versions
	for _, pin := range []string{"47.1.84", "1.20.1-47.1.84"} {
		base, artifact, version = neoforgeCoordinates("1.20.1", pin)
		if base != neoforgeLegacyURL() || artifact != "forge" || version != "1.20.1-47.1.84" {
			t.Errorf("legacy pin %q = %s %s %s", pin, base, artifact, version)
		}
	}
}
