package transcriptrotate

import (
	"context"
	"io"
	"strings"

	"github.com/aiseeq/akit/v2/session"
	"github.com/aiseeq/akit/v2/transcriptdb"
)

type fakeDB struct {
	files            []transcriptdb.File
	raw              map[uint64]string
	blobs            map[string]string // только для списка tl
	filesErr, rawErr error
	rawErrByID       map[uint64]error
	onOpen           func(transcriptdb.File)
	calls            int
}

// Files, как база, отдаёт только виды, названные в запросе.
func (d *fakeDB) Files(_ context.Context, where string, _ map[string]string) ([]transcriptdb.File, error) {
	var out []transcriptdb.File
	for i := range d.files {
		if strings.Contains(where, "'"+d.files[i].Kind+"'") {
			out = append(out, d.files[i])
		}
	}
	return out, d.filesErr
}
func (d *fakeDB) OpenRaw(_ context.Context, f transcriptdb.File) (io.ReadCloser, error) {
	d.calls++
	if d.onOpen != nil {
		d.onOpen(f)
	}
	if err := d.rawErrByID[f.ID]; err != nil {
		return nil, err
	}
	if d.rawErr != nil {
		return nil, d.rawErr
	}
	return io.NopCloser(strings.NewReader(d.raw[f.ID])), nil
}

type fakeRegistry struct {
	infos []session.Info
	alive map[int]bool
	err   error
}

func (r fakeRegistry) List() ([]session.Info, error)  { return r.infos, r.err }
func (r fakeRegistry) IsAlive(pid int, _ string) bool { return r.alive[pid] }
