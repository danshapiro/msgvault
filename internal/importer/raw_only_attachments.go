package importer

import (
	"fmt"
	"strings"

	"go.kenn.io/msgvault/internal/export"
)

// ParseRawOnlyAttachmentHashes validates SHA256 hashes of decoded attachment
// contents, using the same hashes as attachment storage. No policy is implied
// by a filename, extension, or source; only these exact contents are omitted.
func ParseRawOnlyAttachmentHashes(values []string) (map[string]struct{}, error) {
	hashes := make(map[string]struct{}, len(values))
	for _, value := range values {
		hash := strings.ToLower(strings.TrimSpace(value))
		if err := export.ValidateContentHash(hash); err != nil {
			return nil, fmt.Errorf("raw-only attachment SHA256: %w", err)
		}
		hashes[hash] = struct{}{}
	}
	return hashes, nil
}
