package utils

import (
	"crypto/sha256"
	"encoding/hex"

	v1 "github.com/discohaus/discopanel/pkg/proto/discopanel/v1"
)

// Computes a content hash identifying a finding and epoch
func FindingHash(f *v1.PerformanceFinding) string {
	sum := sha256.Sum256([]byte(f.GetId() + "\x00" + f.GetEpoch()))
	return hex.EncodeToString(sum[:])
}
