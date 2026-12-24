// Protocol-family codecs and session interfaces for hub worlds
package family

import (
	"errors"
	"io"

	"github.com/discohaus/discopanel/pkg/mcproto/mojang"
)

// Player position and look rotation
type Pos struct {
	X, Y, Z    float64
	Yaw, Pitch float32
	OnGround   bool
}

// Tab list entry for a connected player
type PlayerEntry struct {
	UUID       [16]byte
	Name       string
	Properties []mojang.Property
}

// Initial world and profile state for joining a client
type JoinData struct {
	Profile    PlayerEntry
	EntityID   int32
	Spawn      Pos
	ViewChunks [][]byte
	SpawnBlock [3]int
	// Disconnect message shown to incompatible modded clients
	RefuseNote string
	// Disconnect message shown if join fails partway
	FailNote string
}

// Returned when client disconnects cleanly during configuration
var ErrHandedOff = errors.New("client handed off during config")

// Outbound lobby event sent to a client
type Event interface{ isEvent() }

// Adds a player to the tab list
type EvPlayerAdd struct{ Entry PlayerEntry }

// Removes a player from the tab list
type EvPlayerRemove struct{ UUID [16]byte }

// Spawns a remote player entity
type EvSpawnPlayer struct {
	EntityID int32
	UUID     [16]byte
	Pos      Pos
}

// Updates a remote player position and look angle
type EvEntityMove struct {
	EntityID int32
	Pos      Pos
}

// Removes entities by ID
type EvEntityRemove struct{ IDs []int32 }

// Sends a chat or system message
type EvChat struct{ Text string }

// Teleports the local player
type EvTeleportSelf struct{ Pos Pos }

// Updates a single block in the world
type EvBlockChange struct {
	X, Y, Z int
	Block   string
}

// Updates text lines on a sign block
type EvSignText struct {
	X, Y, Z int
	Lines   [4]string
}

// Initializes a beacon block entity so its beam renders
type EvBeaconInit struct {
	X, Y, Z int
}

func (EvPlayerAdd) isEvent()    {}
func (EvPlayerRemove) isEvent() {}
func (EvSpawnPlayer) isEvent()  {}
func (EvEntityMove) isEvent()   {}
func (EvEntityRemove) isEvent() {}
func (EvChat) isEvent()         {}
func (EvTeleportSelf) isEvent() {}
func (EvBlockChange) isEvent()  {}
func (EvSignText) isEvent()     {}
func (EvBeaconInit) isEvent()   {}

// Inbound client action decoded from a packet
type Action interface{ isAction() }

// Player position or rotation update
type ActMove struct{ Pos Pos }

// Chat message sent by the player
type ActChat struct{ Text string }

// Keepalive response from the player
type ActKeepAlive struct{ ID int64 }

// Ignored client packet
type ActNone struct{}

func (ActMove) isAction()      {}
func (ActChat) isAction()      {}
func (ActKeepAlive) isAction() {}
func (ActNone) isAction()      {}

// Protocol codec for a range of Minecraft versions
type Codec interface {
	// Returns supported protocol numbers
	Protocols() []int32
	// Completes login, configuration, and initial world join
	NewSession(r io.Reader, w io.Writer, protocol int32, join JoinData) (Session, error)
	// Encodes chunk packets for the given hub grid
	BakeChunks(grid *Grid, protocol int32) ([][]byte, error)
	// Returns vertical Y offset for pre-1.18 worlds
	YOffset(protocol int32) int
}

// Active play-state connection for one client
type Session interface {
	// Encodes and writes an outbound event
	Encode(ev Event) error
	// Decodes a client frame, returning ActNone for unknown packets
	Decode(frame []byte) (Action, error)
	// Sends a keepalive packet
	KeepAlive(id int64) error
	// Sends a play-state disconnect packet
	Disconnect(reason string) error
	// Transfers client to host and port if supported
	Transfer(host string, port int) (bool, error)
}

var registry = map[int32]Codec{}

// Registers a codec for all its supported protocols
func Register(c Codec) {
	for _, p := range c.Protocols() {
		registry[p] = c
	}
}

// Looks up the codec for a protocol number
func Lookup(protocol int32) Codec {
	return registry[protocol]
}

// Returns all registered protocol numbers
func SupportedProtocols() []int32 {
	out := make([]int32, 0, len(registry))
	for p := range registry {
		out = append(out, p)
	}
	return out
}
