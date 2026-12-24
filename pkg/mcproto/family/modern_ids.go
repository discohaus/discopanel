package family

import (
	"fmt"
	"sync"

	"github.com/discohaus/discopanel/pkg/mcproto/mcdata"
)

// Packet IDs and wire flags for a protocol version
type ModernIDs struct {
	// Clientbound
	JoinGame         int32
	KeepAliveCB      int32
	ChunkData        int32
	UnloadChunk      int32
	DisconnectCB     int32
	PlayerInfoUpdate int32
	PlayerInfoRemove int32
	AddEntity        int32
	EntityTeleport   int32
	EntityPosSync    int32
	EntityPos        int32
	EntityPosRot     int32
	EntityRot        int32
	EntityHeadLook   int32
	RemoveEntities   int32
	SyncPlayerPos    int32
	SystemChat       int32
	PlayerChat       int32
	SpawnPosition    int32
	Abilities        int32
	TimeUpdate       int32
	BlockUpdate      int32
	Transfer         int32
	GameEvent        int32
	SetCenterChunk   int32
	SetRenderDist    int32
	BlockEntityData  int32

	// Serverbound
	KeepAliveSB     int32
	PlayerPos       int32
	PlayerPosRot    int32
	PlayerRot       int32
	PlayerStatus    int32
	ChatSB          int32
	ClientInfoSB    int32
	PluginMessageSB int32
	TeleportConfirm int32
	ClientCommand   int32

	// Configuration state packet IDs
	CfgFinishCB     int32
	CfgRegistryData int32
	CfgFeatureFlags int32
	CfgKnownPacks   int32
	CfgFinishAckSB  int32
	CfgKnownPacksSB int32
	CfgPluginMsgCB  int32
	CfgPluginMsgSB  int32
	CfgDisconnect   int32
	CfgPingCB       int32
	CfgPongSB       int32
	CfgUpdateTags   int32

	// Protocol-specific registry IDs and wire format flags
	PlayerTypeID int32
	// Beacon block entity type ID
	BeaconEntity int32
	// Sign block entity type ID
	SignEntity int32
	// Legacy spawn player packet ID or -1
	SpawnPlayer int32
	// Uses 1.21.2+ wide player position sync packet
	WideTeleport bool
	// Encodes chunk heightmaps as VarInt arrays
	VarIntHeightmaps bool
	// Omits array length prefixes inside chunk sections
	UnprefixedSections bool
	// Includes fluid block count in chunk sections
	FluidCounts bool
	// Serverbound chat packets include a checksum byte
	ChatChecksum bool
	// Login success includes strict error handling boolean
	StrictFlag bool
	// Entity spawn uses packed low-precision velocity
	LpVelocity bool
	// Spawn position packet includes dimension and pitch
	GlobalRespawn bool
	// Uses world clock format for time updates
	ClockTime bool
	// Uses attribute-based dimension and biome registry format
	AttribRegistries bool
	// Join game packet includes online mode flag
	LoginOnlineFlag bool
	// Login success includes a session UUID
	LoginSessionID bool
	// Sends all configuration registries in one NBT compound
	RegistryCompound bool
	// Join game identifies dimension type by string
	DimTypeString bool
	// Encodes chat and disconnect text as JSON strings
	JSONText bool
	// Skips configuration phase and embeds codec in join
	NoConfigPhase bool
	// Network NBT packets include an empty root name
	NamedNBT bool
	// Player position sync ends with dismount vehicle flag
	SyncDismount bool
	// Uses legacy Text1-Text4 fields for sign NBT
	SignTextRows bool
	// Uses legacy action-based player info packet format
	OldPlayerInfo bool
	// Light data begins with trust edges boolean
	TrustEdges bool
	// Uses pre-1.19 chat packet with sender UUID
	LegacyChatPacket bool
	// System chat ends with VarInt message type ID
	ChatTypeVarInt bool
	// Login success omits profile properties array
	LoginNoProps bool
	// Uses pre-1.18 chunk bitmasks and 1024-int biome arrays
	BiomeIntArray bool
	// Uses VarInt masks for pre-1.17 chunks and light
	VarIntMask bool
	// Spawn position packet omits spawn angle float
	SpawnPosNoAngle bool
	// Join game embeds current dimension NBT inline
	DimensionInline bool
	// Join game omits simulation distance field
	NoSimDistance bool
	// Entity position sync includes interpolation path type
	PathedPosSync bool
	// Encodes previous game mode as an optional VarInt
	VarIntPrevMode bool
	// Encodes light bitsets as VarInt-prefixed byte arrays
	ByteMasks bool
	// Standalone update light packet ID or -1
	UpdateLight int32
}

// Packet IDs for protocol 754 (1.16.5)
var legacy754 = ModernIDs{
	JoinGame: 0x24, KeepAliveCB: 0x1f, ChunkData: 0x20, UnloadChunk: 0x1c,
	DisconnectCB: 0x19, PlayerInfoUpdate: 0x32, PlayerInfoRemove: -1,
	AddEntity: 0x00, SpawnPlayer: 0x04, EntityTeleport: 0x56, EntityPosSync: -1,
	EntityPos: 0x27, EntityPosRot: 0x28, EntityRot: 0x29, EntityHeadLook: 0x3a,
	RemoveEntities: 0x36, SyncPlayerPos: 0x34, SystemChat: 0x0e, PlayerChat: -1,
	SpawnPosition: 0x42, Abilities: 0x30, TimeUpdate: 0x4e, BlockUpdate: 0x0b,
	Transfer: -1, GameEvent: 0x1d, SetCenterChunk: 0x40, SetRenderDist: 0x41,
	BlockEntityData: 0x09, UpdateLight: 0x23,
	KeepAliveSB: 0x10, PlayerPos: 0x12, PlayerPosRot: 0x13, PlayerRot: 0x14,
	PlayerStatus: 0x15, ChatSB: 0x03, ClientInfoSB: 0x05, PluginMessageSB: 0x0b,
	TeleportConfirm: 0x00, ClientCommand: 0x04,
	CfgFinishCB: -1, CfgRegistryData: -1, CfgFeatureFlags: -1,
	CfgKnownPacks: -1, CfgFinishAckSB: -1, CfgKnownPacksSB: -1,
	CfgPluginMsgCB: -1, CfgPluginMsgSB: -1, CfgDisconnect: -1,
	CfgPingCB: -1, CfgPongSB: -1,
	NoConfigPhase: true, NamedNBT: true, JSONText: true, SignTextRows: true,
	OldPlayerInfo: true, TrustEdges: true, LegacyChatPacket: true, LoginNoProps: true,
	BiomeIntArray: true, VarIntMask: true, SpawnPosNoAngle: true,
	DimensionInline: true, NoSimDistance: true,
}

// Packet IDs for protocols 755-756 (1.17-1.17.1)
var legacy755 = ModernIDs{
	JoinGame: 0x26, KeepAliveCB: 0x21, ChunkData: 0x22, UnloadChunk: 0x1d,
	DisconnectCB: 0x1a, PlayerInfoUpdate: 0x36, PlayerInfoRemove: -1,
	AddEntity: 0x00, SpawnPlayer: 0x04, EntityTeleport: 0x61, EntityPosSync: -1,
	EntityPos: 0x29, EntityPosRot: 0x2a, EntityRot: 0x2b, EntityHeadLook: 0x3e,
	RemoveEntities: 0x3a, SyncPlayerPos: 0x38, SystemChat: 0x0f, PlayerChat: -1,
	SpawnPosition: 0x4b, Abilities: 0x32, TimeUpdate: 0x58, BlockUpdate: 0x0c,
	Transfer: -1, GameEvent: 0x1e, SetCenterChunk: 0x49, SetRenderDist: 0x4a,
	BlockEntityData: 0x0a, UpdateLight: 0x25,
	KeepAliveSB: 0x0f, PlayerPos: 0x11, PlayerPosRot: 0x12, PlayerRot: 0x13,
	PlayerStatus: 0x14, ChatSB: 0x03, ClientInfoSB: 0x05, PluginMessageSB: 0x0a,
	TeleportConfirm: 0x00, ClientCommand: 0x04,
	CfgFinishCB: -1, CfgRegistryData: -1, CfgFeatureFlags: -1,
	CfgKnownPacks: -1, CfgFinishAckSB: -1, CfgKnownPacksSB: -1,
	CfgPluginMsgCB: -1, CfgPluginMsgSB: -1, CfgDisconnect: -1,
	CfgPingCB: -1, CfgPongSB: -1,
	NoConfigPhase: true, NamedNBT: true, JSONText: true, SignTextRows: true,
	SyncDismount: true, OldPlayerInfo: true, TrustEdges: true, LegacyChatPacket: true,
	LoginNoProps: true, BiomeIntArray: true, DimensionInline: true, NoSimDistance: true,
}

// Packet IDs for protocols 757-758 (1.18-1.18.2)
var legacy757 = ModernIDs{
	JoinGame: 0x26, KeepAliveCB: 0x21, ChunkData: 0x22, UnloadChunk: 0x1d,
	DisconnectCB: 0x1a, PlayerInfoUpdate: 0x36, PlayerInfoRemove: -1,
	AddEntity: 0x00, SpawnPlayer: 0x04, EntityTeleport: 0x62, EntityPosSync: -1,
	EntityPos: 0x29, EntityPosRot: 0x2a, EntityRot: 0x2b, EntityHeadLook: 0x3e,
	RemoveEntities: 0x3a, SyncPlayerPos: 0x38, SystemChat: 0x0f, PlayerChat: -1,
	SpawnPosition: 0x4b, Abilities: 0x32, TimeUpdate: 0x59, BlockUpdate: 0x0c,
	Transfer: -1, GameEvent: 0x1e, SetCenterChunk: 0x49, SetRenderDist: 0x4a,
	BlockEntityData: 0x0a,
	KeepAliveSB:     0x0f, PlayerPos: 0x11, PlayerPosRot: 0x12, PlayerRot: 0x13,
	PlayerStatus: 0x14, ChatSB: 0x03, ClientInfoSB: 0x05, PluginMessageSB: 0x0a,
	TeleportConfirm: 0x00, ClientCommand: 0x04,
	CfgFinishCB: -1, CfgRegistryData: -1, CfgFeatureFlags: -1,
	CfgKnownPacks: -1, CfgFinishAckSB: -1, CfgKnownPacksSB: -1,
	CfgPluginMsgCB: -1, CfgPluginMsgSB: -1, CfgDisconnect: -1,
	CfgPingCB: -1, CfgPongSB: -1,
	BeaconEntity:  13,
	NoConfigPhase: true, NamedNBT: true, JSONText: true, SignTextRows: true,
	SyncDismount: true, OldPlayerInfo: true, TrustEdges: true, LegacyChatPacket: true,
	LoginNoProps: true, DimensionInline: true,
}

// Packet IDs for protocol 759 (1.19)
var legacy759 = ModernIDs{
	JoinGame: 0x23, KeepAliveCB: 0x1e, ChunkData: 0x1f, UnloadChunk: 0x1a,
	DisconnectCB: 0x17, PlayerInfoUpdate: 0x34, PlayerInfoRemove: -1,
	AddEntity: 0x00, SpawnPlayer: 0x02, EntityTeleport: 0x63, EntityPosSync: -1,
	EntityPos: 0x26, EntityPosRot: 0x27, EntityRot: 0x28, EntityHeadLook: 0x3c,
	RemoveEntities: 0x38, SyncPlayerPos: 0x36, SystemChat: 0x5f, PlayerChat: 0x30,
	SpawnPosition: 0x4a, Abilities: 0x2f, TimeUpdate: 0x59, BlockUpdate: 0x09,
	Transfer: -1, GameEvent: 0x1b, SetCenterChunk: 0x48, SetRenderDist: 0x49,
	BlockEntityData: 0x07,
	KeepAliveSB:     0x11, PlayerPos: 0x13, PlayerPosRot: 0x14, PlayerRot: 0x15,
	PlayerStatus: 0x16, ChatSB: 0x04, ClientInfoSB: 0x07, PluginMessageSB: 0x0c,
	TeleportConfirm: 0x00, ClientCommand: 0x06,
	CfgFinishCB: -1, CfgRegistryData: -1, CfgFeatureFlags: -1,
	CfgKnownPacks: -1, CfgFinishAckSB: -1, CfgKnownPacksSB: -1,
	CfgPluginMsgCB: -1, CfgPluginMsgSB: -1, CfgDisconnect: -1,
	CfgPingCB: -1, CfgPongSB: -1,
	BeaconEntity:  13,
	NoConfigPhase: true, NamedNBT: true, JSONText: true, SignTextRows: true,
	SyncDismount: true, OldPlayerInfo: true, TrustEdges: true, ChatTypeVarInt: true,
}

// Packet IDs for protocol 760 (1.19.1-1.19.2)
var legacy760 = ModernIDs{
	JoinGame: 0x25, KeepAliveCB: 0x20, ChunkData: 0x21, UnloadChunk: 0x1c,
	DisconnectCB: 0x19, PlayerInfoUpdate: 0x37, PlayerInfoRemove: -1,
	AddEntity: 0x00, SpawnPlayer: 0x02, EntityTeleport: 0x66, EntityPosSync: -1,
	EntityPos: 0x28, EntityPosRot: 0x29, EntityRot: 0x2a, EntityHeadLook: 0x3f,
	RemoveEntities: 0x3b, SyncPlayerPos: 0x39, SystemChat: 0x62, PlayerChat: 0x33,
	SpawnPosition: 0x4d, Abilities: 0x31, TimeUpdate: 0x5c, BlockUpdate: 0x09,
	Transfer: -1, GameEvent: 0x1d, SetCenterChunk: 0x4b, SetRenderDist: 0x4c,
	BlockEntityData: 0x07,
	KeepAliveSB:     0x12, PlayerPos: 0x14, PlayerPosRot: 0x15, PlayerRot: 0x16,
	PlayerStatus: 0x17, ChatSB: 0x05, ClientInfoSB: 0x08, PluginMessageSB: 0x0d,
	TeleportConfirm: 0x00, ClientCommand: 0x07,
	CfgFinishCB: -1, CfgRegistryData: -1, CfgFeatureFlags: -1,
	CfgKnownPacks: -1, CfgFinishAckSB: -1, CfgKnownPacksSB: -1,
	CfgPluginMsgCB: -1, CfgPluginMsgSB: -1, CfgDisconnect: -1,
	CfgPingCB: -1, CfgPongSB: -1,
	BeaconEntity:  13,
	NoConfigPhase: true, NamedNBT: true, JSONText: true, SignTextRows: true,
	SyncDismount: true, OldPlayerInfo: true, TrustEdges: true, ChatTypeVarInt: true,
}

// Packet IDs for protocol 761 (1.19.3)
var legacy761 = ModernIDs{
	JoinGame: 0x24, KeepAliveCB: 0x1f, ChunkData: 0x20, UnloadChunk: 0x1b,
	DisconnectCB: 0x17, PlayerInfoUpdate: 0x36, PlayerInfoRemove: 0x35,
	AddEntity: 0x00, SpawnPlayer: 0x02, EntityTeleport: 0x64, EntityPosSync: -1,
	EntityPos: 0x27, EntityPosRot: 0x28, EntityRot: 0x29, EntityHeadLook: 0x3e,
	RemoveEntities: 0x3a, SyncPlayerPos: 0x38, SystemChat: 0x60, PlayerChat: 0x31,
	SpawnPosition: 0x4c, Abilities: 0x30, TimeUpdate: 0x5a, BlockUpdate: 0x09,
	Transfer: -1, GameEvent: 0x1c, SetCenterChunk: 0x4a, SetRenderDist: 0x4b,
	BlockEntityData: 0x07,
	KeepAliveSB:     0x11, PlayerPos: 0x13, PlayerPosRot: 0x14, PlayerRot: 0x15,
	PlayerStatus: 0x16, ChatSB: 0x05, ClientInfoSB: 0x07, PluginMessageSB: 0x0c,
	TeleportConfirm: 0x00, ClientCommand: 0x06,
	CfgFinishCB: -1, CfgRegistryData: -1, CfgFeatureFlags: -1,
	CfgKnownPacks: -1, CfgFinishAckSB: -1, CfgKnownPacksSB: -1,
	CfgPluginMsgCB: -1, CfgPluginMsgSB: -1, CfgDisconnect: -1,
	CfgPingCB: -1, CfgPongSB: -1,
	BeaconEntity:  14,
	NoConfigPhase: true, NamedNBT: true, JSONText: true,
	SyncDismount: true, SignTextRows: true,
}

// Packet IDs for protocols 762-763 (1.19.4-1.20.1)
var legacy762 = ModernIDs{
	JoinGame: 0x28, KeepAliveCB: 0x23, ChunkData: 0x24, UnloadChunk: 0x1e,
	DisconnectCB: 0x1a, PlayerInfoUpdate: 0x3a, PlayerInfoRemove: 0x39,
	AddEntity: 0x01, SpawnPlayer: 0x03, EntityTeleport: 0x68, EntityPosSync: -1,
	EntityPos: 0x2b, EntityPosRot: 0x2c, EntityRot: 0x2d, EntityHeadLook: 0x42,
	RemoveEntities: 0x3e, SyncPlayerPos: 0x3c, SystemChat: 0x64, PlayerChat: 0x35,
	SpawnPosition: 0x50, Abilities: 0x34, TimeUpdate: 0x5e, BlockUpdate: 0x0a,
	Transfer: -1, GameEvent: 0x1f, SetCenterChunk: 0x4e, SetRenderDist: 0x4f,
	BlockEntityData: 0x08,
	KeepAliveSB:     0x12, PlayerPos: 0x14, PlayerPosRot: 0x15, PlayerRot: 0x16,
	PlayerStatus: 0x17, ChatSB: 0x05, ClientInfoSB: 0x08, PluginMessageSB: 0x0d,
	TeleportConfirm: 0x00, ClientCommand: 0x07,
	CfgFinishCB: -1, CfgRegistryData: -1, CfgFeatureFlags: -1,
	CfgKnownPacks: -1, CfgFinishAckSB: -1, CfgKnownPacksSB: -1,
	CfgPluginMsgCB: -1, CfgPluginMsgSB: -1, CfgDisconnect: -1,
	CfgPingCB: -1, CfgPongSB: -1,
	BeaconEntity:  14,
	NoConfigPhase: true, NamedNBT: true, JSONText: true,
}

// Packet IDs for protocol 764 (1.20.2)
var legacy764 = ModernIDs{
	JoinGame: 0x29, KeepAliveCB: 0x24, ChunkData: 0x25, UnloadChunk: 0x1f,
	DisconnectCB: 0x1b, PlayerInfoUpdate: 0x3c, PlayerInfoRemove: 0x3b,
	AddEntity: 0x01, EntityTeleport: 0x6b, EntityPosSync: -1,
	EntityPos: 0x2c, EntityPosRot: 0x2d, EntityRot: 0x2e, EntityHeadLook: 0x44,
	RemoveEntities: 0x40, SyncPlayerPos: 0x3e, SystemChat: 0x67, PlayerChat: 0x37,
	SpawnPosition: 0x52, Abilities: 0x36, TimeUpdate: 0x60, BlockUpdate: 0x09,
	Transfer: -1, GameEvent: 0x20, SetCenterChunk: 0x50, SetRenderDist: 0x51,
	BlockEntityData: 0x07,
	KeepAliveSB:     0x14, PlayerPos: 0x16, PlayerPosRot: 0x17, PlayerRot: 0x18,
	PlayerStatus: 0x19, ChatSB: 0x05, ClientInfoSB: 0x09, PluginMessageSB: 0x0f,
	TeleportConfirm: 0x00, ClientCommand: 0x08,
	CfgFinishCB: 0x02, CfgRegistryData: 0x05, CfgFeatureFlags: 0x07,
	CfgKnownPacks: -1, CfgFinishAckSB: 0x02, CfgKnownPacksSB: -1,
	CfgPluginMsgCB: 0x00, CfgPluginMsgSB: 0x01, CfgDisconnect: 0x01,
	CfgPingCB: 0x04, CfgPongSB: 0x04,
	PlayerTypeID: 122, BeaconEntity: 14,
	RegistryCompound: true, DimTypeString: true, JSONText: true,
}

// Packet IDs for protocol 765 (1.20.3-1.20.4)
var legacy765 = ModernIDs{
	JoinGame: 0x29, KeepAliveCB: 0x24, ChunkData: 0x25, UnloadChunk: 0x1f,
	DisconnectCB: 0x1b, PlayerInfoUpdate: 0x3c, PlayerInfoRemove: 0x3b,
	AddEntity: 0x01, EntityTeleport: 0x6d, EntityPosSync: -1,
	EntityPos: 0x2c, EntityPosRot: 0x2d, EntityRot: 0x2e, EntityHeadLook: 0x46,
	RemoveEntities: 0x40, SyncPlayerPos: 0x3e, SystemChat: 0x69, PlayerChat: 0x37,
	SpawnPosition: 0x54, Abilities: 0x36, TimeUpdate: 0x62, BlockUpdate: 0x09,
	Transfer: -1, GameEvent: 0x20, SetCenterChunk: 0x52, SetRenderDist: 0x53,
	BlockEntityData: 0x07,
	KeepAliveSB:     0x15, PlayerPos: 0x17, PlayerPosRot: 0x18, PlayerRot: 0x19,
	PlayerStatus: 0x1a, ChatSB: 0x05, ClientInfoSB: 0x09, PluginMessageSB: 0x10,
	TeleportConfirm: 0x00, ClientCommand: 0x08,
	CfgFinishCB: 0x02, CfgRegistryData: 0x05, CfgFeatureFlags: 0x07,
	CfgKnownPacks: -1, CfgFinishAckSB: 0x02, CfgKnownPacksSB: -1,
	CfgPluginMsgCB: 0x00, CfgPluginMsgSB: 0x01, CfgDisconnect: 0x01,
	CfgPingCB: 0x04, CfgPongSB: 0x04,
	PlayerTypeID: 124, BeaconEntity: 14,
	RegistryCompound: true, DimTypeString: true,
}

// Packet IDs for protocols 766-767 (1.20.5-1.21.1)
var legacy766 = ModernIDs{
	JoinGame: 0x2b, KeepAliveCB: 0x26, ChunkData: 0x27, UnloadChunk: 0x21,
	DisconnectCB: 0x1d, PlayerInfoUpdate: 0x3e, PlayerInfoRemove: 0x3d,
	AddEntity: 0x01, EntityTeleport: 0x70, EntityPosSync: -1,
	EntityPos: 0x2e, EntityPosRot: 0x2f, EntityRot: 0x30, EntityHeadLook: 0x48,
	RemoveEntities: 0x42, SyncPlayerPos: 0x40, SystemChat: 0x6c, PlayerChat: 0x39,
	SpawnPosition: 0x56, Abilities: 0x38, TimeUpdate: 0x64, BlockUpdate: 0x09,
	Transfer: 0x73, GameEvent: 0x22, SetCenterChunk: 0x54, SetRenderDist: 0x55,
	BlockEntityData: 0x07,
	KeepAliveSB:     0x18, PlayerPos: 0x1a, PlayerPosRot: 0x1b, PlayerRot: 0x1c,
	PlayerStatus: 0x1d, ChatSB: 0x06, ClientInfoSB: 0x0a, PluginMessageSB: 0x12,
	TeleportConfirm: 0x00, ClientCommand: 0x09,
	CfgFinishCB: 0x03, CfgRegistryData: 0x07, CfgFeatureFlags: 0x0c,
	CfgKnownPacks: 0x0e, CfgFinishAckSB: 0x03, CfgKnownPacksSB: 0x07,
	CfgPluginMsgCB: 0x01, CfgPluginMsgSB: 0x02, CfgDisconnect: 0x02,
	CfgPingCB: 0x05, CfgPongSB: 0x05, CfgUpdateTags: 0x0d,
	SpawnPlayer: -1, UpdateLight: -1,
}

// Initialize shared sign entity and missing tag IDs
func init() {
	for _, ids := range []*ModernIDs{&legacy754, &legacy755, &legacy757, &legacy759, &legacy760, &legacy761, &legacy762, &legacy764, &legacy765} {
		ids.SignEntity = 7
		ids.CfgUpdateTags = -1
	}
}

// Wire format flags enabled at protocol thresholds
var eraFlags = []struct {
	floor int32
	apply func(ids *ModernIDs)
}{
	{766, func(ids *ModernIDs) { ids.StrictFlag = true }},
	{768, func(ids *ModernIDs) { ids.StrictFlag = false; ids.WideTeleport = true }},
	{770, func(ids *ModernIDs) {
		ids.VarIntHeightmaps, ids.UnprefixedSections, ids.ChatChecksum = true, true, true
	}},
	{773, func(ids *ModernIDs) { ids.LpVelocity, ids.GlobalRespawn = true, true }},
	{775, func(ids *ModernIDs) { ids.ClockTime, ids.AttribRegistries, ids.FluidCounts = true, true, true }},
	{776, func(ids *ModernIDs) { ids.LoginOnlineFlag, ids.LoginSessionID = true, true }},
	{777, func(ids *ModernIDs) { ids.PathedPosSync, ids.VarIntPrevMode, ids.ByteMasks = true, true, true }},
}

// First protocol using embedded mcdata tables
const dataFloor = 766

var (
	dataIDsMu sync.Mutex
	dataIDs   = map[int32]*ModernIDs{}
)

// Returns packet IDs and flags for a protocol
func ModernIDsFor(protocol int32) *ModernIDs {
	switch protocol {
	case 754:
		return &legacy754
	case 755, 756:
		return &legacy755
	case 757, 758:
		return &legacy757
	case 759:
		return &legacy759
	case 760:
		return &legacy760
	case 761:
		return &legacy761
	case 762:
		ids := legacy762
		ids.SignTextRows = true
		return &ids
	case 763:
		return &legacy762
	case 764:
		return &legacy764
	case 765:
		return &legacy765
	}
	if protocol < dataFloor {
		return nil
	}
	dataIDsMu.Lock()
	defer dataIDsMu.Unlock()
	if ids, ok := dataIDs[protocol]; ok {
		return ids
	}
	p := mcdata.Lookup(protocol)
	if p == nil {
		return nil
	}
	ids, err := idsFromData(p)
	if err != nil {
		return nil
	}
	dataIDs[protocol] = ids
	return ids
}

// Packet name bindings for embedded mcdata tables
var (
	playClientboundNames = map[string]func(*ModernIDs) *int32{
		"login":                      func(i *ModernIDs) *int32 { return &i.JoinGame },
		"keep_alive":                 func(i *ModernIDs) *int32 { return &i.KeepAliveCB },
		"level_chunk_with_light":     func(i *ModernIDs) *int32 { return &i.ChunkData },
		"forget_level_chunk":         func(i *ModernIDs) *int32 { return &i.UnloadChunk },
		"disconnect":                 func(i *ModernIDs) *int32 { return &i.DisconnectCB },
		"player_info_update":         func(i *ModernIDs) *int32 { return &i.PlayerInfoUpdate },
		"player_info_remove":         func(i *ModernIDs) *int32 { return &i.PlayerInfoRemove },
		"add_entity":                 func(i *ModernIDs) *int32 { return &i.AddEntity },
		"teleport_entity":            func(i *ModernIDs) *int32 { return &i.EntityTeleport },
		"move_entity_pos":            func(i *ModernIDs) *int32 { return &i.EntityPos },
		"move_entity_pos_rot":        func(i *ModernIDs) *int32 { return &i.EntityPosRot },
		"move_entity_rot":            func(i *ModernIDs) *int32 { return &i.EntityRot },
		"rotate_head":                func(i *ModernIDs) *int32 { return &i.EntityHeadLook },
		"remove_entities":            func(i *ModernIDs) *int32 { return &i.RemoveEntities },
		"player_position":            func(i *ModernIDs) *int32 { return &i.SyncPlayerPos },
		"system_chat":                func(i *ModernIDs) *int32 { return &i.SystemChat },
		"player_chat":                func(i *ModernIDs) *int32 { return &i.PlayerChat },
		"set_default_spawn_position": func(i *ModernIDs) *int32 { return &i.SpawnPosition },
		"player_abilities":           func(i *ModernIDs) *int32 { return &i.Abilities },
		"set_time":                   func(i *ModernIDs) *int32 { return &i.TimeUpdate },
		"block_update":               func(i *ModernIDs) *int32 { return &i.BlockUpdate },
		"transfer":                   func(i *ModernIDs) *int32 { return &i.Transfer },
		"game_event":                 func(i *ModernIDs) *int32 { return &i.GameEvent },
		"set_chunk_cache_center":     func(i *ModernIDs) *int32 { return &i.SetCenterChunk },
		"set_chunk_cache_radius":     func(i *ModernIDs) *int32 { return &i.SetRenderDist },
		"block_entity_data":          func(i *ModernIDs) *int32 { return &i.BlockEntityData },
	}
	playServerboundNames = map[string]func(*ModernIDs) *int32{
		"keep_alive":              func(i *ModernIDs) *int32 { return &i.KeepAliveSB },
		"move_player_pos":         func(i *ModernIDs) *int32 { return &i.PlayerPos },
		"move_player_pos_rot":     func(i *ModernIDs) *int32 { return &i.PlayerPosRot },
		"move_player_rot":         func(i *ModernIDs) *int32 { return &i.PlayerRot },
		"move_player_status_only": func(i *ModernIDs) *int32 { return &i.PlayerStatus },
		"chat":                    func(i *ModernIDs) *int32 { return &i.ChatSB },
		"client_information":      func(i *ModernIDs) *int32 { return &i.ClientInfoSB },
		"custom_payload":          func(i *ModernIDs) *int32 { return &i.PluginMessageSB },
		"accept_teleportation":    func(i *ModernIDs) *int32 { return &i.TeleportConfirm },
		"client_command":          func(i *ModernIDs) *int32 { return &i.ClientCommand },
	}
	configClientboundNames = map[string]func(*ModernIDs) *int32{
		"finish_configuration":    func(i *ModernIDs) *int32 { return &i.CfgFinishCB },
		"registry_data":           func(i *ModernIDs) *int32 { return &i.CfgRegistryData },
		"update_enabled_features": func(i *ModernIDs) *int32 { return &i.CfgFeatureFlags },
		"select_known_packs":      func(i *ModernIDs) *int32 { return &i.CfgKnownPacks },
		"custom_payload":          func(i *ModernIDs) *int32 { return &i.CfgPluginMsgCB },
		"disconnect":              func(i *ModernIDs) *int32 { return &i.CfgDisconnect },
		"ping":                    func(i *ModernIDs) *int32 { return &i.CfgPingCB },
		"update_tags":             func(i *ModernIDs) *int32 { return &i.CfgUpdateTags },
	}
	configServerboundNames = map[string]func(*ModernIDs) *int32{
		"finish_configuration": func(i *ModernIDs) *int32 { return &i.CfgFinishAckSB },
		"select_known_packs":   func(i *ModernIDs) *int32 { return &i.CfgKnownPacksSB },
		"custom_payload":       func(i *ModernIDs) *int32 { return &i.CfgPluginMsgSB },
		"pong":                 func(i *ModernIDs) *int32 { return &i.CfgPongSB },
	}
)

// First protocol using entity_position_sync instead of teleport
const posSyncFloor = 768

// Builds ModernIDs from an embedded mcdata protocol
func idsFromData(p *mcdata.Protocol) (*ModernIDs, error) {
	ids := &ModernIDs{SpawnPlayer: -1, UpdateLight: -1, EntityPosSync: -1}
	if !p.HasPackets() {
		if p.Protocol > 767 {
			return nil, fmt.Errorf("protocol %d shipped no packet report", p.Protocol)
		}
		copied := legacy766
		ids = &copied
	}
	bind := func(state, dir string, names map[string]func(*ModernIDs) *int32) error {
		for name, field := range names {
			id, ok := p.PacketID(state, dir, name)
			if !ok {
				return fmt.Errorf("protocol %d lacks %s/%s %s", p.Protocol, state, dir, name)
			}
			*field(ids) = id
		}
		return nil
	}
	if p.HasPackets() {
		if err := bind("play", "clientbound", playClientboundNames); err != nil {
			return nil, err
		}
		if err := bind("play", "serverbound", playServerboundNames); err != nil {
			return nil, err
		}
		if err := bind("configuration", "clientbound", configClientboundNames); err != nil {
			return nil, err
		}
		if err := bind("configuration", "serverbound", configServerboundNames); err != nil {
			return nil, err
		}
	}
	if p.Protocol >= posSyncFloor {
		id, ok := p.PacketID("play", "clientbound", "entity_position_sync")
		if !ok {
			return nil, fmt.Errorf("protocol %d lacks play/clientbound entity_position_sync", p.Protocol)
		}
		ids.EntityPosSync = id
	}
	var ok bool
	if ids.PlayerTypeID, ok = p.EntityTypes["minecraft:player"]; !ok {
		return nil, fmt.Errorf("protocol %d lacks the player entity type", p.Protocol)
	}
	if ids.BeaconEntity, ok = p.BlockEntityTypes["minecraft:beacon"]; !ok {
		return nil, fmt.Errorf("protocol %d lacks the beacon block entity", p.Protocol)
	}
	if ids.SignEntity, ok = p.BlockEntityTypes["minecraft:sign"]; !ok {
		return nil, fmt.Errorf("protocol %d lacks the sign block entity", p.Protocol)
	}
	for _, era := range eraFlags {
		if p.Protocol >= era.floor {
			era.apply(ids)
		}
	}
	return ids, nil
}

// Validates that mcdata protocol has all required entries
func ValidateData(p *mcdata.Protocol) error {
	if p.Protocol < dataFloor {
		return fmt.Errorf("protocol %d predates generated tables", p.Protocol)
	}
	if _, err := idsFromData(p); err != nil {
		return err
	}
	for _, spelling := range PaletteStates() {
		if _, ok := p.StateID(spelling); !ok {
			return fmt.Errorf("protocol %d lacks block state %s", p.Protocol, spelling)
		}
	}
	for _, need := range [][2]string{{"minecraft:dimension_type", "minecraft:overworld"}, {"minecraft:worldgen/biome", "minecraft:plains"}} {
		if _, ok := p.EntryID(need[0], need[1]); !ok {
			return fmt.Errorf("protocol %d lacks %s %s", p.Protocol, need[0], need[1])
		}
	}
	if len(p.Tags) == 0 {
		return fmt.Errorf("protocol %d carries no tags", p.Protocol)
	}
	return nil
}

// Minimum supported modern protocol number
const ModernFloor = 754

// Returns highest supported protocol number
func NewestProtocol() int32 {
	return mcdata.Newest()
}
