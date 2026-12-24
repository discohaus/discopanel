package packet

import (
	"bytes"
	"crypto/rand"
	"encoding/binary"
	"testing"
)

func TestVarLongRoundTrip(t *testing.T) {
	values := []int64{0, 1, -1, 127, 128, 255, 2147483647, -2147483648, 9223372036854775807, -9223372036854775808}
	for _, v := range values {
		var buf bytes.Buffer
		if err := WriteVarLong(&buf, v); err != nil {
			t.Fatalf("write %d failed: %v", v, err)
		}
		got, err := ReadVarLong(&buf)
		if err != nil || got != v {
			t.Fatalf("roundtrip %d = %d, err %v", v, got, err)
		}
	}
}

func TestFrameZRoundTrip(t *testing.T) {
	small := []byte{0x01, 0x02, 0x03}
	big := bytes.Repeat([]byte{0xAB}, 1024)

	for _, threshold := range []int{-1, 64} {
		for _, body := range [][]byte{small, big} {
			var buf bytes.Buffer
			if err := WriteFrameZ(&buf, body, threshold); err != nil {
				t.Fatalf("write failed: %v", err)
			}
			got, err := ReadFrameZ(&buf, threshold)
			if err != nil || !bytes.Equal(got, body) {
				t.Fatalf("threshold %d len %d roundtrip failed, err %v", threshold, len(body), err)
			}
		}
	}
}

func TestCFB8RoundTrip(t *testing.T) {
	key := make([]byte, 16)
	if _, err := rand.Read(key); err != nil {
		t.Fatalf("key gen failed: %v", err)
	}
	plain := []byte("the quick brown fox jumps over the lazy dog")

	var wire bytes.Buffer
	cw, err := NewCipherWriter(&wire, key)
	if err != nil {
		t.Fatalf("writer build failed: %v", err)
	}
	// Single-byte writes must decrypt identically in bulk reads
	for _, b := range plain {
		if _, err := cw.Write([]byte{b}); err != nil {
			t.Fatalf("write failed: %v", err)
		}
	}
	if bytes.Equal(wire.Bytes(), plain) {
		t.Fatal("ciphertext equals plaintext")
	}

	cr, err := NewCipherReader(&wire, key)
	if err != nil {
		t.Fatalf("reader build failed: %v", err)
	}
	got := make([]byte, len(plain))
	for n := 0; n < len(plain); {
		m, err := cr.Read(got[n:])
		if err != nil {
			t.Fatalf("read failed: %v", err)
		}
		n += m
	}
	if !bytes.Equal(got, plain) {
		t.Fatalf("decrypt = %q", got)
	}
}

func TestNBTKnownBytes(t *testing.T) {
	root := NBTCompound{{Name: "a", Tag: NBTByte(1)}}
	var buf bytes.Buffer
	if err := WriteNBT(&buf, "", root); err != nil {
		t.Fatalf("write failed: %v", err)
	}
	want := []byte{0x0A, 0x00, 0x00, 0x01, 0x00, 0x01, 'a', 0x01, 0x00}
	if !bytes.Equal(buf.Bytes(), want) {
		t.Fatalf("nbt = %x, want %x", buf.Bytes(), want)
	}

	buf.Reset()
	if err := WriteNetworkNBT(&buf, root); err != nil {
		t.Fatalf("network write failed: %v", err)
	}
	want = []byte{0x0A, 0x01, 0x00, 0x01, 'a', 0x01, 0x00}
	if !bytes.Equal(buf.Bytes(), want) {
		t.Fatalf("network nbt = %x, want %x", buf.Bytes(), want)
	}
}

func TestLpVec3(t *testing.T) {
	var zero bytes.Buffer
	if err := WriteLpVec3Zero(&zero); err != nil {
		t.Fatalf("write failed: %v", err)
	}
	if zero.Len() != 1 || zero.Bytes()[0] != 0 {
		t.Fatalf("zero vector wire %v", zero.Bytes())
	}
	if x, y, z, err := ReadLpVec3(&zero); err != nil || x != 0 || y != 0 || z != 0 || zero.Len() != 0 {
		t.Fatalf("zero vector read %v %v %v err=%v rem=%d", x, y, z, err, zero.Len())
	}

	pack := func(v float64) uint64 { return uint64((v*0.5 + 0.5) * 32766) }
	packed := uint64(1) | pack(0.5)<<3 | pack(-0.25)<<18 | pack(1)<<33
	var wire bytes.Buffer
	wire.WriteByte(byte(packed))
	wire.WriteByte(byte(packed >> 8))
	var high [4]byte
	binary.BigEndian.PutUint32(high[:], uint32(packed>>16))
	wire.Write(high[:])

	x, y, z, err := ReadLpVec3(&wire)
	if err != nil {
		t.Fatalf("read failed: %v", err)
	}
	near := func(got, want float64) bool { return got-want < 0.001 && got-want > -0.001 }
	if !near(x, 0.5) || !near(y, -0.25) || !near(z, 1) {
		t.Fatalf("unpacked %v %v %v", x, y, z)
	}
}

func TestBitPacking(t *testing.T) {
	values := []uint32{1, 2, 3, 4, 5}
	spanned := PackSpanning(values, 13)
	if len(spanned) != 2 {
		t.Fatalf("spanning longs = %d", len(spanned))
	}
	for i, want := range values {
		bitIndex := i * 13
		long, offset := bitIndex/64, bitIndex%64
		got := spanned[long] >> offset
		if offset+13 > 64 {
			got |= spanned[long+1] << (64 - offset)
		}
		if uint32(got)&0x1FFF != want {
			t.Fatalf("spanned value %d = %d", i, uint32(got)&0x1FFF)
		}
	}
	padded := PackPadded(values, 4)
	if len(padded) != 1 || uint32(padded[0]>>16)&0xF != 5 {
		t.Fatalf("padded packing mismatch: %x", padded)
	}
}
