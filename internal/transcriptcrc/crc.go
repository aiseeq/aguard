// Package transcriptcrc checks the overlap before an incremental transcript cursor.
package transcriptcrc

import (
	"errors"
	"fmt"
	"hash/crc64"
	"io"
)

// Short means the indexed range no longer exists.
var Short = errors.New("transcript shorter than its indexed offset")
var table = crc64.MakeTable(crc64.ECMA)

// At returns the CRC and the number of bytes actually read in [from, to).
func At(in io.ReaderAt, from, to int64) (uint64, int64, error) {
	buf := make([]byte, to-from)
	n, err := in.ReadAt(buf, from)
	if n == len(buf) {
		return crc64.Checksum(buf, table), int64(n), nil
	}
	if err == nil || errors.Is(err, io.EOF) {
		err = Short
	}
	return 0, int64(n), fmt.Errorf("read tail: %w", err)
}
