package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/aiseeq/aguard/internal/cpuwatch"
	"github.com/aiseeq/aguard/internal/resourcedays"
	"github.com/aiseeq/aguard/internal/unitname"
)

// Append to the first load request only. Even a failed collector leaves the
// regular response, including underload and its final ##end, intact.
const remoteResources = `
echo '##resources/v1'
python3 -B - <<'PY' || :
import json, os, subprocess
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
groups, hints, containers = {}, {}, {}
known = set('KNOWN_CONTAINERS'.split())
def visit(path, key):
    try:
        inode = path.stat().st_ino
        group = dict(Inode=inode, CPU=(path/'cpu.stat').read_text(),
                     RAM=optional(path/'memory.current'), IO=optional(path/'io.stat'))
        unit = path.name
        if unit.startswith('graft-heavy-') and unit.endswith('.scope'):
            kind = optional(runtime/'graft/heavy'/unit) or ''
            pid = unit[len('graft-heavy-'):-len('.scope')]
            cwd, root = '', ''
            if pid.isdigit() and optional(Path('/proc/'+pid+'/cgroup')) == '0::'+key+'\n':
                cwd = os.path.realpath('/proc/'+pid+'/cwd')
                for p in [Path(cwd), *Path(cwd).parents]:
                    if (p/'.git').exists():
                        root = str(p)
                        break
            hints[key] = dict(Kind=kind.strip(), Cwd=cwd, Root=root)
        if unit.startswith('docker-') and unit.endswith('.scope'):
            containers[unit[len('docker-'):-len('.scope')]] = ''
        if unit.startswith('worker-') and unit.endswith('.scope'):
            data = optional(runtime/'systemd/transient'/unit) or ''
            for line in data.splitlines():
                if line.startswith(('Description=worker job ', 'Description=worker pc tree=')):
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
if containers.keys() - known:
    try:
        ps = subprocess.run(['docker', 'ps', '--no-trunc', '--format', '{{.ID}} {{.Names}}'], capture_output=True, text=True, timeout=5, check=True)
        containers = dict(line.split(' ', 1) for line in ps.stdout.splitlines())
    except (OSError, subprocess.SubprocessError, ValueError) as e:
        containers = dict(error=type(e).__name__)
else:
    containers = {}
ended, ended_error = '', ''
try:
    ended = subprocess.run(['journalctl', *'ENDED_ARGS'.split()], capture_output=True, text=True, timeout=5, check=True).stdout
except (OSError, subprocess.SubprocessError, ValueError) as e:
    ended_error = type(e).__name__
print(json.dumps(dict(Boot=boot,Stat=stat,Disks=disks,Groups=groups,Hints=hints,Containers=containers,Ended=ended,EndedError=ended_error),separators=(',',':')))
print('##resources/end')
PY
`

type resourceHint struct{ Kind, Cwd, Root, Description string }

func (a *app) cpuScript(host string, tasks bool) string {
	if a.resources != nil && host == "pc" && !tasks {
		known := slices.Sorted(maps.Keys(a.resources.containers[host]))
		return cpuwatch.RemoteScript + strings.NewReplacer("KNOWN_CONTAINERS", strings.Join(known, " "),
			"ENDED_ARGS", strings.Join(resourcedays.EndedArgs, " ")).Replace(remoteResources)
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
		sshErr = a.resources.parsePC(raw[i:], a.warnResources)
		if sshErr == nil && len(a.resources.pc.Disks) == 0 {
			a.warn("resources", "PC без счётчиков физических дисков")
		}
	}
	if sshErr != nil {
		a.warn("resources", "пропуск PC", "err", sshErr)
	}
	return raw[:i], nil
}

func (m *resourceMonitor) parsePC(section []byte, warn func(string, error)) error {
	body, ok := bytes.CutPrefix(section, []byte("##resources/v1\n"))
	data, complete := bytes.CutSuffix(body, []byte("\n##resources/end\n"))
	if !ok || !complete {
		return errors.New("нет полной секции ресурсов")
	}
	var wire struct {
		resourcedays.Raw
		Hints      map[string]resourceHint
		Containers map[string]string // только если в снимке есть новый id
		EndedError string
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return fmt.Errorf("ресурсы PC: %w", err)
	}
	if wire.EndedError != "" {
		warn("итоги закрытых областей PC", errors.New(wire.EndedError))
	}
	s, err := wire.Parse()
	if err != nil {
		return err
	}
	if wire.Hints == nil {
		wire.Hints = map[string]resourceHint{}
	}
	for path, hint := range wire.Hints {
		hint.Description = unitname.Description(hint.Description)
		wire.Hints[path] = hint
	}
	for unit, end := range s.Ended { // ключ без пути: области, прожившей меньше шага, в дереве не было
		wire.Hints[unit] = resourceHint{Description: end.Description}
	}
	m.pc, m.hints = &s, wire.Hints
	m.nameContainers("pc", s, func() (map[string]string, error) {
		if e := wire.Containers["error"]; e != "" {
			return nil, fmt.Errorf("docker ps: %s", e)
		}
		return wire.Containers, nil
	}, warn)
	return nil
}
