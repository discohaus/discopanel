package family

import (
	"bytes"
	"encoding/json"
	"fmt"

	"github.com/discohaus/discopanel/pkg/mcproto"
	"github.com/discohaus/discopanel/pkg/mcproto/packet"
)

// Vanilla overworld vertical bounds
const (
	modernMinY     = -64
	modernSections = 24
)

// Light sections include one extra above and below world
const modernLightSections = modernSections + 2

// Bits per heightmap entry for 384-block world height
const modernHeightBits = 9

// First protocol storing sign text as raw NBT strings
const modernSNBTFloor = 770

// Encodes chunk packets for all chunks in the grid
func bakeModern(grid *Grid, protocol int32) ([][]byte, error) {
	ids := ModernIDsFor(protocol)
	if ids == nil {
		return nil, fmt.Errorf("no modern ids for protocol %d", protocol)
	}

	cx1, cz1, cx2, cz2 := grid.ChunkRange()
	cx1, cz1, cx2, cz2 = cx1-1, cz1-1, cx2+1, cz2+1

	var frames [][]byte
	for cx := cx1; cx <= cx2; cx++ {
		for cz := cz1; cz <= cz2; cz++ {
			if ids.BiomeIntArray {
				chunk, light, err := bakeLegacyChunk(grid, protocol, ids, cx, cz)
				if err != nil {
					return nil, err
				}
				frames = append(frames, chunk, light)
				continue
			}
			frame, err := bakeModernChunk(grid, protocol, ids, cx, cz)
			if err != nil {
				return nil, err
			}
			frames = append(frames, frame)
		}
	}
	return frames, nil
}

// Encodes a 1.18+ chunk packet with light and entities
func bakeModernChunk(grid *Grid, protocol int32, ids *ModernIDs, cx, cz int) ([]byte, error) {
	var body bytes.Buffer
	mcproto.WriteVarInt(&body, mcproto.VarInt(ids.ChunkData))
	packet.WriteNum(&body, int32(cx))
	packet.WriteNum(&body, int32(cz))

	heights := columnHeights(grid, cx, cz)
	if err := writeHeightmaps(&body, ids, heights); err != nil {
		return nil, err
	}

	var sections bytes.Buffer
	for s := range modernSections {
		if err := writeModernSection(&sections, grid, protocol, ids, cx, cz, modernMinY+s*16); err != nil {
			return nil, err
		}
	}
	mcproto.WriteVarInt(&body, mcproto.VarInt(sections.Len()))
	body.Write(sections.Bytes())

	signs := chunkSigns(grid, cx, cz)
	beacons := chunkBeacons(grid, cx, cz)
	mcproto.WriteVarInt(&body, mcproto.VarInt(len(signs)+len(beacons)))
	for _, sg := range signs {
		body.WriteByte(byte((sg.X&15)<<4 | sg.Z&15))
		packet.WriteNum(&body, int16(sg.Y))
		mcproto.WriteVarInt(&body, mcproto.VarInt(ids.SignEntity))
		if err := writeEraNBT(&body, ids, signTextNBT(sg.Lines, ids)); err != nil {
			return nil, err
		}
	}
	for _, pos := range beacons {
		body.WriteByte(byte((pos[0]&15)<<4 | pos[2]&15))
		packet.WriteNum(&body, int16(pos[1]))
		mcproto.WriteVarInt(&body, mcproto.VarInt(ids.BeaconEntity))
		if err := writeEraNBT(&body, ids, packet.NBTCompound{}); err != nil {
			return nil, err
		}
	}

	if ids.TrustEdges {
		packet.WriteBool(&body, true)
	}
	writeModernLight(&body, ids)
	return body.Bytes(), nil
}

// Pre-1.18 256-block world layout constants
const (
	legacyYOffset       = 64
	legacySections      = 16
	legacyLightSections = legacySections + 2
	legacyLightMask     = uint64(1)<<legacyLightSections - 1
)

// Encodes separate chunk and light packets for pre-1.18
func bakeLegacyChunk(grid *Grid, protocol int32, ids *ModernIDs, cx, cz int) ([]byte, []byte, error) {
	var body bytes.Buffer
	mcproto.WriteVarInt(&body, mcproto.VarInt(ids.ChunkData))
	packet.WriteNum(&body, int32(cx))
	packet.WriteNum(&body, int32(cz))

	if ids.VarIntMask {
		packet.WriteBool(&body, true)
		mcproto.WriteVarInt(&body, 0xffff)
	} else {
		mcproto.WriteVarInt(&body, 1)
		packet.WriteNum(&body, uint64(0xffff))
	}

	heights := columnHeights(grid, cx, cz)
	if err := writeHeightmaps(&body, ids, heights); err != nil {
		return nil, nil, err
	}

	// Fill all 1024 biome cells with plains
	mcproto.WriteVarInt(&body, 1024)
	for range 1024 {
		mcproto.WriteVarInt(&body, 0)
	}

	var sections bytes.Buffer
	for s := range legacySections {
		if err := writeLegacySection(&sections, grid, protocol, cx, cz, s*16-legacyYOffset); err != nil {
			return nil, nil, err
		}
	}
	mcproto.WriteVarInt(&body, mcproto.VarInt(sections.Len()))
	body.Write(sections.Bytes())

	signs := chunkSigns(grid, cx, cz)
	beacons := chunkBeacons(grid, cx, cz)
	mcproto.WriteVarInt(&body, mcproto.VarInt(len(signs)+len(beacons)))
	for _, sg := range signs {
		entity := signEntityNBT(sg.X, sg.Y+legacyYOffset, sg.Z, sg.Lines, ids)
		if err := packet.WriteNBT(&body, "", entity); err != nil {
			return nil, nil, err
		}
	}
	for _, pos := range beacons {
		entity := packet.NBTCompound{
			{Name: "x", Tag: packet.NBTInt(int32(pos[0]))},
			{Name: "y", Tag: packet.NBTInt(int32(pos[1] + legacyYOffset))},
			{Name: "z", Tag: packet.NBTInt(int32(pos[2]))},
			{Name: "id", Tag: packet.NBTString("minecraft:beacon")},
		}
		if err := packet.WriteNBT(&body, "", entity); err != nil {
			return nil, nil, err
		}
	}

	var light bytes.Buffer
	mcproto.WriteVarInt(&light, mcproto.VarInt(ids.UpdateLight))
	mcproto.WriteVarInt(&light, mcproto.VarInt(cx))
	mcproto.WriteVarInt(&light, mcproto.VarInt(cz))
	packet.WriteBool(&light, true)
	if ids.VarIntMask {
		mcproto.WriteVarInt(&light, mcproto.VarInt(legacyLightMask))
		mcproto.WriteVarInt(&light, 0)
		mcproto.WriteVarInt(&light, 0)
		mcproto.WriteVarInt(&light, mcproto.VarInt(legacyLightMask))
	} else {
		writeBitset(&light, ids, legacyLightMask)
		writeBitset(&light, ids, 0)
		writeBitset(&light, ids, 0)
		writeBitset(&light, ids, legacyLightMask)
	}
	bright := bytes.Repeat([]byte{0xff}, 2048)
	if !ids.VarIntMask {
		mcproto.WriteVarInt(&light, legacyLightSections)
	}
	for range legacyLightSections {
		mcproto.WriteVarInt(&light, 2048)
		light.Write(bright)
	}
	if !ids.VarIntMask {
		mcproto.WriteVarInt(&light, 0)
	}

	return body.Bytes(), light.Bytes(), nil
}

// Encodes a pre-1.18 block-only chunk section
func writeLegacySection(w *bytes.Buffer, grid *Grid, protocol int32, cx, cz, yBase int) error {
	var states [4096]int32
	var palette []int32
	index := map[int32]int{}
	count := int16(0)

	for ly := range 16 {
		for lz := range 16 {
			for lx := range 16 {
				name := grid.BlockAt(cx*16+lx, yBase+ly, cz*16+lz)
				state := int32(0)
				if name != "" {
					id, ok := ModernStateID(protocol, name)
					if !ok {
						return fmt.Errorf("block %q not in modern palette", name)
					}
					state = id
					count++
				}
				states[ly*256+lz*16+lx] = state
				if _, seen := index[state]; !seen {
					index[state] = len(palette)
					palette = append(palette, state)
				}
			}
		}
	}

	packet.WriteNum(w, count)

	if len(palette) == 1 {
		w.WriteByte(0)
		mcproto.WriteVarInt(w, mcproto.VarInt(palette[0]))
		mcproto.WriteVarInt(w, 0)
		return nil
	}
	bits := packet.BitsFor(len(palette), 4)
	if bits > 8 {
		return fmt.Errorf("section palette too big at %d entries", len(palette))
	}
	w.WriteByte(byte(bits))
	mcproto.WriteVarInt(w, mcproto.VarInt(len(palette)))
	for _, id := range palette {
		mcproto.WriteVarInt(w, mcproto.VarInt(id))
	}
	values := make([]uint32, len(states))
	for i, s := range states {
		values[i] = uint32(index[s])
	}
	longs := packet.PackPadded(values, bits)
	mcproto.WriteVarInt(w, mcproto.VarInt(len(longs)))
	for _, l := range longs {
		packet.WriteNum(w, l)
	}
	return nil
}

// Computes highest block heights for one chunk column
func columnHeights(grid *Grid, cx, cz int) [256]uint32 {
	var heights [256]uint32
	min, max := grid.Bounds()
	for lz := range 16 {
		for lx := range 16 {
			x, z := cx*16+lx, cz*16+lz
			for y := max[1]; y >= min[1]; y-- {
				if grid.BlockAt(x, y, z) != "" {
					heights[lz*16+lx] = uint32(y + 1 - modernMinY)
					break
				}
			}
		}
	}
	return heights
}

// Writes chunk heightmaps in version-appropriate wire format
func writeHeightmaps(w *bytes.Buffer, ids *ModernIDs, heights [256]uint32) error {
	longs := packet.PackPadded(heights[:], modernHeightBits)

	if ids.VarIntHeightmaps {
		// Write world surface and motion blocking heightmaps
		mcproto.WriteVarInt(w, 2)
		for _, kind := range []int32{1, 4} {
			mcproto.WriteVarInt(w, mcproto.VarInt(kind))
			mcproto.WriteVarInt(w, mcproto.VarInt(len(longs)))
			for _, l := range longs {
				packet.WriteNum(w, l)
			}
		}
		return nil
	}

	arr := make(packet.NBTLongArray, len(longs))
	for i, l := range longs {
		arr[i] = int64(l)
	}
	root := packet.NBTCompound{
		{Name: "MOTION_BLOCKING", Tag: arr},
		{Name: "WORLD_SURFACE", Tag: arr},
	}
	return writeEraNBT(w, ids, root)
}

// Writes named or network NBT based on protocol version
func writeEraNBT(w *bytes.Buffer, ids *ModernIDs, tag packet.Tag) error {
	if ids.NamedNBT {
		return packet.WriteNBT(w, "", tag)
	}
	return packet.WriteNetworkNBT(w, tag)
}

// Encodes a 1.18+ chunk section with blocks and biomes
func writeModernSection(w *bytes.Buffer, grid *Grid, protocol int32, ids *ModernIDs, cx, cz, yBase int) error {
	var states [4096]int32
	var palette []int32
	index := map[int32]int{}
	count := int16(0)

	for ly := range 16 {
		for lz := range 16 {
			for lx := range 16 {
				name := grid.BlockAt(cx*16+lx, yBase+ly, cz*16+lz)
				state := int32(0)
				if name != "" {
					id, ok := ModernStateID(protocol, name)
					if !ok {
						return fmt.Errorf("block %q not in modern palette", name)
					}
					state = id
					count++
				}
				states[ly*256+lz*16+lx] = state
				if _, seen := index[state]; !seen {
					index[state] = len(palette)
					palette = append(palette, state)
				}
			}
		}
	}

	packet.WriteNum(w, count)
	// Write zero fluid count for 1.21.5+ sections
	if ids.FluidCounts {
		packet.WriteNum(w, int16(0))
	}

	if len(palette) == 1 {
		w.WriteByte(0)
		mcproto.WriteVarInt(w, mcproto.VarInt(palette[0]))
		if !ids.UnprefixedSections {
			mcproto.WriteVarInt(w, 0)
		}
	} else {
		bits := packet.BitsFor(len(palette), 4)
		if bits > 8 {
			return fmt.Errorf("section palette too big at %d entries", len(palette))
		}
		w.WriteByte(byte(bits))
		mcproto.WriteVarInt(w, mcproto.VarInt(len(palette)))
		for _, id := range palette {
			mcproto.WriteVarInt(w, mcproto.VarInt(id))
		}
		values := make([]uint32, len(states))
		for i, s := range states {
			values[i] = uint32(index[s])
		}
		longs := packet.PackPadded(values, bits)
		if !ids.UnprefixedSections {
			mcproto.WriteVarInt(w, mcproto.VarInt(len(longs)))
		}
		for _, l := range longs {
			packet.WriteNum(w, l)
		}
	}

	// Encode single-valued plains biome palette
	w.WriteByte(0)
	mcproto.WriteVarInt(w, mcproto.VarInt(plainsBiomeID(protocol)))
	if !ids.UnprefixedSections {
		mcproto.WriteVarInt(w, 0)
	}
	return nil
}

// Returns signs located within the given chunk
func chunkSigns(grid *Grid, cx, cz int) []Sign {
	var out []Sign
	for _, s := range grid.Signs {
		if s.X>>4 == cx && s.Z>>4 == cz {
			out = append(out, s)
		}
	}
	return out
}

// Returns beacon coordinates inside the given chunk
func chunkBeacons(grid *Grid, cx, cz int) [][3]int {
	var out [][3]int
	for pos, name := range grid.Blocks() {
		if pos[0]>>4 != cx || pos[2]>>4 != cz {
			continue
		}
		if base, _ := SplitState(name); base == "beacon" {
			out = append(out, pos)
		}
	}
	return out
}

// Glowing text color for hub signs
const signInk = "yellow"

// Builds waxed sign block entity NBT
func signTextNBT(lines [4]string, ids *ModernIDs) packet.Tag {
	if ids.SignTextRows {
		out := packet.NBTCompound{
			{Name: "Color", Tag: packet.NBTString(signInk)},
			{Name: "GlowingText", Tag: packet.NBTByte(1)},
		}
		for i, line := range lines {
			raw, _ := json.Marshal(map[string]string{"text": line})
			out = append(out, packet.NBTField{
				Name: "Text" + itoa(int32(i+1)),
				Tag:  packet.NBTString(string(raw)),
			})
		}
		return out
	}
	return packet.NBTCompound{
		{Name: "is_waxed", Tag: packet.NBTByte(1)},
		{Name: "front_text", Tag: signFace(lines, ids, true)},
		{Name: "back_text", Tag: signFace([4]string{}, ids, false)},
	}
}

// Builds sign block entity NBT with inline coordinates
func signEntityNBT(x, y, z int, lines [4]string, ids *ModernIDs) packet.NBTCompound {
	entity := packet.NBTCompound{
		{Name: "x", Tag: packet.NBTInt(int32(x))},
		{Name: "y", Tag: packet.NBTInt(int32(y))},
		{Name: "z", Tag: packet.NBTInt(int32(z))},
		{Name: "id", Tag: packet.NBTString("minecraft:sign")},
	}
	return append(entity, signTextNBT(lines, ids).(packet.NBTCompound)...)
}

// Builds NBT for one face of a sign
func signFace(lines [4]string, ids *ModernIDs, glow bool) packet.Tag {
	messages := packet.NBTList{}
	for _, line := range lines {
		text := line
		if !ids.VarIntHeightmaps {
			// Pre-1.21.5 signs store lines as JSON strings
			raw, _ := json.Marshal(line)
			text = string(raw)
		}
		messages.Elem = append(messages.Elem, packet.NBTString(text))
	}
	ink, lit := "black", packet.NBTByte(0)
	if glow {
		ink, lit = signInk, packet.NBTByte(1)
	}
	return packet.NBTCompound{
		{Name: "has_glowing_text", Tag: lit},
		{Name: "color", Tag: packet.NBTString(ink)},
		{Name: "messages", Tag: messages},
	}
}

// Writes full-brightness sky light arrays for all sections
func writeModernLight(w *bytes.Buffer, ids *ModernIDs) {
	full := uint64(1)<<modernLightSections - 1
	writeBitset(w, ids, full)
	writeBitset(w, ids, 0)
	writeBitset(w, ids, 0)
	writeBitset(w, ids, full)

	bright := bytes.Repeat([]byte{0xff}, 2048)
	mcproto.WriteVarInt(w, modernLightSections)
	for range modernLightSections {
		mcproto.WriteVarInt(w, 2048)
		w.Write(bright)
	}
	mcproto.WriteVarInt(w, 0)
}

// Writes a light bitmask as longs or bytes
func writeBitset(w *bytes.Buffer, ids *ModernIDs, bits uint64) {
	if bits == 0 {
		mcproto.WriteVarInt(w, 0)
		return
	}
	if !ids.ByteMasks {
		mcproto.WriteVarInt(w, 1)
		packet.WriteNum(w, bits)
		return
	}
	var raw []byte
	for v := bits; v != 0; v >>= 8 {
		raw = append(raw, byte(v))
	}
	mcproto.WriteVarInt(w, mcproto.VarInt(len(raw)))
	w.Write(raw)
}
