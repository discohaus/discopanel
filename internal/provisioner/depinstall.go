package provisioner

import (
	"context"

	"github.com/discohaus/discopanel/pkg/indexers/fuego"
	"github.com/discohaus/discopanel/pkg/indexers/modrinth"
)

// Resolves CurseForge file download URL with CDN fallback
func (p *Provisioner) resolveModFileURL(ctx context.Context, client *fuego.Client, modID int, file *fuego.File) (string, error) {
	return client.ResolveDownloadURL(ctx, modID, file)
}

func primaryFile(version *modrinth.Version) *modrinth.File {
	for i := range version.Files {
		if version.Files[i].Primary {
			return &version.Files[i]
		}
	}
	if len(version.Files) > 0 {
		return &version.Files[0]
	}
	return nil
}

// Returns strongest available checksum from Modrinth hashes
func mrChecksum(h modrinth.Hashes) *checksum {
	if h.SHA512 != "" {
		return &checksum{algo: "sha512", value: h.SHA512}
	}
	if h.SHA1 != "" {
		return &checksum{algo: "sha1", value: h.SHA1}
	}
	return nil
}

// Returns strongest available checksum from mrpack hashes
func mrpackChecksum(hashes map[string]string) *checksum {
	if v := hashes["sha512"]; v != "" {
		return &checksum{algo: "sha512", value: v}
	}
	if v := hashes["sha1"]; v != "" {
		return &checksum{algo: "sha1", value: v}
	}
	return nil
}
