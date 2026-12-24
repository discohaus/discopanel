// Embeds protocol wire tables generated from official server jars
package mcdata

import (
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"sort"
	"strings"
)

//go:embed data
var files embed.FS

// Synced registry entries in vanilla wire order
type Registry struct {
	Name    string   `json:"name"`
	Entries []string `json:"entries"`
}

// Registry tag with member IDs in wire order
type Tag struct {
	Name string  `json:"name"`
	IDs  []int32 `json:"ids"`
}

// Tags for a single registry in wire order
type TagRegistry struct {
	Name string `json:"name"`
	Tags []Tag  `json:"tags"`
}

// Wire protocol data for one protocol version
type Protocol struct {
	Protocol         int32                                  `json:"protocol"`
	Versions         []string                               `json:"versions"`
	Packets          map[string]map[string]map[string]int32 `json:"packets"`
	EntityTypes      map[string]int32                       `json:"entity_types"`
	BlockEntityTypes map[string]int32                       `json:"block_entity_types"`
	BlockStates      map[string]int32                       `json:"block_states"`
	FeatureFlags     []string                               `json:"feature_flags"`
	Registries       []Registry                             `json:"registries"`
	Tags             []TagRegistry                          `json:"tags"`
}

var (
	byProtocol = map[int32]*Protocol{}
	byVersion  = map[string]int32{}
	ordered    []*Protocol
)

// Load embedded protocol data at package init
func init() {
	entries, err := fs.ReadDir(files, "data")
	if err != nil {
		panic(fmt.Sprintf("mcdata: %v", err))
	}
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		raw, err := files.ReadFile("data/" + e.Name())
		if err != nil {
			panic(fmt.Sprintf("mcdata: %v", err))
		}
		p, err := Parse(raw)
		if err != nil {
			panic(fmt.Sprintf("mcdata: %s: %v", e.Name(), err))
		}
		register(p)
	}
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].Protocol < ordered[j].Protocol })
}

// Decodes and validates a protocol JSON file
func Parse(raw []byte) (*Protocol, error) {
	var p Protocol
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, err
	}
	if p.Protocol <= 0 {
		return nil, fmt.Errorf("protocol number missing")
	}
	if len(p.Versions) == 0 {
		return nil, fmt.Errorf("protocol %d names no versions", p.Protocol)
	}
	if len(p.Packets) != 0 {
		for _, state := range []string{"login", "configuration", "play"} {
			for _, dir := range []string{"clientbound", "serverbound"} {
				if len(p.Packets[state][dir]) == 0 {
					return nil, fmt.Errorf("protocol %d lacks %s/%s packets", p.Protocol, state, dir)
				}
			}
		}
	}
	if len(p.Registries) == 0 {
		return nil, fmt.Errorf("protocol %d lacks synced registries", p.Protocol)
	}
	return &p, nil
}

func register(p *Protocol) {
	byProtocol[p.Protocol] = p
	for _, v := range p.Versions {
		byVersion[v] = p.Protocol
	}
	ordered = append(ordered, p)
}

// Returns all embedded protocols sorted oldest first
func All() []*Protocol {
	return ordered
}

// Returns protocol data or nil if not embedded
func Lookup(protocol int32) *Protocol {
	return byProtocol[protocol]
}

// Returns the highest embedded protocol number
func Newest() int32 {
	if len(ordered) == 0 {
		return 0
	}
	return ordered[len(ordered)-1].Protocol
}

// Returns the lowest embedded protocol number
func Oldest() int32 {
	if len(ordered) == 0 {
		return 0
	}
	return ordered[0].Protocol
}

// Returns the protocol number for a release version
func ProtocolForVersion(version string) (int32, bool) {
	p, ok := byVersion[strings.TrimSpace(version)]
	return p, ok
}

// Reports whether protocol includes generated packet IDs
func (p *Protocol) HasPackets() bool {
	return len(p.Packets) != 0
}

// Looks up a packet ID by state and name
func (p *Protocol) PacketID(state, direction, name string) (int32, bool) {
	id, ok := p.Packets[state][direction][qualify(name)]
	return id, ok
}

// Looks up a block state ID by block string
func (p *Protocol) StateID(block string) (int32, bool) {
	id, ok := p.BlockStates[block]
	return id, ok
}

// Looks up an entry ID within a synced registry
func (p *Protocol) EntryID(registry, entry string) (int32, bool) {
	registry, entry = qualify(registry), qualify(entry)
	for _, reg := range p.Registries {
		if reg.Name != registry {
			continue
		}
		for i, name := range reg.Entries {
			if name == entry {
				return int32(i), true
			}
		}
	}
	return 0, false
}

// Prepends minecraft namespace to unqualified names
func qualify(name string) string {
	if strings.Contains(name, ":") {
		return name
	}
	return "minecraft:" + name
}
