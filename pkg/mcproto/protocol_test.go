package mcproto

import (
	"bytes"
	"encoding/binary"
	"testing"
	"unicode/utf16"
)

func TestVarIntRoundTrip(t *testing.T) {
	values := []VarInt{0, 1, 127, 128, 255, 25565, 2097151, 2147483647, -1, -2147483648}
	for _, v := range values {
		var buf bytes.Buffer
		if err := WriteVarInt(&buf, v); err != nil {
			t.Fatalf("write %d: %v", v, err)
		}
		if buf.Len() != v.Len() {
			t.Errorf("value %d encoded %d bytes, Len() says %d", v, buf.Len(), v.Len())
		}
		got, err := ReadVarInt(&buf)
		if err != nil {
			t.Fatalf("read %d: %v", v, err)
		}
		if got != v {
			t.Errorf("round trip %d got %d", v, got)
		}
	}
}

func TestHandshakeRoundTrip(t *testing.T) {
	original := &HandshakePacket{
		ProtocolVersion: 763,
		ServerAddress:   "play.example.com\x00FML\x00",
		ServerPort:      25565,
		NextState:       NextStateLogin,
	}

	var buf bytes.Buffer
	if err := WriteHandshakePacket(&buf, original); err != nil {
		t.Fatalf("write: %v", err)
	}
	got, err := ReadHandshakePacket(&buf)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if *got != *original {
		t.Errorf("round trip mismatch: %+v vs %+v", got, original)
	}
}

func TestReadHandshakeRejectsMalformed(t *testing.T) {
	var wrongID bytes.Buffer
	WriteVarInt(&wrongID, 2)
	wrongID.Write([]byte{0x01, 0x00})
	if _, err := ReadHandshakePacket(&wrongID); err == nil {
		t.Error("expected error for non-handshake packet")
	}

	var oversize bytes.Buffer
	WriteVarInt(&oversize, MaxHandshakeLength+1)
	if _, err := ReadHandshakePacket(&oversize); err == nil {
		t.Error("expected error for oversized handshake")
	}
}

func TestLegacyPingHostname(t *testing.T) {
	host := "mc.example.com"
	channel := utf16.Encode([]rune("MC|PingHost"))
	hostUnits := utf16.Encode([]rune(host))

	var buf bytes.Buffer
	buf.Write([]byte{LegacyPingByte, 0x01, 0xFA})
	binary.Write(&buf, binary.BigEndian, uint16(len(channel)))
	for _, u := range channel {
		binary.Write(&buf, binary.BigEndian, u)
	}
	binary.Write(&buf, binary.BigEndian, uint16(7+2*len(hostUnits)))
	buf.WriteByte(78)
	binary.Write(&buf, binary.BigEndian, uint16(len(hostUnits)))
	for _, u := range hostUnits {
		binary.Write(&buf, binary.BigEndian, u)
	}
	binary.Write(&buf, binary.BigEndian, uint32(25565))

	if got, ok := LegacyPingHostname(buf.Bytes()); !ok || got != host {
		t.Errorf("expected %q, got %q ok=%v", host, got, ok)
	}
	if _, ok := LegacyPingHostname([]byte{0x10, 0x20}); ok {
		t.Error("accepted non-ping bytes")
	}
	if _, ok := LegacyPingHostname([]byte{LegacyPingByte}); ok {
		t.Error("accepted truncated ping")
	}
}
