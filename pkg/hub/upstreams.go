package hub

import (
	"net/url"
	"slices"
)

// Cached external service origin and optional index prefix
type Upstream struct {
	Name   string
	Origin string
	Prefix string
	// Serves a single niche loader, skipped by health probes
	Optional bool
}

// Known upstream service origins and index proxy prefixes
var Upstreams = []Upstream{
	{Name: "modrinth", Origin: "https://api.modrinth.com", Prefix: "/modrinth"},
	{Name: "curseforge", Origin: "https://api.curseforge.com", Prefix: "/curseforge"},
	{Name: "curseforge-cdn", Origin: "https://edge.forgecdn.net", Prefix: "/curseforge-cdn"},
	{Name: "mojang-meta", Origin: "https://piston-meta.mojang.com", Prefix: "/mojang/meta"},
	{Name: "mojang-data", Origin: "https://piston-data.mojang.com", Prefix: "/mojang/data"},
	{Name: "mojang-launcher", Origin: "https://launcher.mojang.com", Prefix: "/mojang/launcher"},
	{Name: "mojang-api", Origin: "https://api.mojang.com"},
	{Name: "fabric", Origin: "https://meta.fabricmc.net", Prefix: "/fabric"},
	{Name: "quilt", Origin: "https://meta.quiltmc.org", Prefix: "/quilt"},
	{Name: "quilt-maven", Origin: "https://maven.quiltmc.org", Prefix: "/quilt-maven"},
	{Name: "paper", Origin: "https://fill.papermc.io", Prefix: "/paper"},
	{Name: "paper-data", Origin: "https://fill-data.papermc.io", Prefix: "/paper-data"},
	{Name: "purpur", Origin: "https://api.purpurmc.org", Prefix: "/purpur"},
	{Name: "forge-files", Origin: "https://files.minecraftforge.net", Prefix: "/forge/files"},
	{Name: "forge-maven", Origin: "https://maven.minecraftforge.net", Prefix: "/forge/maven"},
	{Name: "neoforge", Origin: "https://maven.neoforged.net", Prefix: "/neoforge"},
	{Name: "ftb", Origin: "https://api.feed-the-beast.com", Prefix: "/ftb"},
	{Name: "getbukkit", Origin: "https://getbukkit.org", Optional: true},
	{Name: "pufferfish-ci", Origin: "https://ci.pufferfish.host", Optional: true},
	{Name: "mohist", Origin: "https://api.mohistmc.com", Optional: true},
	{Name: "magma", Origin: "https://magmafoundation.org", Optional: true},
	{Name: "ketting", Origin: "https://reposilite.c0d3m4513r.com", Optional: true},
	{Name: "sponge", Origin: "https://dl-api.spongepowered.org", Optional: true},
	{Name: "limbo-ci", Origin: "https://ci.loohpjames.com", Optional: true},
	{Name: "github-api", Origin: "https://api.github.com", Optional: true},
}

// Finds an upstream by name or panics if unknown
func upstream(name string) Upstream {
	for _, u := range Upstreams {
		if u.Name == name {
			return u
		}
	}
	panic("hub: unknown upstream " + name)
}

// Returns the base URL for a named upstream
func Base(name string) string {
	u := upstream(name)
	st := current.Load()
	if !st.indexOn || u.Prefix == "" {
		return u.Origin
	}
	return st.index.String() + u.Prefix
}

func Modrinth() string       { return Base("modrinth") }
func CurseForge() string     { return Base("curseforge") }
func CurseForgeCDN() string  { return Base("curseforge-cdn") }
func MojangMeta() string     { return Base("mojang-meta") }
func MojangData() string     { return Base("mojang-data") }
func MojangLauncher() string { return Base("mojang-launcher") }
func MojangAPI() string      { return Base("mojang-api") }
func Fabric() string         { return Base("fabric") }
func Quilt() string          { return Base("quilt") }
func QuiltMaven() string     { return Base("quilt-maven") }
func Paper() string          { return Base("paper") }
func PaperData() string      { return Base("paper-data") }
func Purpur() string         { return Base("purpur") }
func ForgeFiles() string     { return Base("forge-files") }
func ForgeMaven() string     { return Base("forge-maven") }
func NeoForge() string       { return Base("neoforge") }
func FTB() string            { return Base("ftb") }
func GetBukkit() string      { return Base("getbukkit") }
func PufferfishCI() string   { return Base("pufferfish-ci") }
func Mohist() string         { return Base("mohist") }
func Magma() string          { return Base("magma") }
func Ketting() string        { return Base("ketting") }
func Sponge() string         { return Base("sponge") }
func LimboCI() string        { return Base("limbo-ci") }
func GitHubAPI() string      { return Base("github-api") }

// Returns sorted distinct hostnames every install must reach
func UpstreamHosts() []string {
	st := current.Load()
	hosts := make([]string, 0, len(Upstreams)+1)
	if st.indexOn {
		hosts = append(hosts, st.index.Host)
	}
	for _, u := range Upstreams {
		if u.Optional || (st.indexOn && u.Prefix != "") {
			continue
		}
		parsed, err := url.Parse(u.Origin)
		if err != nil {
			panic("hub: bad upstream origin " + u.Origin)
		}
		hosts = append(hosts, parsed.Host)
	}
	slices.Sort(hosts)
	return slices.Compact(hosts)
}
