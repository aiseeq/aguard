package track

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/aiseeq/aguard/internal/record"
	"github.com/aiseeq/aguard/internal/unitname"
	"github.com/aiseeq/akit/v2/proc"
	"golang.org/x/sys/unix"
)

// remoteOwner only reads a PID when its recorded start time still matches.
func (r *Resolver) remoteOwner(o *record.Owner) *record.Remote {
	var out record.Remote
	cg := o.Proc.Cgroup
	links := append([]record.Link{{Pid: o.Proc.Pid, Comm: o.Proc.Comm, Start: o.Proc.Start}}, o.Chain...)
	for _, link := range links {
		if link.Start == "" {
			continue
		}
		st, err := proc.ReadStat("/proc", link.Pid)
		if err != nil { //nolint:silent-error-handling // процесс мог завершиться после разбора цепочки
			continue
		}
		if st.Start != link.Start {
			continue
		}
		base := filepath.Join("/proc", strconv.Itoa(link.Pid))
		seen, linkCg := out, cg
		readRemoteEnvironment(base, &seen)
		if seen.Root == "" {
			if cwd, err := os.Readlink(filepath.Join(base, "cwd")); err == nil {
				seen.Root = remoteGitRoot(cwd)
			}
		}
		if linkCg == "" {
			if path, err := readCgroup(link.Pid); err == nil {
				linkCg = path
			}
		}
		// Пока читали, процесс мог завершиться, а номер — достаться другому: берём прочитанное, только если это всё ещё он.
		st, err = proc.ReadStat("/proc", link.Pid)
		if err != nil { //nolint:silent-error-handling // процесс завершился, пока его читали
			continue
		}
		if st.Start != link.Start {
			continue
		}
		out, cg = seen, linkCg
	}
	if cg != "" && len(r.cgPaths) < 50000 {
		var st unix.Stat_t
		if unix.Stat(filepath.Join("/sys/fs/cgroup", cg), &st) == nil {
			r.cgPaths[st.Ino] = cg
		}
	}
	r.remoteScopeData(cg, &out)
	if out == (record.Remote{}) {
		return nil
	}
	return &out
}

func (r *Resolver) remoteScopeData(cg string, result *record.Remote) {
	out := *result
	scopes := strings.Split(cg, "/")
	// Признаки ушедшего процесса помним только по scope одной задачи. session-N.scope общий: через одно соединение ssh
	// в нём идут команды всех сессий ноутбука, и по нему запись досталась бы чужому мастеру.
	ownScope := ""
	runtime := record.RuntimeDir()
	for _, scope := range scopes {
		if !strings.HasSuffix(scope, ".scope") {
			continue
		}
		cached := r.remoteScopes[scope]
		if b, err := os.ReadFile(filepath.Join(runtime, "systemd/transient", scope)); err == nil {
			for line := range strings.SplitSeq(string(b), "\n") {
				if v, ok := strings.CutPrefix(line, "Description="); ok && (strings.HasPrefix(v, "worker job ") || strings.HasPrefix(v, "worker pc ")) {
					cached.Scope = unitname.Description(v)
					break
				}
			}
		}
		if proc.ParseUnitName(scope).Kind == proc.UnitGraftHeavy {
			if b, err := os.ReadFile(filepath.Join(runtime, "graft/heavy", scope)); err == nil {
				cached.GraftKind = strings.ReplaceAll(strings.ReplaceAll(string(b), "\n", " "), "\t", " ")
			}
		}
		if cached.Scope != "" {
			out.Scope = cached.Scope
		}
		if cached.GraftKind != "" {
			out.GraftKind = cached.GraftKind
		}
		if cached.Scope != "" || cached.GraftKind != "" {
			if r.remoteScopes == nil || len(r.remoteScopes) >= 4096 {
				r.remoteScopes = make(map[string]record.Remote)
			}
			r.remoteScopes[scope] = cached
			ownScope = scope
		}
	}
	r.rememberRemote(ownScope, &out)
	*result = out
}

func (r *Resolver) rememberRemote(scope string, out *record.Remote) {
	if scope == "" {
		return
	}
	cached := r.remoteScopes[scope]
	if out.SessionID == "" {
		out.SessionID = cached.SessionID
	}
	if out.Job == "" {
		out.Job = cached.Job
	}
	if out.Root == "" {
		out.Root = cached.Root
	}
	if *out == (record.Remote{}) {
		return
	}
	if r.remoteScopes == nil || len(r.remoteScopes) >= 4096 {
		r.remoteScopes = make(map[string]record.Remote)
	}
	r.remoteScopes[scope] = *out
}

func remoteGitRoot(dir string) string {
	if !filepath.IsAbs(dir) {
		return ""
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
			return dir
		}
		if dir == "/" {
			return ""
		}
		dir = filepath.Dir(dir)
	}
}
