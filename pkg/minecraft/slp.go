package minecraft

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"strings"
	"time"

	"github.com/discohaus/discopanel/pkg/mcproto"
)

// Maximum allowed SLP packet and JSON payload size
const maxSLPPacketBytes = 1 << 20

// Implements the Minecraft Server List Ping protocol
type SLPClient struct {
	timeout time.Duration
}

// Parsed response from a server list ping
type SLPResult struct {
	Version struct {
		Name     string `json:"name"`
		Protocol int    `json:"protocol"`
	} `json:"version"`
	Players struct {
		Max    int `json:"max"`
		Online int `json:"online"`
		Sample []struct {
			Name string `json:"name"`
			ID   string `json:"id"`
		} `json:"sample"`
	} `json:"players"`
	Description    json.RawMessage `json:"description"`
	Favicon        string          `json:"favicon,omitempty"`
	EnforcesSecure bool            `json:"enforcesSecureChat,omitempty"`
	LatencyMs      int64
	Motd           string   // Parsed from Description
	PlayerNames    []string // Extracted player names
}

// Creates a Server List Ping client with timeout
func NewSLPClient(timeout time.Duration) *SLPClient {
	return &SLPClient{
		timeout: timeout,
	}
}

// Performs a Server List Ping against host and port
func (c *SLPClient) Ping(ctx context.Context, host string, port int) (*SLPResult, error) {
	var d net.Dialer
	d.Timeout = c.timeout

	deadline, ok := ctx.Deadline()
	if !ok {
		deadline = time.Now().Add(c.timeout)
	}

	conn, err := d.DialContext(ctx, "tcp", fmt.Sprintf("%s:%d", host, port))
	if err != nil {
		return nil, fmt.Errorf("failed to connect: %w", err)
	}
	defer conn.Close()

	if err := conn.SetDeadline(deadline); err != nil {
		return nil, fmt.Errorf("failed to set deadline: %w", err)
	}

	// Protocol -1 is accepted for status pings
	if err := mcproto.WriteHandshakePacket(conn, &mcproto.HandshakePacket{
		ProtocolVersion: -1,
		ServerAddress:   host,
		ServerPort:      uint16(port),
		NextState:       mcproto.NextStateStatus,
	}); err != nil {
		return nil, fmt.Errorf("failed to send handshake: %w", err)
	}

	// Send empty status request packet (ID 0x00)
	if err := mcproto.WriteFramed(conn, []byte{0x00}); err != nil {
		return nil, fmt.Errorf("failed to send status request: %w", err)
	}

	jsonPayload, err := c.readStatusResponse(conn)
	if err != nil {
		return nil, fmt.Errorf("failed to read status response: %w", err)
	}

	pingTime := time.Now()
	pingPayload := pingTime.UnixMilli()
	if err := c.sendPing(conn, pingPayload); err != nil {
		return nil, fmt.Errorf("failed to send ping: %w", err)
	}

	// Ignore echoed payload value and measure round-trip time
	if _, err := c.readPong(conn); err != nil {
		return nil, fmt.Errorf("failed to read pong: %w", err)
	}

	latency := time.Since(pingTime).Milliseconds()

	var result SLPResult
	if err := json.Unmarshal([]byte(jsonPayload), &result); err != nil {
		return nil, fmt.Errorf("failed to parse status response: %w", err)
	}

	result.LatencyMs = latency
	result.Motd = parseDescription(result.Description)

	for _, player := range result.Players.Sample {
		result.PlayerNames = append(result.PlayerNames, player.Name)
	}

	return &result, nil
}

// Reads the JSON status response packet
func (c *SLPClient) readStatusResponse(conn net.Conn) (string, error) {
	packetLen, err := mcproto.ReadVarInt(conn)
	if err != nil {
		return "", fmt.Errorf("failed to read packet length: %w", err)
	}

	if packetLen < 1 || packetLen > maxSLPPacketBytes {
		return "", fmt.Errorf("invalid packet length: %d", packetLen)
	}

	data := make([]byte, packetLen)
	if _, err := io.ReadFull(conn, data); err != nil {
		return "", fmt.Errorf("failed to read packet data: %w", err)
	}

	reader := bytes.NewReader(data)

	packetID, err := mcproto.ReadVarInt(reader)
	if err != nil {
		return "", fmt.Errorf("failed to read packet ID: %w", err)
	}

	if packetID != 0x00 {
		return "", fmt.Errorf("unexpected packet ID: %d", packetID)
	}

	jsonStr, err := mcproto.ReadString(reader, maxSLPPacketBytes)
	if err != nil {
		return "", fmt.Errorf("failed to read JSON string: %w", err)
	}

	return jsonStr, nil
}

// Sends a ping packet with an 8-byte timestamp
func (c *SLPClient) sendPing(conn net.Conn, payload int64) error {
	var buf bytes.Buffer
	mcproto.WriteVarInt(&buf, 0x01)
	if err := binary.Write(&buf, binary.BigEndian, payload); err != nil {
		return err
	}
	return mcproto.WriteFramed(conn, buf.Bytes())
}

// Reads the pong response packet and returns payload
func (c *SLPClient) readPong(conn net.Conn) (int64, error) {
	packetLen, err := mcproto.ReadVarInt(conn)
	if err != nil {
		return 0, fmt.Errorf("failed to read packet length: %w", err)
	}

	if packetLen != 9 { // 1-byte ID plus 8-byte payload
		return 0, fmt.Errorf("unexpected pong packet length: %d", packetLen)
	}

	data := make([]byte, packetLen)
	if _, err := io.ReadFull(conn, data); err != nil {
		return 0, fmt.Errorf("failed to read packet data: %w", err)
	}

	reader := bytes.NewReader(data)

	packetID, err := mcproto.ReadVarInt(reader)
	if err != nil {
		return 0, fmt.Errorf("failed to read packet ID: %w", err)
	}

	if packetID != 0x01 {
		return 0, fmt.Errorf("unexpected packet ID: %d", packetID)
	}

	var payload int64
	if err := binary.Read(reader, binary.BigEndian, &payload); err != nil {
		return 0, fmt.Errorf("failed to read payload: %w", err)
	}

	return payload, nil
}

// Extracts plain text MOTD from a JSON chat component
func parseDescription(desc json.RawMessage) string {
	if len(desc) == 0 {
		return ""
	}

	var result strings.Builder
	if appendComponentText(&result, desc, 0) {
		return strings.TrimSpace(result.String())
	}

	// Fall back to raw text for non-component payloads
	return strings.TrimSpace(string(desc))
}

// Maximum recursion depth when parsing MOTD components
const maxComponentDepth = 32

// Appends chat component text and reports if valid
func appendComponentText(b *strings.Builder, raw json.RawMessage, depth int) bool {
	if depth > maxComponentDepth {
		return true
	}
	var str string
	if err := json.Unmarshal(raw, &str); err == nil {
		b.WriteString(str)
		return true
	}
	var list []json.RawMessage
	if err := json.Unmarshal(raw, &list); err == nil {
		for _, item := range list {
			appendComponentText(b, item, depth+1)
		}
		return true
	}
	var obj struct {
		Text  *string           `json:"text"`
		Extra []json.RawMessage `json:"extra"`
	}
	if err := json.Unmarshal(raw, &obj); err != nil {
		return false
	}
	if obj.Text != nil {
		b.WriteString(*obj.Text)
	}
	for _, item := range obj.Extra {
		appendComponentText(b, item, depth+1)
	}
	return true
}
