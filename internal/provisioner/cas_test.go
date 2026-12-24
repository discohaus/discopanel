package provisioner

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
)

func sha256Of(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func TestCASIntegrityAndWeakChecksums(t *testing.T) {
	p := testProvisioner(t)
	content := []byte("pristine artifact")
	sum := &checksum{algo: "sha256", value: sha256Of(content)}

	src := filepath.Join(t.TempDir(), "src.jar")
	if err := os.WriteFile(src, content, 0644); err != nil {
		t.Fatal(err)
	}

	// Reject weak and missing checksums from cache keys
	dest := filepath.Join(t.TempDir(), "dest.jar")
	md5Sum := &checksum{algo: "md5", value: "d41d8cd98f00b204e9800998ecf8427e"}
	p.casPut(src, md5Sum)
	if p.casGet(dest, md5Sum) {
		t.Fatal("md5 must not be cached")
	}
	if p.casGet(dest, nil) {
		t.Fatal("nil checksum must miss")
	}

	// Evict corrupt cache entries on read
	p.casPut(src, sum)
	entry := casPath(p.cacheRoot(), sum.algo, sum.value)
	if err := os.WriteFile(entry, []byte("bit rot"), 0644); err != nil {
		t.Fatal(err)
	}
	if p.casGet(dest, sum) {
		t.Fatal("corrupt cache entry must miss")
	}
	if _, err := os.Stat(entry); !os.IsNotExist(err) {
		t.Fatal("corrupt cache entry must be removed")
	}
}
