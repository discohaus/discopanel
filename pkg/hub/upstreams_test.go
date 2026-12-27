package hub

import "testing"

// Expected upstream origin-to-prefix rewrites published by discohaus-index
var indexRewrites = map[string]string{
	"https://api.modrinth.com":         "/modrinth",
	"https://api.curseforge.com":       "/curseforge",
	"https://edge.forgecdn.net":        "/curseforge-cdn",
	"https://piston-meta.mojang.com":   "/mojang/meta",
	"https://piston-data.mojang.com":   "/mojang/data",
	"https://launcher.mojang.com":      "/mojang/launcher",
	"https://meta.fabricmc.net":        "/fabric",
	"https://meta.quiltmc.org":         "/quilt",
	"https://maven.quiltmc.org":        "/quilt-maven",
	"https://fill.papermc.io":          "/paper",
	"https://fill-data.papermc.io":     "/paper-data",
	"https://api.purpurmc.org":         "/purpur",
	"https://files.minecraftforge.net": "/forge/files",
	"https://maven.minecraftforge.net": "/forge/maven",
	"https://maven.neoforged.net":      "/neoforge",
	"https://api.feed-the-beast.com":   "/ftb",
}

func TestUpstreamTableMatchesIndexRewrites(t *testing.T) {
	fronted := 0
	for _, u := range Upstreams {
		if u.Prefix == "" {
			if _, ok := indexRewrites[u.Origin]; ok {
				t.Errorf("%s is routed direct but the index fronts %s", u.Name, u.Origin)
			}
			continue
		}
		fronted++
		prefix, ok := indexRewrites[u.Origin]
		if !ok {
			t.Errorf("%s origin %s is not fronted by the index", u.Name, u.Origin)
			continue
		}
		if prefix != u.Prefix {
			t.Errorf("%s prefix = %s, index uses %s", u.Name, u.Prefix, prefix)
		}
	}
	if fronted != len(indexRewrites) {
		t.Fatalf("table fronts %d upstreams through the index, the index fronts %d", fronted, len(indexRewrites))
	}
}

func TestUpstreamHostsSkipsOptionalLoaders(t *testing.T) {
	required := map[string]bool{}
	for _, host := range UpstreamHosts() {
		required[host] = true
	}
	if !required["piston-meta.mojang.com"] {
		t.Fatalf("core upstream missing from required hosts: %v", UpstreamHosts())
	}
	for _, u := range Upstreams {
		if !u.Optional {
			continue
		}
		if u.Prefix != "" {
			t.Errorf("%s is optional yet fronted by the index", u.Name)
		}
		if Base(u.Name) != u.Origin {
			t.Errorf("%s must always be requested directly, got %s", u.Name, Base(u.Name))
		}
	}
	for _, host := range []string{"getbukkit.org", "ci.loohpjames.com", "api.mohistmc.com"} {
		if required[host] {
			t.Errorf("niche loader host %s must not gate health probes", host)
		}
	}
}
