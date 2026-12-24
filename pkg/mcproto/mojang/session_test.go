package mojang

import "testing"

// Verify signed SHA-1 digest against known vectors
func TestDigestVectors(t *testing.T) {
	cases := []struct {
		input string
		want  string
	}{
		{"Notch", "4ed1f46bbe04bc756bcb17c0c7ce3e4632f06a48"},
		{"jeb_", "-7c9d5b0044c130109a5d7b5fb5c317c02b4e28c1"},
		{"simon", "88e16a1019277b15d58faf0541e11910eb756f6"},
	}
	for _, tc := range cases {
		if got := Digest(tc.input, nil, nil); got != tc.want {
			t.Fatalf("digest %q = %q, want %q", tc.input, got, tc.want)
		}
	}
}

// Verify deterministic v3 UUID version and variant bits
func TestOfflineUUID(t *testing.T) {
	a := OfflineUUID("Steve")
	b := OfflineUUID("Steve")
	if a != b {
		t.Fatal("offline uuid must be deterministic")
	}
	if a[6]&0xf0 != 0x30 {
		t.Fatalf("version nibble = %x, want 3", a[6]>>4)
	}
	if a[8]&0xc0 != 0x80 {
		t.Fatal("variant bits wrong")
	}
	if OfflineUUID("Alex") == a {
		t.Fatal("names must differ")
	}
}
