package prune

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/aiseeq/aguard/internal/mounts"
	"golang.org/x/sys/unix"
)

type Inode struct {
	Dev     uint64
	Ino     uint64
	MountID uint64
}

type inodeKey struct {
	Dev uint64
	Ino uint64
}

var errMountIDUnknown = errors.New("mount ID is absent from mountinfo")

type procTargets struct {
	Inodes       map[inodeKey]struct{}
	MountDevices map[uint64]uint64
	// Unmapped — номера inode, чьё устройство неизвестно: раздел отцеплен и ни в одном mountinfo его нет (pasta от
	// podman отцепляет корень и держит так свой exe). Запись с таким номером занята на любом устройстве: случайное
	// совпадение лишь оставит её до следующего прохода.
	Unmapped map[uint64]struct{}
	// Sockets — имена файлов unix-сокетов таких процессов: путь привязки идёт от их корня, номера inode файла ядро не даёт.
	Sockets map[string]struct{}
	// HeldMounts — папки внутри scopeRoot, подключённые куда-то процессом любого пользователя: в контейнере docker он чужой.
	HeldMounts map[string]struct{}
}

func statxInode(path string) (Inode, error) {
	var st unix.Statx_t
	if err := unix.Statx(unix.AT_FDCWD, path, unix.AT_SYMLINK_NOFOLLOW, unix.STATX_INO|unix.STATX_MNT_ID|unix.STATX_BASIC_STATS, &st); err != nil {
		return Inode{}, fmt.Errorf("statx %s: %w", path, err)
	}
	return Inode{Dev: unix.Mkdev(st.Dev_major, st.Dev_minor), Ino: st.Ino, MountID: st.Mnt_id}, nil
}

// O_PATH follows procfs magic links without invoking filesystem operations on
// the target. proc_cwd_link() in fs/proc/base.c returns the target path through
// nd_jump_link(), so lookup does not call getattr on a potentially stalled FUSE.
var openProcPath = func(path string) (int, error) {
	fd, err := unix.Open(path, unix.O_PATH|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, fmt.Errorf("open O_PATH %s: %w", path, err)
	}
	return fd, nil
}

var readProcDir = os.ReadDir
var readProcFile = os.ReadFile
var readProcLink = os.Readlink
var openMountInfo = os.Open
var readSelfFDInfo = func(fd int) ([]byte, error) {
	return readProcFile(filepath.Join("/proc/self/fdinfo", strconv.Itoa(fd)))
}

// openProcTarget returns only the inode and the descriptor's mount ID. The
// caller resolves that ID through the target process's mountinfo.
var openProcTarget = func(path string) (Inode, error) {
	fd, err := openProcPath(path)
	if err != nil {
		return Inode{}, err
	}
	defer unix.Close(fd)
	data, err := readSelfFDInfo(fd)
	if err != nil {
		return Inode{}, fmt.Errorf("read /proc/self/fdinfo/%d: %w", fd, err)
	}
	mountID, inode, err := parseFDInfo(data)
	if err != nil {
		return Inode{}, fmt.Errorf("parse /proc/self/fdinfo/%d: %w", fd, err)
	}
	return Inode{Ino: inode, MountID: mountID}, nil
}

func statChangeTime(info os.FileInfo) time.Time {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return info.ModTime()
	}
	return time.Unix(st.Ctim.Sec, st.Ctim.Nsec)
}

func collectProcTargets(ctx context.Context, procRoot, scopeRoot string, uid int, yield func(context.Context) error) (procTargets, error) {
	if procRoot == "" {
		procRoot = "/proc"
	}
	targets := procTargets{Inodes: map[inodeKey]struct{}{}, MountDevices: map[uint64]uint64{}, Unmapped: map[uint64]struct{}{}, Sockets: map[string]struct{}{}, HeldMounts: map[string]struct{}{}}
	selfMountInfo := filepath.Join(procRoot, "self", "mountinfo")
	self, err := readMounts(ctx, selfMountInfo, yield)
	if err != nil {
		return targets, err
	}
	targets.MountDevices = mountDevices(self)
	scope, ok := mounts.Holding(self, scopeRoot)
	if !ok {
		return targets, fmt.Errorf("%s: %s is on no mount", selfMountInfo, scopeRoot)
	}
	paths := map[string]struct{}{}
	procs, err := os.ReadDir(procRoot)
	if err != nil {
		return targets, fmt.Errorf("read %s: %w", procRoot, err)
	}
	for _, proc := range procs {
		_, err := strconv.Atoi(proc.Name())
		if err != nil || !proc.IsDir() {
			continue
		}
		if err := Yield(ctx, yield); err != nil {
			return targets, err
		}
		base := filepath.Join(procRoot, proc.Name())
		status, err := readProcFile(filepath.Join(base, "status"))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return targets, fmt.Errorf("read process status %s: %w", base, err)
		}
		processUID, err := statusUID(status)
		if err != nil {
			return targets, fmt.Errorf("read process uid %s: %w", base, err)
		}
		table, alive, err := processMounts(ctx, base, yield)
		if err != nil {
			return targets, err
		}
		addHeldMounts(table, scope, scopeRoot, targets.HeldMounts)
		if !alive || processUID != uid {
			continue
		}
		if err := collectProcessTargets(ctx, base, scopeRoot, targets, paths, mountDevices(table), yield); err != nil {
			return targets, err
		}
	}
	if err := collectUnixSocketPaths(ctx, filepath.Join(procRoot, "net", "unix"), scopeRoot, paths, yield); err != nil {
		return targets, err
	}
	if err := statScopedPaths(ctx, paths, targets, yield); err != nil {
		return targets, err
	}
	return targets, nil
}

// processExited — процесс исчез или все его потоки (/proc/<pid>/task/*) в State Z (зомби) или X (умер).
// Смотрятся все потоки: главный поток после pthread_exit — зомби, а живые потоки держат общую таблицу файлов.
// Любая другая ошибка чтения возвращается: вызывающий оставляет сомнение и пишет её в причину.
func processExited(base string) (bool, error) {
	tasks, err := readProcDir(filepath.Join(base, "task"))
	if gone(err) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("read threads %s: %w", base, err)
	}
	for _, t := range tasks {
		exited, err := taskExited(filepath.Join(base, "task", t.Name(), "status"))
		if gone(err) {
			continue
		}
		if err != nil {
			return false, fmt.Errorf("read thread %s/task/%s: %w", base, t.Name(), err)
		}
		if !exited {
			return false, nil
		}
	}
	return true, nil
}

// processSurelyExited — processExited в двух проходах подряд (гонка exec и нового потока, см. collectProcessTargets).
func processSurelyExited(base string) (bool, error) {
	for range 2 {
		if exited, err := processExited(base); err != nil || !exited {
			return false, err
		}
	}
	return true, nil
}

func gone(err error) bool { return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ESRCH) }

func taskExited(statusPath string) (bool, error) {
	status, err := readProcFile(statusPath)
	if err != nil {
		return false, err
	}
	for line := range strings.SplitSeq(string(status), "\n") {
		if state, ok := strings.CutPrefix(line, "State:"); ok {
			state = strings.TrimSpace(state)
			return strings.HasPrefix(state, "Z") || strings.HasPrefix(state, "X"), nil
		}
	}
	return false, errors.New("state field is missing")
}

func statusUID(status []byte) (int, error) {
	for line := range strings.SplitSeq(string(status), "\n") {
		if !strings.HasPrefix(line, "Uid:") {
			continue
		}
		fields := strings.Fields(strings.TrimPrefix(line, "Uid:"))
		if len(fields) != 4 {
			return 0, errors.New("malformed Uid field")
		}
		uid, err := strconv.Atoi(fields[0])
		if err != nil {
			return 0, fmt.Errorf("parse real uid: %w", err)
		}
		return uid, nil
	}
	return 0, errors.New("uid field is missing")
}

// processMounts — таблица монтирования процесса; alive=false — процесса уже нет.
func processMounts(ctx context.Context, base string, yield func(context.Context) error) (table []mounts.Mount, alive bool, err error) {
	table, err = readMounts(ctx, filepath.Join(base, "mountinfo"), yield)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	if errors.Is(err, syscall.EINVAL) {
		exited, xerr := processSurelyExited(base)
		if xerr != nil {
			return nil, false, fmt.Errorf("read process mountinfo %s: %w; %w", base, err, xerr)
		}
		if !exited {
			return nil, false, fmt.Errorf("read process mountinfo %s: %w", base, err)
		}
		// Ядро отдаёт EINVAL на mountinfo (fs/proc_namespace.c, mounts_open_common), когда задачи нет или у главного
		// потока nsproxy уже NULL: в do_exit exit_files и exit_fs идут раньше exit_nsproxy_namespaces (v7.2).
		// Держать запись такому процессу нечем, если завершились все потоки. Проверка дважды: между чтением task/
		// и status поток может сделать exec (de_thread меняет tid с главным) или породить новый поток — второй
		// проход тогда видит живой поток.
		// Случай 23.11 02:16: один такой pid сделал «сомнением» все 20 созревших записей вне claude-1000.
		return nil, false, nil
	}
	if isProcInvisible(err) {
		// cwd/root/exe resolution may still use the daemon's mountinfo. FD
		// entries require the process's own mountinfo and will be skipped below.
		return nil, true, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("read process mountinfo %s: %w", base, err)
	}
	return table, true, nil
}

// addHeldMounts — папки внутри scopeRoot, которые таблица подключает куда-то (bind): контейнер работает в папке, даже
// когда ни один процесс не держит в ней файла. scope — монтирование службы, на котором лежит scopeRoot. Подключение
// самой scopeRoot или папки выше записей не держит (mountHeld): иначе уборка встала бы целиком.
func addHeldMounts(table []mounts.Mount, scope mounts.Mount, scopeRoot string, held map[string]struct{}) {
	rel, _ := mounts.Below(scope.Point, scopeRoot)
	root := filepath.Join(scope.Root, rel)
	for _, m := range table {
		if inside, ok := mounts.Below(root, m.Root); ok && m.Dev == scope.Dev {
			held[filepath.Join(scopeRoot, inside)] = struct{}{}
		}
	}
}

func collectProcessTargets(ctx context.Context, base, scopeRoot string, targets procTargets, paths map[string]struct{}, processDevices map[uint64]uint64, yield func(context.Context) error) error {
	own := targets
	own.Unmapped = map[uint64]struct{}{}
	for _, name := range []string{"cwd", "root", "exe"} {
		if err := addProcTarget(ctx, filepath.Join(base, name), own, processDevices, targets.MountDevices, yield); err != nil {
			return err
		}
	}
	sockets, err := collectFDTargets(ctx, base, scopeRoot, processDevices, targets.MountDevices, targets, yield)
	if err != nil {
		return err
	}
	tasks := filepath.Join(base, "task")
	entries, err := os.ReadDir(tasks)
	if err != nil && !errors.Is(err, fs.ErrNotExist) && !isProcInvisible(err) {
		return fmt.Errorf("read process tasks %s: %w", tasks, err)
	}
	for _, task := range entries {
		if _, err := strconv.Atoi(task.Name()); err != nil || !task.IsDir() {
			continue
		}
		if err := addProcTarget(ctx, filepath.Join(tasks, task.Name(), "cwd"), own, processDevices, targets.MountDevices, yield); err != nil {
			return err
		}
	}
	if len(own.Unmapped) == 0 {
		return collectMapPaths(ctx, filepath.Join(base, "maps"), scopeRoot, paths, nil, yield)
	}
	// Процесс живёт на отцепленном разделе: пути его отображений и сокетов идут от чужого корня, и scopeRoot их не узнаёт.
	maps.Copy(targets.Unmapped, own.Unmapped)
	if err := collectSocketNames(ctx, filepath.Join(base, "net", "unix"), sockets, targets.Sockets, yield); err != nil {
		return err
	}
	return collectMapPaths(ctx, filepath.Join(base, "maps"), scopeRoot, paths, targets.Unmapped, yield)
}

func addProcTarget(ctx context.Context, procPath string, targets procTargets, processDevices, selfDevices map[uint64]uint64, yield func(context.Context) error) error {
	if err := Yield(ctx, yield); err != nil {
		return err
	}
	id, err := openProcTarget(procPath)
	if errors.Is(err, fs.ErrNotExist) || isProcInvisible(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("open process target %s: %w", procPath, err)
	}
	dev, ok := processDevices[id.MountID]
	if !ok {
		dev, ok = selfDevices[id.MountID]
	}
	if !ok {
		targets.Unmapped[id.Ino] = struct{}{}
		return nil
	}
	targets.Inodes[inodeKey{Dev: dev, Ino: id.Ino}] = struct{}{}
	return nil
}

// kernelFile — память ядра под видом файла (memfd, dmabuf): в папке её быть не может, а номеров у браузера сотни.
func kernelFile(target string) bool {
	return strings.HasPrefix(target, "/memfd:") && strings.HasSuffix(target, " (deleted)") || strings.HasPrefix(target, "/dmabuf:")
}

// collectFDTargets — открытые файлы процесса; sockets — номера его сокетов, как в столбце Inode таблицы net/unix.
func collectFDTargets(ctx context.Context, base, scopeRoot string, processDevices, selfDevices map[uint64]uint64, targets procTargets, yield func(context.Context) error) (sockets map[string]struct{}, retErr error) {
	fdDir := filepath.Join(base, "fd")
	entries, err := readProcDir(fdDir)
	if errors.Is(err, fs.ErrNotExist) || isProcInvisible(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read process links %s: %w", fdDir, err)
	}
	sockets = map[string]struct{}{}
	for _, entry := range entries {
		if err := Yield(ctx, yield); err != nil {
			return nil, err
		}
		fdInfoPath := filepath.Join(base, "fdinfo", entry.Name())
		data, err := readProcFile(fdInfoPath)
		if errors.Is(err, fs.ErrNotExist) || isProcInvisible(err) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("read process fdinfo %s: %w", fdInfoPath, err)
		}
		mountID, inode, err := parseFDInfo(data)
		if err != nil {
			return nil, fmt.Errorf("parse process fdinfo %s: %w", fdInfoPath, err)
		}
		dev, ok := processDevices[mountID]
		if !ok {
			dev, ok = selfDevices[mountID]
		}
		if !ok {
			fdPath := filepath.Join(fdDir, entry.Name())
			// With no mountinfo mapping, only a readable path in the pruned tree
			// can be a target. An unreadable link has no path to compare.
			target, _ := readProcLink(fdPath) //nolint:ignored-error // an unreadable link has no scoped path to protect
			if number, ok := strings.CutPrefix(target, "socket:["); ok {
				sockets[strings.TrimSuffix(number, "]")] = struct{}{}
				continue
			}
			if kernelFile(target) {
				continue
			}
			target = strings.TrimSuffix(target, " (deleted)")
			within, err := pathWithinRoot(scopeRoot, target)
			if err != nil {
				return nil, fmt.Errorf("resolve process fd path %s: %w", fdPath, err)
			}
			if !within {
				if strings.HasPrefix(target, "/") { // у отцепленного раздела путь начинается с его корня, а не с "/" хоста
					targets.Unmapped[inode] = struct{}{}
				}
				continue
			}
			return nil, fmt.Errorf("mount ID %d for process fd %s (%s) is absent from process and self mountinfo: %w", mountID, fdPath, target, errMountIDUnknown)
		}
		targets.Inodes[inodeKey{Dev: dev, Ino: inode}] = struct{}{}
	}
	return sockets, nil
}

func parseFDInfo(data []byte) (mountID uint64, inode uint64, retErr error) {
	var haveMount, haveInode bool
	for line := range strings.SplitSeq(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		switch fields[0] {
		case "mnt_id:":
			parsed, err := strconv.ParseUint(fields[1], 10, 64)
			if err != nil {
				return 0, 0, fmt.Errorf("parse mnt_id: %w", err)
			}
			mountID, haveMount = parsed, true
		case "ino:":
			parsed, err := strconv.ParseUint(fields[1], 10, 64)
			if err != nil {
				return 0, 0, fmt.Errorf("parse ino: %w", err)
			}
			inode, haveInode = parsed, true
		}
	}
	if !haveMount || !haveInode {
		return 0, 0, errors.New("mnt_id or ino field is missing")
	}
	return mountID, inode, nil
}

func readMounts(ctx context.Context, path string, yield func(context.Context) error) ([]mounts.Mount, error) {
	f, err := openMountInfo(path)
	if err != nil {
		return nil, fmt.Errorf("open mountinfo %s: %w", path, err)
	}
	defer f.Close()
	var table []mounts.Mount
	s := bufio.NewScanner(f)
	s.Buffer(nil, 1<<20) // у overlay с десятками слоёв строка длиннее обычного предела
	for s.Scan() {
		if err := Yield(ctx, yield); err != nil {
			return nil, err
		}
		m, err := mounts.Parse(s.Text())
		if err != nil {
			return nil, err
		}
		table = append(table, m)
	}
	if err := s.Err(); err != nil {
		return nil, fmt.Errorf("read mountinfo %s: %w", path, err)
	}
	return table, nil
}

func mountDevices(table []mounts.Mount) map[uint64]uint64 {
	devices := make(map[uint64]uint64, len(table))
	for _, m := range table {
		devices[m.ID] = m.Dev
	}
	return devices
}

// collectMapPaths — отображённые файлы: пути внутри scopeRoot, а при unmapped не nil — номера inode всех файлов.
func collectMapPaths(ctx context.Context, mapsPath, scopeRoot string, paths map[string]struct{}, unmapped map[uint64]struct{}, yield func(context.Context) error) error {
	f, err := os.Open(mapsPath)
	if errors.Is(err, fs.ErrNotExist) || unmapped == nil && isProcInvisible(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("open process maps %s: %w", mapsPath, err)
	}
	defer f.Close()
	s := bufio.NewScanner(f)
	s.Buffer(make([]byte, 4096), 1024*1024)
	for s.Scan() {
		if err := Yield(ctx, yield); err != nil {
			return err
		}
		fields := strings.Fields(s.Text())
		if len(fields) < 6 {
			continue
		}
		name := strings.Join(fields[5:], " ")
		if !strings.HasPrefix(name, "/") {
			continue
		}
		if unmapped != nil && !kernelFile(name) {
			inode, err := strconv.ParseUint(fields[4], 10, 64)
			if err != nil {
				return fmt.Errorf("parse inode in process maps %s: %w", mapsPath, err)
			}
			unmapped[inode] = struct{}{}
		}
		name = decodeProcPath(strings.TrimSuffix(name, " (deleted)"))
		within, err := pathWithinRoot(scopeRoot, name)
		if err != nil {
			return fmt.Errorf("resolve mapped path %s: %w", name, err)
		}
		if within {
			paths[name] = struct{}{}
		}
	}
	if err := s.Err(); err != nil {
		if unmapped == nil && isProcInvisible(err) {
			return nil
		}
		return fmt.Errorf("read process maps %s: %w", mapsPath, err)
	}
	return nil
}

// collectSocketNames — имена файлов, к которым привязаны сокеты процесса; таблица своя у каждого сетевого пространства.
func collectSocketNames(ctx context.Context, tablePath string, sockets, names map[string]struct{}, yield func(context.Context) error) error {
	if len(sockets) == 0 {
		return nil
	}
	err := eachUnixSocket(ctx, tablePath, yield, func(inode, name string) error {
		if _, own := sockets[inode]; own && !strings.HasPrefix(name, "@") {
			names[filepath.Base(name)] = struct{}{}
		}
		return nil
	})
	if errors.Is(err, fs.ErrNotExist) { // процесс завершился
		return nil
	}
	return err
}

func collectUnixSocketPaths(ctx context.Context, tablePath, scopeRoot string, paths map[string]struct{}, yield func(context.Context) error) error {
	return eachUnixSocket(ctx, tablePath, yield, func(_, name string) error {
		within, err := pathWithinRoot(scopeRoot, name)
		if err != nil {
			return fmt.Errorf("resolve unix socket path %s: %w", name, err)
		}
		if within {
			paths[name] = struct{}{}
		}
		return nil
	})
}

// eachUnixSocket — строки таблицы net/unix с именем: номер сокета и путь привязки.
func eachUnixSocket(ctx context.Context, tablePath string, yield func(context.Context) error, visit func(inode, name string) error) error {
	f, err := os.Open(tablePath)
	if err != nil {
		return fmt.Errorf("open unix sockets %s: %w", tablePath, err)
	}
	defer f.Close()
	s := bufio.NewScanner(f)
	for s.Scan() {
		if err := Yield(ctx, yield); err != nil {
			return err
		}
		fields := strings.Fields(s.Text())
		if len(fields) < 8 || fields[0] == "Num" {
			continue
		}
		if err := visit(fields[6], decodeProcPath(strings.TrimSuffix(strings.Join(fields[7:], " "), " (deleted)"))); err != nil {
			return err
		}
	}
	if err := s.Err(); err != nil {
		return fmt.Errorf("read unix sockets %s: %w", tablePath, err)
	}
	return nil
}

func statScopedPaths(ctx context.Context, paths map[string]struct{}, targets procTargets, yield func(context.Context) error) error {
	for path := range paths {
		if err := Yield(ctx, yield); err != nil {
			return err
		}
		id, err := openProcTarget(path)
		if errors.Is(err, fs.ErrNotExist) || isProcInvisible(err) {
			continue
		}
		if err != nil {
			return fmt.Errorf("open scoped proc path %s: %w", path, err)
		}
		dev, ok := targets.MountDevices[id.MountID]
		if !ok {
			return fmt.Errorf("mount ID %d for scoped proc path %s is absent from self mountinfo: %w", id.MountID, path, errMountIDUnknown)
		}
		targets.Inodes[inodeKey{Dev: dev, Ino: id.Ino}] = struct{}{}
	}
	return nil
}

func pathWithinRoot(root, path string) (bool, error) {
	if root == "" || !filepath.IsAbs(path) {
		return false, nil
	}
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return false, fmt.Errorf("resolve root %s: %w", root, err)
	}
	pathAbs, err := filepath.Abs(path)
	if err != nil {
		return false, fmt.Errorf("resolve path %s: %w", path, err)
	}
	rel, err := filepath.Rel(filepath.Clean(rootAbs), filepath.Clean(pathAbs))
	if err != nil {
		return false, fmt.Errorf("relativize %s under %s: %w", pathAbs, rootAbs, err)
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)), nil
}

func isProcInvisible(err error) bool {
	return errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.EPERM)
}

func decodeProcPath(path string) string {
	r := strings.NewReplacer("\\040", " ", "\\011", "\t", "\\012", "\n", "\\134", "\\")
	return r.Replace(path)
}

// Yield checks cancellation and invokes the optional machine-yield callback.
func Yield(ctx context.Context, yield func(context.Context) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if yield != nil {
		return yield(ctx)
	}
	return nil
}
