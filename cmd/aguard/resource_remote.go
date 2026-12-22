package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/aiseeq/aguard/internal/cpuwatch"
	"github.com/aiseeq/aguard/internal/resourcedays"
)

// Append to the first load request only. Even a failed collector leaves the
// regular response, including underload and its final ##end, intact.
const remoteResources = `
echo '##resources/v1'
python3 -B - <<'PY' || :
import json, os
from pathlib import Path

root = Path('/sys/fs/cgroup')
block = Path('/sys/block')
runtime = Path(os.getenv('XDG_RUNTIME_DIR') or '/run/user/'+str(os.getuid()))
def optional(path):
    try:
        return path.read_text()
    except FileNotFoundError:
        return None

def stack(disk):
    ids = [disk.joinpath('dev').read_text().strip()]
    pending = [disk] + [p.parent for p in disk.glob('*/partition')]
    while pending:
        for holder in sorted((pending.pop() / 'holders').iterdir()):
            dev = (holder / 'dev').read_text().strip()
            if dev not in ids:
                ids.append(dev)
                pending.append(holder)
    return ids

try:
    disks = [stack(d) for d in sorted(block.iterdir()) if (d/'device').exists()]
except OSError:
    disks = []
groups, hints = {}, {}
def visit(path, key):
    try:
        inode = path.stat().st_ino
        group = dict(Inode=inode, CPU=(path/'cpu.stat').read_text(),
                     RAM=optional(path/'memory.current'), IO=optional(path/'io.stat'))
        unit = path.name
        if unit.startswith('graft-heavy-') and unit.endswith('.scope'):
            kind = optional(runtime/'graft/heavy'/unit) or ''
            pid = unit[len('graft-heavy-'):-len('.scope')]
            repo = ''
            if pid.isdigit() and optional(Path('/proc/'+pid+'/cgroup')) == '0::'+key+'\n':
                cwd = Path(os.path.realpath('/proc/'+pid+'/cwd'))
                for p in [cwd, *cwd.parents]:
                    if p.parent == Path.home()/'.cache/worktrees':
                        repo = p.name
                        break
                    if not repo and (p/'.git').exists():
                        repo = p.name
            hints[key] = dict(Kind=kind.strip(), Repo=repo)
        if unit.startswith('worker-') and unit.endswith('.scope'):
            data = optional(runtime/'systemd/transient'/unit) or ''
            for line in data.splitlines():
                if line.startswith('Description=worker job '):
                    hints[key] = dict(Description=line.split('=',1)[1])
                    break
        if path.stat().st_ino != inode:
            return
        groups[key] = group
        with os.scandir(path) as entries:
            for e in entries:
                if e.is_dir(follow_symlinks=False):
                    visit(path/e.name, key.rstrip('/')+'/'+e.name)
    except FileNotFoundError:
        if path == root:
            raise

boot = Path('/proc/sys/kernel/random/boot_id').read_text().strip()
with open('/proc/stat') as f:
    stat = f.readline()
visit(root, '/')
print(json.dumps(dict(Boot=boot,Stat=stat,Disks=disks,Groups=groups,Hints=hints),separators=(',',':')))
print('##resources/end')
PY
`

type resourceHint struct{ Kind, Repo, Description string }

func (a *app) cpuScript(host string, tasks bool) string {
	if a.resources != nil && host == "pc" && !tasks {
		return cpuwatch.RemoteScript + remoteResources
	}
	return cpuwatch.RemoteScript
}

func (a *app) resourceResponse(host string, tasks bool, raw []byte, sshErr error) ([]byte, error) {
	if a.resources == nil || host != "pc" || tasks {
		return raw, sshErr
	}
	end := []byte("\n##end\n")
	i := bytes.Index(raw, end)
	if i < 0 {
		return raw, sshErr
	}
	i += len(end)
	if sshErr == nil {
		sshErr = a.resources.parsePC(raw[i:])
		if sshErr == nil && len(a.resources.pc.Disks) == 0 {
			a.warn("resources", "PC без счётчиков физических дисков")
		}
	}
	if sshErr != nil {
		a.warn("resources", "пропуск PC", "err", sshErr)
	}
	return raw[:i], nil
}

func (m *resourceMonitor) parsePC(section []byte) error {
	body, ok := bytes.CutPrefix(section, []byte("##resources/v1\n"))
	data, complete := bytes.CutSuffix(body, []byte("\n##resources/end\n"))
	if !ok || !complete {
		return errors.New("нет полной секции ресурсов")
	}
	var wire struct {
		resourcedays.Raw
		Hints map[string]resourceHint
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return fmt.Errorf("ресурсы PC: %w", err)
	}
	s, err := wire.Parse()
	if err != nil {
		return err
	}
	m.pc, m.hints = &s, wire.Hints
	return nil
}
