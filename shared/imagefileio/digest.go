package imagefileio

import (
	"crypto/sha256"
	"encoding/hex"
)

func SHA256(data []byte) string {
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:])
}
