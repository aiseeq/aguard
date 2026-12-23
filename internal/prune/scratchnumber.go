package prune

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
)

// ScratchpadNumber is the decimal scratchpad directory name (claude-1000/s/<N>) Claude Code derives from a session ID.
// Checked 2026-12-23 against live sessions of Claude Code 2.1.355.
func ScratchpadNumber(id string) string {
	sum := sha256.Sum256([]byte(id))
	return fmt.Sprintf("%012d", binary.BigEndian.Uint64(sum[:8])%1_000_000_000_000)
}
