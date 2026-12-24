package family

import (
	"bytes"
	"testing"

	"github.com/discohaus/discopanel/pkg/mcproto/mcdata"
)

func TestModernCodecRegistered(t *testing.T) {
	for p := int32(ModernFloor); p < dataFloor; p++ {
		if Lookup(p) == nil {
			t.Fatalf("protocol %d has no codec", p)
		}
	}
	if len(mcdata.All()) == 0 {
		t.Fatal("no generated tables embedded")
	}
	for _, p := range mcdata.All() {
		if err := ValidateData(p); err != nil {
			t.Fatalf("protocol %d: %v", p.Protocol, err)
		}
		if Lookup(p.Protocol) == nil {
			t.Fatalf("protocol %d has no codec", p.Protocol)
		}
	}
	if Lookup(ModernFloor-1) != nil || Lookup(NewestProtocol()+1) != nil {
		t.Fatal("codec leaked outside its range")
	}
	if NewestProtocol() < 777 {
		t.Fatalf("newest protocol %d, expected at least 777", NewestProtocol())
	}
}

func TestGeneratedEraFacts(t *testing.T) {
	cases := map[int32]struct {
		joinGame, transfer, player, beacon, cfgTags int32
		pathed, varIntPrev, byteMasks               bool
	}{
		766: {joinGame: 0x2b, transfer: 0x73, player: 128, beacon: 14, cfgTags: 0x0d},
		776: {joinGame: 0x31, transfer: 0x81, player: 156, beacon: 15, cfgTags: 0x0d},
		777: {joinGame: 0x32, transfer: 0x84, player: 159, beacon: 15, cfgTags: 0x0e, pathed: true, varIntPrev: true, byteMasks: true},
	}
	for proto, want := range cases {
		ids := ModernIDsFor(proto)
		if ids == nil {
			t.Fatalf("protocol %d has no ids", proto)
		}
		if ids.JoinGame != want.joinGame || ids.Transfer != want.transfer || ids.CfgUpdateTags != want.cfgTags {
			t.Fatalf("protocol %d ids join %#x transfer %#x tags %#x", proto, ids.JoinGame, ids.Transfer, ids.CfgUpdateTags)
		}
		if ids.PlayerTypeID != want.player || ids.BeaconEntity != want.beacon || ids.SignEntity != 7 {
			t.Fatalf("protocol %d player %d beacon %d sign %d", proto, ids.PlayerTypeID, ids.BeaconEntity, ids.SignEntity)
		}
		if ids.PathedPosSync != want.pathed || ids.VarIntPrevMode != want.varIntPrev || ids.ByteMasks != want.byteMasks {
			t.Fatalf("protocol %d layout flags pathed %v prev %v masks %v", proto, ids.PathedPosSync, ids.VarIntPrevMode, ids.ByteMasks)
		}
	}
	if id, ok := ModernStateID(776, "minecraft:beacon"); !ok || id != 9980 {
		t.Fatalf("776 beacon state %d %v", id, ok)
	}
	if id, ok := ModernStateID(776, "end_rod"); !ok || id != 14640 {
		t.Fatalf("776 upward end rod state %d %v", id, ok)
	}
	if id, ok := ModernStateID(777, "nether_portal[axis=z]"); !ok || id != 8688 {
		t.Fatalf("777 portal state %d %v", id, ok)
	}

	var masks bytes.Buffer
	writeBitset(&masks, ModernIDsFor(777), uint64(1)<<modernLightSections-1)
	if got := masks.Bytes(); !bytes.Equal(got, []byte{4, 0xff, 0xff, 0xff, 0x03}) {
		t.Fatalf("777 light mask bytes % x", got)
	}
	masks.Reset()
	writeBitset(&masks, ModernIDsFor(776), uint64(1)<<modernLightSections-1)
	if got := masks.Bytes(); !bytes.Equal(got, []byte{1, 0, 0, 0, 0, 0x03, 0xff, 0xff, 0xff}) {
		t.Fatalf("776 light mask bytes % x", got)
	}
}

func TestBakeModernChunks(t *testing.T) {
	grid := &Grid{
		SpawnX: 8.5, SpawnY: -59, SpawnZ: 8.5, MinY: -64,
		Fills: []Fill{
			{X1: 0, Y1: -60, Z1: 0, X2: 18, Y2: -60, Z2: 18, Block: "minecraft:polished_diorite"},
			{X1: 3, Y1: -58, Z1: 3, X2: 3, Y2: -58, Z2: 3, Block: "warped_wall_sign[facing=north]"},
			{X1: 6, Y1: -59, Z1: 6, X2: 6, Y2: -59, Z2: 6, Block: "beacon"},
			{X1: 8, Y1: -59, Z1: 8, X2: 8, Y2: -59, Z2: 8, Block: "amethyst_cluster"},
		},
		Signs: []Sign{{X: 3, Y: -58, Z: 3, Facing: "north", Wall: true, Lines: [4]string{"Hub", "", "", ""}}},
	}
	grid.Rasterize()

	for _, protocol := range []int32{754, 755, 757, 764, 766, 770, 775, 777} {
		ids := ModernIDsFor(protocol)
		frames, err := bakeModern(grid, protocol)
		if err != nil {
			t.Fatalf("bake %d failed: %v", protocol, err)
		}
		want := 16
		if ids.BiomeIntArray {
			want = 32
		}
		if len(frames) != want {
			t.Fatalf("bake %d made %d frames, want %d", protocol, len(frames), want)
		}
	}

	// Verify empty section wire size across section formats
	for protocol, want := range map[int32]int{769: 8, 772: 6, 776: 8} {
		var w bytes.Buffer
		if err := writeModernSection(&w, grid, protocol, ModernIDsFor(protocol), 100, 100, 0); err != nil {
			t.Fatalf("section write %d failed: %v", protocol, err)
		}
		if w.Len() != want {
			t.Fatalf("protocol %d empty section = %d bytes, want %d", protocol, w.Len(), want)
		}
	}

	bad := &Grid{Fills: []Fill{{Block: "command_block"}}}
	bad.Rasterize()
	if _, err := bakeModern(bad, 766); err == nil {
		t.Fatal("unknown block must fail chunk bake")
	}
}
