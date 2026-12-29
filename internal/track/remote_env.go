package track

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/aiseeq/aguard/internal/record"
)

func readRemoteEnvironment(base string, out *record.Remote) {
	b, err := os.ReadFile(filepath.Join(base, "environ"))
	if err != nil { //nolint:silent-error-handling // процесс завершился или его окружение недоступно
		return
	}
	for _, e := range strings.Split(string(b), "\x00") {
		k, v, ok := strings.Cut(e, "=")
		if !ok {
			continue
		}
		switch k {
		case "CLAUDE_CODE_SESSION_ID":
			if out.SessionID == "" {
				out.SessionID = v
			}
		case "WORKER_JOB":
			if out.Job == "" {
				out.Job = v
			}
		}
	}
}
