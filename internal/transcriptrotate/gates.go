package transcriptrotate

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/aiseeq/akit/v2/transcriptdb"
)

// Stored is a file as the database holds it, one line of `tl restore SESSION --list`.
type Stored struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// ParseStored reads the list of `tl restore SESSION --list`: path, size and sha256, separated by tabs. An empty list,
// a line of another form and a path with two contents are errors.
func ParseStored(out string) ([]Stored, error) {
	var list []Stored
	seen := map[string]Stored{}
	for line := range strings.Lines(out) {
		body, whole := strings.CutSuffix(line, "\n")
		fields := strings.Split(body, "\t")
		if !whole || len(fields) != 3 {
			return nil, fmt.Errorf("list of the database: bad line %q", line)
		}
		path := transcriptdb.TSVUnescape(fields[0])
		if !filepath.IsAbs(path) || filepath.Clean(path) != path {
			return nil, fmt.Errorf("list of the database: bad path %q", fields[0])
		}
		size, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil || size < 0 || !isSHA256(fields[2]) {
			return nil, fmt.Errorf("list of the database: bad size or sum of %s", path)
		}
		s := Stored{Path: path, Size: size, SHA256: fields[2]}
		if old, ok := seen[path]; ok && old != s {
			return nil, fmt.Errorf("list of the database: two contents of %s", path)
		}
		seen[path] = s
		list = append(list, s)
	}
	if len(list) == 0 {
		return nil, errors.New("list of the database is empty")
	}
	return list, nil
}

func isSHA256(s string) bool {
	b, err := hex.DecodeString(s)
	return err == nil && len(b) == 32 && s == strings.ToLower(s)
}

// loaderStale — a heartbeat of tlfeed older than it says nothing about the database now.
const loaderStale = 10 * time.Minute

// loaderReady gives the reason not to trust the database as complete: "" when tlfeed has stored everything.
func loaderReady(path string, now time.Time) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return "загрузчик: " + err.Error()
	}
	var st struct {
		Heartbeat time.Time `json:"heartbeat"`
		Lag       *int64    `json:"lag_bytes"`
		Error     *string   `json:"error"`
		BlobsLeft *int      `json:"blobs_left"`
		BlobError *string   `json:"blob_error"`
	}
	if err := json.Unmarshal(b, &st); err != nil {
		return "загрузчик: состояние не разобрано: " + err.Error()
	}
	switch {
	case st.Lag == nil || st.Error == nil || st.BlobError == nil:
		return "загрузчик: в состоянии нет lag_bytes, error или blob_error"
	case st.BlobsLeft == nil:
		return "загрузчик: blobs_left ещё не подсчитан"
	case now.Sub(st.Heartbeat) > loaderStale || st.Heartbeat.Sub(now) > time.Minute:
		return "загрузчик: heartbeat " + st.Heartbeat.Format(time.RFC3339)
	case *st.Error != "":
		return "загрузчик: " + *st.Error
	case *st.BlobError != "":
		return "загрузчик: " + *st.BlobError
	case *st.BlobsLeft != 0 || *st.Lag != 0:
		return fmt.Sprintf("загрузчик: blobs_left=%d lag_bytes=%d", *st.BlobsLeft, *st.Lag)
	}
	return ""
}

// backupMoment gives the start of the last good backup, zero when there is no proof of one. home-backup notes the time
// before the snapshot and puts it in the file after restic is done, so what the database held by then is in the backup.
func backupMoment(path string, now time.Time) (time.Time, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return time.Time{}, fmt.Errorf("бэкап: %w", err)
	}
	epoch, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
	if err != nil {
		return time.Time{}, fmt.Errorf("бэкап: %s: %w", path, err)
	}
	at := time.Unix(epoch, 0)
	if epoch <= 0 || at.After(now.Add(time.Minute)) {
		return time.Time{}, fmt.Errorf("бэкап: %s: неверное время %d", path, epoch)
	}
	return at, nil
}
