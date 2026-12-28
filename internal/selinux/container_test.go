package selinux

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/cpuwatch"
)

func containerLabel(level string) string { return "system_u:object_r:container_file_t:" + level }

func TestDenialLevels(t *testing.T) {
	for _, tc := range []struct{ source, target, want string }{
		{"system_u:system_r:postgresql_t:s0", containerLabel("s0:c1022,c1023"), "s0:c1022,c1023"},
		{"system_u:system_r:container_t:s0:c1,c2", "unconfined_u:object_r:cache_home_t:s0", "s0:c1,c2"},
		{"system_u:system_r:container_t:s0:c1,c2", containerLabel("s0:c3,c4"), "s0:c3,c4 s0:c1,c2"},
		{"system_u:system_r:container_t:s0:c1,c2", containerLabel("s0:c1,c2"), "s0:c1,c2"},
		{"system_u:system_r:postgresql_t:s0", containerLabel("s0"), ""},
		{"system_u:system_r:syslogd_t:s0", "system_u:system_r:container_t:s0:c1,c2", ""},
		{"system_u:system_r:container_t:s0:c3,c4", "system_u:system_r:container_t:s0:c1,c2", "s0:c3,c4"},
		{"system_u:system_r:svirt_t:s0:c1,c2", "system_u:object_r:tmpfs_t:s0", ""},
		{"unconfined_u:unconfined_r:unconfined_t:s0-s0:c0.c1023", containerLabel("s0:c3,c4"), ""},
	} {
		d := Denial{SContext: tc.source, TContext: tc.target}
		if got := strings.Join(d.Levels(), " "); got != tc.want {
			t.Errorf("%s → %s: %q, ждали %q", tc.source, tc.target, got, tc.want)
		}
	}
}

// Подходят контейнеры обеих меток — виноват созданный позже: он и сменил метку или пришёл к чужим файлам.
func TestBlameTakesLaterContainer(t *testing.T) {
	cg := agents + sessionUnit
	f := fakeFinder(t, session(fakeProc{pid: 104, ppid: 101, sid: 101, start: 1500, comm: "docker", cgroup: cg, args: "docker\x00run\x00-v\x00/srv:/srv\x00img"})...)
	old := Container{ID: "a", Name: "shop-pg", Image: "pg", Created: at(100), Running: true, MountLabel: containerLabel("s0:c3,c4")}
	run := Container{ID: "b", Name: "box", Image: "img", Cmd: []string{"из", "образа"}, Created: at(1600), Running: true, ProcessLabel: "system_u:system_r:container_t:s0:c1,c2"}
	d := Denial{PID: 700, Comm: "find", SContext: "system_u:system_r:container_t:s0:c1,c2", TContext: containerLabel("s0:c3,c4"), At: at(1700)}
	o := f.Blame(Origin{Process: Process{PID: 700, Start: "1650"}, Place: "docker-b.scope", Why: "не из cgroup"}, d, []Container{old, run})
	if o.Command == nil || o.Command.PID != 101 || o.Container.Name != "box" || o.Unit != sessionUnit || o.Process.PID != 700 || len(o.Containers) != 1 {
		t.Errorf("виновник: %+v", o)
	}
	old.Created = at(1690)
	if o := f.Blame(Origin{}, d, []Container{old, run}); o.Command != nil || o.Container.Name != "shop-pg" || o.Unknown {
		t.Errorf("новый контейнер без docker run: %+v", o)
	}
}

func TestSpoiled(t *testing.T) {
	label := containerLabel("s0:c1022,c1023")
	f := &Finder{Root: t.TempDir()}
	if err := os.Mkdir(filepath.Join(f.Root, "self"), 0o700); err != nil {
		t.Fatal(err)
	}
	mounts := "26 60 0:24 / /dev/shm rw,nosuid shared:4 - tmpfs tmpfs rw\n30 60 0:28 / /run/my\\040dir rw - tmpfs tmpfs rw\n60 1 0:33 / / rw shared:1 - btrfs /dev/x rw\n"
	if err := os.WriteFile(filepath.Join(f.Root, "self", "mountinfo"), []byte(mounts), 0o600); err != nil {
		t.Fatal(err)
	}
	marked := []string{"/dev/shm", "/run/my dir", "/srv/data", "/srv/data/sub", "/srv/other"}
	f.Label = func(path string) (string, error) {
		if slices.Contains(marked, path) {
			return label, nil
		}
		return "", errors.New("нет доступа")
	}
	c := &Container{Mounts: []Mount{{"bind", "/srv/data"}, {"bind", "/srv/clean"}, {"volume", "/srv/other"}}}
	for _, tc := range []struct {
		name string
		d    Denial
		want []string
	}{
		{"общая память", Denial{Target: "/", Dev: "tmpfs", TContext: label}, []string{"/dev/shm", "/run/my dir", "/srv/data"}},
		{"файл в подключённой папке", Denial{Target: "/srv/data/sub", Dev: "dm-0", TContext: label}, []string{"/srv/data"}},
		{"цель не контейнера", Denial{Target: "/srv/data", TContext: "unconfined_u:object_r:cache_home_t:s0"}, nil},
	} {
		if got := f.Spoiled(tc.d, c); !slices.Equal(got, tc.want) {
			t.Errorf("%s: %q, ждали %q", tc.name, got, tc.want)
		}
	}
}

func TestParseContainers(t *testing.T) {
	cs, err := ParseContainers(`{"id":"29831881c1d3","name":"/laughing_chatelet","image":"playwright:v1","cmd":["node","cli.js"],"created":"2026-12-28T12:40:23.34633489Z","running":true,"restart":"no","mount_label":"system_u:object_r:container_file_t:s0:c1022,c1023","process_label":"","mounts":[{"Type":"bind","Source":"/srv/data","Destination":"/data"}]}` + "\n" +
		`{"id":"eedbc7d960db","name":"/pg","image":"postgres","cmd":null,"created":"2026-12-28T12:40:23Z","running":false,"restart":"always","mount_label":"","process_label":"","mounts":[]}` + "\n")
	if err != nil || len(cs) != 2 {
		t.Fatalf("%+v, %v", cs, err)
	}
	if c := cs[0]; c.Name != "laughing_chatelet" || !c.Running || !c.Binds("/srv/data") || !c.Created.Equal(time.Date(2026, 12, 28, 12, 40, 23, 346334890, time.UTC)) {
		t.Errorf("%+v", c)
	}
	for _, bad := range []string{"Error: no such object\n", "{}\n"} {
		if _, err := ParseContainers(bad); err == nil {
			t.Errorf("%q разобрана без ошибки", bad)
		}
	}
}

func TestInOrder(t *testing.T) {
	now := time.Now()
	run := func(born time.Duration, line ...string) dockerRun {
		r, ok := cpuwatch.ParseDockerRun(append([]string{"docker", "run"}, line...))
		if !ok {
			t.Fatalf("не docker run: %q", line)
		}
		return dockerRun{born: now.Add(born), run: r}
	}
	got := inOrder([]dockerRun{run(2, "pg"), run(1, "pg"), run(3, "pg", "sleep", "9"), run(4, "--name", "box", "pg")})
	for i, want := range []time.Duration{4, 3, 1, 2} {
		if got[i].born.Sub(now) != want {
			t.Errorf("место %d: вызов %d, нужен %d", i, got[i].born.Sub(now), want)
		}
	}
}

// Чьи контейнеры первых двух вызовов, неизвестно, но спор не доходит до контейнера, созданного много позже: он третьего.
func TestClaimsDisputeEnds(t *testing.T) {
	start := time.Now()
	run, ok := cpuwatch.ParseDockerRun([]string{"docker", "run", "pg", "sleep", "9"})
	if !ok {
		t.Fatal("не docker run")
	}
	for later, want := range map[time.Duration]int{5 * time.Minute: 1, 30 * time.Second: 3} {
		var runs []dockerRun
		var all []Container
		for i, created := range []time.Duration{0, time.Second, later} {
			runs = append(runs, dockerRun{process: Process{PID: 1<<30 + i}, born: start.Add(created - time.Second), run: run})
			all = append(all, Container{ID: strconv.Itoa(i), Image: "pg", Cmd: run.Cmd, Created: start.Add(created)})
		}
		runs[1].born = runs[0].born
		f := &Finder{Root: t.TempDir()}
		if got := f.claims(runs, all); len(got["0"]) != 2 || len(got["2"]) != want {
			t.Errorf("третий контейнер через %s: претендентов на первый %d, на третий %d, нужно 2 и %d", later, len(got["0"]), len(got["2"]), want)
		}
	}
}
