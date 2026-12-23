package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/config"
	"github.com/aiseeq/aguard/internal/disk"
	"github.com/aiseeq/aguard/internal/record"
	"github.com/aiseeq/aguard/internal/statefile"
	"github.com/aiseeq/aguard/internal/track"
	"github.com/aiseeq/aguard/internal/yield"
	"github.com/aiseeq/akit/v2/proc"
	"github.com/aiseeq/akit/v2/session"
)

func TestDiskFactsStopsWaitingForGrandchildStdoutOnCancel(t *testing.T) {
	const helperEnv = "AGUARD_DISK_FACTS_DESCENDANT_HELPER"
	if os.Getenv(helperEnv) != "1" {
		helper := exec.Command(os.Args[0], "-test.run=^TestDiskFactsStopsWaitingForGrandchildStdoutOnCancel$")
		helper.Env = append(os.Environ(), helperEnv+"=1")
		if out, err := helper.CombinedOutput(); err != nil {
			t.Fatalf("isolated subreaper test: %v\n%s", err, out)
		}
		return
	}
	oldKillWait := queueExternalKillWait
	queueExternalKillWait = 25 * time.Millisecond
	t.Cleanup(func() { queueExternalKillWait = oldKillWait })
	if err := proc.BecomeChildSubreaper(); err != nil {
		t.Fatal(err)
	}
	tmp := t.TempDir()
	repo := filepath.Join(tmp, "repo")
	if err := os.Mkdir(repo, 0o700); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "init", repo).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	if out, err := exec.Command("git", "-C", repo, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "--allow-empty", "-m", "initial").CombinedOutput(); err != nil {
		t.Fatalf("git initial commit: %v: %s", err, out)
	}
	entry := filepath.Join(repo, "worktree")
	if out, err := exec.Command("git", "-C", repo, "worktree", "add", "--detach", entry).CombinedOutput(); err != nil {
		t.Fatalf("git worktree add: %v: %s", err, out)
	}
	if repos, err := disk.WorktreeRepos([]string{entry}); err != nil || len(repos) != 1 {
		t.Fatalf("worktree repo discovery: %v, %v", repos, err)
	}
	bin := filepath.Join(tmp, "bin")
	if err := os.Mkdir(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(tmp, "child.pid")
	graft := "#!/bin/sh\nsleep 60 & child=$!\nprintf '%s\\n' \"$child\" > \"$GRAFT_TEST_MARKER.tmp\" && mv \"$GRAFT_TEST_MARKER.tmp\" \"$GRAFT_TEST_MARKER\"\necho x\nwait \"$child\"\n"
	if err := os.WriteFile(filepath.Join(bin, "graft"), []byte(graft), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GRAFT_TEST_MARKER", marker)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cfg := config.Default(tmp)
	owners := &disk.Owners{Live: nil}
	done := make(chan struct{})
	var childPID int
	cleanup := func() {
		if childPID == 0 {
			return
		}
		if _, err := proc.StopDescendants(0, syscall.SIGKILL); err != nil {
			t.Errorf("stop test descendants: %v", err)
		}
		var status syscall.WaitStatus
		_, _ = syscall.Wait4(childPID, &status, 0, nil)
		childPID = 0
	}
	t.Cleanup(cleanup)
	go func() {
		defer close(done)
		a := &app{home: tmp, stateDir: tmp, log: slog.New(slog.NewTextHandler(io.Discard, nil))}
		a.diskFacts(ctx, &cfg, owners, []string{entry})
	}()
	deadline := time.Now().Add(45 * time.Second) // подготовка до вызова graft на загруженной машине; меряется только время после отмены
	for {
		if b, err := os.ReadFile(marker); err == nil {
			childPID, err = strconv.Atoi(strings.TrimSpace(string(b)))
			if err != nil {
				t.Fatalf("invalid descendant PID: %q: %v", b, err)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("graft fake did not start")
		}
		time.Sleep(5 * time.Millisecond)
	}
	const cancelSlack = 8 * time.Second // запас на загруженную машину; без WaitDelay внук держит stdout 60 с
	started := time.Now()
	cancel()
	returned := false
	select {
	case <-done:
		returned = true
	case <-time.After(queueExternalKillWait + cancelSlack):
	}
	resultTime := time.Since(started)
	cleanup()
	if !returned {
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("diskFacts did not return after test descendant cleanup")
		}
		t.Fatalf("diskFacts kept waiting for grandchild stdout after cancellation (at least %s)", resultTime)
	}
	if resultTime > queueExternalKillWait+cancelSlack {
		t.Fatalf("diskFacts returned after %s; limit is %s", resultTime, queueExternalKillWait+cancelSlack)
	}
}

// Отметка free — одна на письмо: смена git-admin на лида в течение суток не вызывает повтора.
func TestDiskFreeOneRecipientAndDailyMark(t *testing.T) {
	a, _ := diskRouteApp(t)
	got := liveNamed(t, a, "lead", "git-admin")
	cfg := disk.Default()
	cfg.Lead, cfg.FreeTell, cfg.FreeMode, cfg.FreeMin = "lead", []string{"git-admin"}, disk.FreeAlert, 150<<30
	now := time.Date(2026, 10, 31, 12, 0, 0, 0, time.Local)
	if err := a.diskFree(&cfg, &disk.State{}, now, 140<<30, "/home", "free.json", true, nil); err != nil {
		t.Fatal(err)
	}
	letter(t, got["git-admin"], "единственное письмо git-admin")
	noLetter(t, got["lead"], "лиду при живом git-admin")
	told, err := disk.LoadFreeTold(filepath.Join(a.dir("disk"), "free.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(told) != 1 || !told["low_free"].Equal(now.Add(24*time.Hour)) {
		t.Fatalf("отметка в free.json: %v", told)
	}

	// Убираем git-admin из реестра: выбор меняется на лида, но письмо до конца суток не повторяется.
	entries, err := os.ReadDir(a.reg.Dir)
	if err != nil {
		t.Fatal(err)
	}
	removed := 0
	for _, entry := range entries {
		path := filepath.Join(a.reg.Dir, entry.Name())
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var info session.Info
		if json.Unmarshal(b, &info) == nil && info.Name == "git-admin" {
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			removed++
		}
	}
	if removed != 1 {
		t.Fatalf("из реестра удалено записей git-admin: %d, ждали 1", removed)
	}
	if err := a.diskFree(&cfg, &disk.State{}, now.Add(time.Hour), 140<<30, "/home", "free.json", true, nil); err != nil {
		t.Fatal(err)
	}
	noLetter(t, got["lead"], "лиду после смены адресата в течение суток")
}

func TestDiskFreeNewFilesystemSeedsWithoutLetter(t *testing.T) {
	a, _ := diskRouteApp(t)
	got := liveNamed(t, a, "lead")
	cfg := disk.Default()
	cfg.Lead, cfg.FreeMode, cfg.FreeMin = "lead", disk.FreeAlert, 150<<30
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.Local)
	if err := a.diskFree(&cfg, &disk.State{}, now, 140<<30, "/mnt/agents", "fs-agents-free.json", false,
		nil); err != nil {
		t.Fatal(err)
	}
	noLetter(t, got["lead"], "первый замер новой файловой системы")
	told, err := disk.LoadFreeTold(filepath.Join(a.dir("disk"), "fs-agents-free.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(told) != 0 {
		t.Fatalf("новое состояние должно только запомнить диск: %v", told)
	}
}

func TestDiskFilesystemSignalsAlertsAfterNewDiskWasSeeded(t *testing.T) {
	a, _ := diskRouteApp(t)
	got := liveNamed(t, a, "lead")
	cfg := config.Default(a.home)
	cfg.Disk.Lead, cfg.Disk.FreeMode, cfg.Disk.FreeMin = "lead", disk.FreeAlert, 150<<30
	measurements := diskMeasurements{FreeByDisk: map[string]int64{"/mnt/agents": 140 << 30}}
	a.diskFilesystemSignals(&cfg, &disk.State{}, time.Now(), measurements)
	noLetter(t, got["lead"], "первый проход нового диска")
	a.diskFilesystemSignals(&cfg, &disk.State{}, time.Now().Add(time.Minute), measurements)
	if msg := letter(t, got["lead"], "сигнал для уже засвеченного диска"); !strings.Contains(msg, "/mnt/agents") {
		t.Fatalf("сигнал не назвал диск: %s", msg)
	}
}

func TestDiskFreeSignalsAreIndependentByFilesystem(t *testing.T) {
	for _, tc := range []struct {
		name, lowDisk, quietDisk string
	}{
		{name: "agents low", lowDisk: "/mnt/agents", quietDisk: "/home"},
		{name: "system low", lowDisk: "/home", quietDisk: "/mnt/agents"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, _ := diskRouteApp(t)
			got := liveNamed(t, a, "lead")
			cfg := disk.Default()
			cfg.Lead, cfg.FreeMode, cfg.FreeMin = "lead", disk.FreeAlert, 150<<30
			now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.Local)
			stateName := func(name string) string {
				if name == "/home" {
					return "free.json"
				}
				return "fs-mnt-agents-free.json"
			}
			if err := a.diskFree(&cfg, &disk.State{}, now, 200<<30, tc.quietDisk, stateName(tc.quietDisk), true, nil); err != nil {
				t.Fatal(err)
			}
			if err := a.diskFree(&cfg, &disk.State{}, now, 140<<30, tc.lowDisk, stateName(tc.lowDisk), true, nil); err != nil {
				t.Fatal(err)
			}
			msg := letter(t, got["lead"], "сигнал низкого места")
			if !strings.Contains(msg, "на "+tc.lowDisk+" свободно") || strings.Contains(msg, "на "+tc.quietDisk+" свободно") {
				t.Fatalf("письмо не привязано к нужной ФС: %s", msg)
			}
			noLetter(t, got["lead"], "повтор или сигнал тихой ФС")
		})
	}
}

func TestDiskFilesystemSignalsContinuesAfterUnavailableFilesystem(t *testing.T) {
	a, _ := testIOApp(t)
	if err := os.MkdirAll(a.dir("disk"), 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default(a.home)
	cfg.Disk.FreeMode = disk.FreeOff
	// Системная ФС отсутствует в карте после ошибки измерения; доступная вторая ФС всё равно сохраняет прогноз.
	a.diskFilesystemSignals(&cfg, &disk.State{}, time.Now(), diskMeasurements{
		FreeByDisk: map[string]int64{"/mnt/agents": 800 << 30},
	})
	if _, err := os.Stat(filepath.Join(a.dir("disk"), "forecast.json")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("недоступный /home породил прогноз: %v", err)
	}
	if _, err := os.Stat(filepath.Join(a.dir("disk"), "fs-mnt-agents-forecast.json")); err != nil {
		t.Fatalf("сигнал доступной ФС не сохранён: %v", err)
	}
}

type diskDevInfo struct {
	os.FileInfo
	dev uint64
}

func (i diskDevInfo) Sys() any { return &syscall.Stat_t{Dev: i.dev} }

func TestMeasureDiskPointsSkipsDetachedAndFailedExtraDisk(t *testing.T) {
	base, err := os.Stat(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	devs := map[string]uint64{"/home": 1, "/agents": 2, "/": 1}
	stat := func(path string) (os.FileInfo, error) { return diskDevInfo{FileInfo: base, dev: devs[path]}, nil }
	free := func(path string) (int64, error) {
		if path == "/agents" {
			return 0, errors.New("statfs denied")
		}
		return 123, nil
	}
	got, err := measureDiskPointsWith("/home", []string{"/agents"}, stat, free)
	if err != nil {
		t.Fatal(err)
	}
	if got.FreeByDisk["/home"] != 123 || len(got.FreeByDisk) != 1 || len(got.Failures) != 1 || got.Failures[0].Name != "/agents" {
		t.Fatalf("сбой дополнительного диска затронул /home или дал ноль: %+v", got)
	}
	devs["/agents"] = 1
	calledAgent := false
	got, err = measureDiskPointsWith("/home", []string{"/agents"}, stat, func(path string) (int64, error) {
		calledAgent = calledAgent || path == "/agents"
		return 0, nil
	})
	if err != nil || calledAgent || len(got.FreeByDisk) != 1 {
		t.Fatalf("неподключённая точка принята за отдельный диск: got=%+v calledAgent=%v err=%v", got, calledAgent, err)
	}
	if _, err := measureDiskPointsWith("/home", nil, func(string) (os.FileInfo, error) { return nil, errors.New("home statfs denied") }, free); err == nil {
		t.Fatal("сбой системного диска не вернул ошибку")
	}
}

// Записи письма отбираются по диску; соседний подтом (/var/tmp) делит место с /home и относится к нему, как в обходе.
func TestDiskLetterNamesOnlyRecordsOfItsDisk(t *testing.T) {
	base, err := os.Stat(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	devs := map[string]uint64{"home-record": 1, "agents-record": 2, "var-tmp-record": 3}
	lstat := func(path string) (os.FileInfo, error) {
		dev, ok := devs[path]
		if !ok {
			return nil, fs.ErrNotExist
		}
		return diskDevInfo{FileInfo: base, dev: dev}, nil
	}
	m := diskMeasurements{DiskByDev: map[uint64]string{1: "/home", 2: "/mnt/agents"}}
	st := &disk.State{Sizes: map[string][]disk.Point{"home-record": {{Bytes: 1}}, "agents-record": {{Bytes: 2}},
		"var-tmp-record": {{Bytes: 3}}, "gone": {{Bytes: 4}}}}
	for name, want := range map[string][]string{"/home": {"home-record", "var-tmp-record"}, "/mnt/agents": {"agents-record"}, "/mnt/other": nil} {
		if got := slices.Sorted(maps.Keys(diskStateOn(st, m.onDisk(name, lstat)).Sizes)); !slices.Equal(got, want) {
			t.Errorf("%s: записи %v, want %v", name, got, want)
		}
	}
}

// Отключённый диск — одна строка, пока причина та же; после возврата новая поломка пишется снова.
func TestDiskFailureWarnsOnChange(t *testing.T) {
	var logs strings.Builder
	a := cpuApp(t, &logs)
	broken := []diskFreeFailure{{Name: "/mnt/agents", Err: errors.New("точка не подключена")}}
	for i, step := range []struct {
		failures []diskFreeFailure
		want     int
	}{{broken, 1}, {broken, 1}, {nil, 1}, {broken, 2}, {[]diskFreeFailure{{Name: "/mnt/agents", Err: errors.New("statfs denied")}}, 3}} {
		a.warnDiskFailures(step.failures)
		if got := strings.Count(logs.String(), "свободное место на /mnt/agents"); got != step.want {
			t.Fatalf("шаг %d: строк %d, want %d\n%s", i, got, step.want, logs.String())
		}
	}
}

func TestDiskFreeEmptyTellGoesToLead(t *testing.T) {
	a, _ := diskRouteApp(t)
	got := liveNamed(t, a, "lead")
	cfg := disk.Default()
	cfg.Lead, cfg.FreeTell, cfg.FreeMode, cfg.FreeMin = "lead", nil, disk.FreeAlert, 150<<30
	if err := a.diskFree(&cfg, &disk.State{}, time.Now(), 140<<30, "/home", "free.json", true, nil); err != nil {
		t.Fatal(err)
	}
	letter(t, got["lead"], "лиду при пустом free_tell")
}

func TestDiskFreeTestPrintsChosenRecipient(t *testing.T) {
	a, out := testIOApp(t)
	liveNamed(t, a, "lead", "git-admin")
	cfg := disk.Default()
	cfg.Lead, cfg.FreeTell, cfg.FreeMin = "lead", []string{"git-admin"}, 100<<50
	if err := os.MkdirAll(a.dir("disk"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := (&disk.State{}).Save(filepath.Join(a.dir("disk"), "state.json")); err != nil {
		t.Fatal(err)
	}
	if err := a.diskFreeTest(&cfg, "", ""); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "кому: git-admin\n") {
		t.Fatalf("free-test не показал адресата: %q", out.String())
	}
}

func TestDiskFreeTestPrintsOfflineReason(t *testing.T) {
	a, out := testIOApp(t)
	liveNamed(t, a, "lead")
	alive, err := a.reg.Alive()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := alive["git-admin"]; ok {
		t.Fatal("git-admin неожиданно остался в реестре")
	}
	cfg := disk.Default()
	cfg.Lead, cfg.FreeTell, cfg.FreeMin = "lead", []string{"git-admin"}, 100<<50
	if err := os.MkdirAll(a.dir("disk"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := (&disk.State{}).Save(filepath.Join(a.dir("disk"), "state.json")); err != nil {
		t.Fatal(err)
	}
	if err := a.diskFreeTest(&cfg, "", ""); err != nil {
		t.Fatal(err)
	}
	const want = "кому: lead (git-admin не в сети)\n"
	if got := strings.Count(out.String(), want); got != 1 {
		t.Fatalf("free-test: строка %q встретилась %d раз, вывод: %q", want, got, out.String())
	}
}

func TestDiskFreeTestLeadAlreadyListedHasNoOfflineReason(t *testing.T) {
	a, out := testIOApp(t)
	liveNamed(t, a, "some-other-session")
	cfg := disk.Default()
	cfg.Lead, cfg.FreeTell, cfg.FreeMin = "lead", []string{"lead"}, 100<<50
	if err := os.MkdirAll(a.dir("disk"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := (&disk.State{}).Save(filepath.Join(a.dir("disk"), "state.json")); err != nil {
		t.Fatal(err)
	}
	if err := a.diskFreeTest(&cfg, "", ""); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "кому: lead\n") || strings.Contains(out.String(), "lead (lead не в сети)") {
		t.Fatalf("строка адресата: %q", out.String())
	}
}

// Свежие точки и отметки сигналов переживают перезапуск демона.
func TestDiskRoundRestartPreservesFreeAndTold(t *testing.T) {
	a, _ := testIOApp(t)
	if err := os.MkdirAll(a.dir("disk"), 0o700); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	st := &disk.State{
		Sizes: map[string][]disk.Point{"/entry": {{At: now, Bytes: 123}}}, Told: map[string]time.Time{"grew /entry": now},
		LastWalk: now, Free: []disk.Point{{At: now.Add(-time.Minute), Bytes: 100}},
	}
	statePath := filepath.Join(a.dir("disk"), "state.json")
	if err := st.Save(statePath); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default(a.home)
	cfg.Disk.Roots, cfg.Disk.Containers, cfg.Disk.Track = nil, nil, nil
	cfg.Disk.FreeMode = disk.FreeOff
	if err := a.diskRound(t.Context(), &cfg); err != nil {
		t.Fatal(err)
	}

	restarted, _ := testIOApp(t)
	restarted.home, restarted.stateDir = a.home, a.stateDir
	if err := restarted.diskRound(t.Context(), &cfg); err != nil {
		t.Fatal(err)
	}
	got, err := disk.Load(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Free) != 3 || !got.Told["grew /entry"].Equal(now) || len(got.Sizes["/entry"]) != 1 || got.Sizes["/entry"][0].Bytes != 123 {
		t.Fatalf("после перезапуска free=%v told=%v sizes=%v", got.Free, got.Told, got.Sizes)
	}
}

func TestDiskRoundStateLoadsSizesForLowAdditionalFilesystem(t *testing.T) {
	a, _ := testIOApp(t)
	if err := os.MkdirAll(a.dir("disk"), 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(a.dir("disk"), "state.json")
	full := &disk.State{Sizes: map[string][]disk.Point{"/mnt/agents/cache": {{At: time.Now(), Bytes: 123}}}}
	if err := full.Save(path); err != nil {
		t.Fatal(err)
	}
	a.diskLoadRound = func(string) (*disk.State, bool, error) {
		return &disk.State{Sizes: map[string][]disk.Point{}}, false, nil
	}
	cfg := config.Default(a.home)
	cfg.Disk.FreeMode, cfg.Disk.FreeMin = disk.FreeAlert, 100
	got, err := a.diskRoundState(path, &cfg, time.Now(), map[string]int64{"/home": 200, "/mnt/agents": 50})
	if err != nil {
		t.Fatal(err)
	}
	if got.Sizes["/mnt/agents/cache"][0].Bytes != 123 {
		t.Fatalf("низкое место на второй ФС не загрузило размеры: %+v", got.Sizes)
	}
}

func TestDiskRoundReloadsExternalRoundState(t *testing.T) {
	a, _ := testIOApp(t)
	if err := os.MkdirAll(a.dir("disk"), 0o700); err != nil {
		t.Fatal(err)
	}
	statePath := filepath.Join(a.dir("disk"), "state.json")
	cfg := config.Default(a.home)
	cfg.Disk.Roots, cfg.Disk.Containers, cfg.Disk.Track = nil, nil, nil
	cfg.Disk.FreeMode = disk.FreeOff
	now := time.Now()
	initial := &disk.State{LastWalk: now.Add(-48 * time.Hour), Told: map[string]time.Time{}}
	if err := initial.Save(statePath); err != nil {
		t.Fatal(err)
	}
	if err := a.diskRound(t.Context(), &cfg); err != nil {
		t.Fatal(err)
	}
	if !a.diskState.LastWalk.After(initial.LastWalk) {
		t.Fatalf("начальный просроченный обход не выполнен: last_walk=%v", a.diskState.LastWalk)
	}
	stateInfo, err := os.Stat(statePath)
	if err != nil {
		t.Fatal(err)
	}

	updatedAt := now.Add(24 * time.Hour)
	updated := &disk.State{LastWalk: updatedAt, Free: []disk.Point{{At: updatedAt, Bytes: 765}},
		Told: map[string]time.Time{"grew /external": updatedAt}}
	if err := updated.SaveFrequent(statePath); err != nil {
		t.Fatal(err)
	}
	roundPath := disk.RoundStatePath(statePath)
	setDiskMtime(t, roundPath, now.Add(time.Minute))
	if err := a.diskRound(t.Context(), &cfg); err != nil {
		t.Fatal(err)
	}
	if !a.diskState.LastWalk.Equal(updatedAt) || !a.diskState.Told["grew /external"].Equal(updatedAt) {
		t.Fatalf("внешний round не подхвачен: last_walk=%v told=%v", a.diskState.LastWalk, a.diskState.Told)
	}
	if len(a.diskState.Free) == 0 || a.diskState.Free[0].Bytes != 765 {
		t.Fatalf("внешний free не подхвачен: %v", a.diskState.Free)
	}
	gotInfo, err := os.Stat(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if !gotInfo.ModTime().Equal(stateInfo.ModTime()) {
		t.Fatalf("проход записал state.json: до %v, после %v", stateInfo.ModTime(), gotInfo.ModTime())
	}
}

func TestDiskRoundReloadsExternalWalkState(t *testing.T) {
	a, _ := testIOApp(t)
	if err := os.MkdirAll(a.dir("disk"), 0o700); err != nil {
		t.Fatal(err)
	}
	statePath := filepath.Join(a.dir("disk"), "state.json")
	cfg := config.Default(a.home)
	cfg.Disk.Roots, cfg.Disk.Containers, cfg.Disk.Track = nil, nil, nil
	cfg.Disk.FreeMode = disk.FreeOff
	now := time.Now()
	initial := &disk.State{LastWalk: now.Add(-48 * time.Hour), Told: map[string]time.Time{}}
	if err := initial.Save(statePath); err != nil {
		t.Fatal(err)
	}
	if _, err := a.diskRoundState(statePath, &cfg, now, map[string]int64{"/home": 100}); err != nil {
		t.Fatal(err)
	}

	updatedAt := now.Add(24 * time.Hour)
	updated := &disk.State{Sizes: map[string][]disk.Point{"/external": {{At: updatedAt, Bytes: 321}}}, LastWalk: updatedAt}
	if err := updated.SaveWalk(statePath); err != nil {
		t.Fatal(err)
	}
	setDiskMtime(t, statePath, now.Add(time.Minute))
	if _, err := a.diskRoundState(statePath, &cfg, now, map[string]int64{"/home": 100}); err != nil {
		t.Fatal(err)
	}
	if got := a.diskState.Sizes["/external"]; len(got) != 1 || got[0].Bytes != 321 {
		t.Fatalf("новые sizes не подхвачены: %v", a.diskState.Sizes)
	}
}

func TestDiskRoundKeepsCachedRoundState(t *testing.T) {
	a, _ := testIOApp(t)
	if err := os.MkdirAll(a.dir("disk"), 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default(a.home)
	cfg.Disk.Roots, cfg.Disk.Containers, cfg.Disk.Track = nil, nil, nil
	cfg.Disk.FreeMode = disk.FreeOff
	statePath := filepath.Join(a.dir("disk"), "state.json")
	initial := &disk.State{LastWalk: time.Now().Add(24 * time.Hour), Told: map[string]time.Time{}}
	if err := initial.Save(statePath); err != nil {
		t.Fatal(err)
	}
	loads := 0
	a.diskLoadRound = func(path string) (*disk.State, bool, error) {
		loads++
		return disk.LoadRound(path)
	}
	for range 3 {
		if err := a.diskRound(t.Context(), &cfg); err != nil {
			t.Fatal(err)
		}
	}
	if loads != 1 {
		t.Fatalf("LoadRound вызван %d раз, нужен один вызов при живом кеше", loads)
	}
}

func TestDiskRoundKeepsCacheAfterOwnWalk(t *testing.T) {
	a, _ := testIOApp(t)
	if err := os.MkdirAll(a.dir("disk"), 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default(a.home)
	cfg.Disk.Roots, cfg.Disk.Containers, cfg.Disk.Track = nil, nil, nil
	cfg.Disk.FreeMode = disk.FreeOff
	loads := 0
	a.diskLoadRound = func(path string) (*disk.State, bool, error) {
		loads++
		return disk.LoadRound(path)
	}
	var walkAt time.Time
	for pass := range 3 {
		if err := a.diskRound(t.Context(), &cfg); err != nil {
			t.Fatalf("проход %d: %v", pass+1, err)
		}
		if pass == 0 {
			if a.diskState.LastWalk.IsZero() {
				t.Fatal("первый проход не выполнил обход")
			}
			walkAt = a.diskState.LastWalk
			if _, err := os.Stat(filepath.Join(a.dir("disk"), "state.json")); err != nil {
				t.Fatalf("state.json после собственного обхода: %v", err)
			}
		} else if !a.diskState.LastWalk.Equal(walkAt) {
			t.Fatalf("проход %d повторил обход: last_walk=%v, после первого обхода %v", pass+1, a.diskState.LastWalk, walkAt)
		}
	}
	if loads != 1 {
		t.Fatalf("LoadRound вызван %d раз после собственного обхода и двух проходов без обхода, нужен один", loads)
	}
}

func TestDiskRoundPreservesExternalToldWrittenAfterLoad(t *testing.T) {
	a, _ := testIOApp(t)
	if err := os.MkdirAll(a.dir("disk"), 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default(a.home)
	cfg.Disk.Roots, cfg.Disk.Containers, cfg.Disk.Track = nil, nil, nil
	cfg.Disk.FreeMode = disk.FreeOff
	statePath := filepath.Join(a.dir("disk"), "state.json")
	initial := &disk.State{LastWalk: time.Now().Add(24 * time.Hour), Told: map[string]time.Time{}}
	if err := initial.Save(statePath); err != nil {
		t.Fatal(err)
	}
	foreignAt := time.Now().Add(time.Minute)
	loads := 0
	a.diskLoadRound = func(path string) (*disk.State, bool, error) {
		loads++
		st, loaded, err := disk.LoadRound(path)
		if err != nil {
			return nil, false, err
		}
		if loads == 1 {
			st.Told["foreign"] = foreignAt.Add(-time.Minute)
			st.Letters = map[string]disk.FastTold{"foreign": {At: foreignAt.Add(-time.Minute)}}
			foreign := &disk.State{Told: map[string]time.Time{"foreign": foreignAt},
				Letters: map[string]disk.FastTold{"foreign": {At: foreignAt}}}
			if err := foreign.SaveFrequent(path); err != nil {
				return nil, false, err
			}
			setDiskMtime(t, disk.RoundStatePath(path), foreignAt)
		}
		return st, loaded, nil
	}
	for range 2 {
		if err := a.diskRound(t.Context(), &cfg); err != nil {
			t.Fatal(err)
		}
	}
	got, _, err := disk.LoadRound(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Told["foreign"].Equal(foreignAt) {
		t.Fatalf("чужая told потеряна после двух проходов: got=%v want=%v", got.Told, foreignAt)
	}
	if !got.Letters["foreign"].At.Equal(foreignAt) {
		t.Fatalf("чужая letters потеряна после двух проходов: got=%v want=%v", got.Letters, foreignAt)
	}
}

func TestDiskRoundDoesNotRestorePrunedToldWithoutExternalWrite(t *testing.T) {
	a, _ := testIOApp(t)
	if err := os.MkdirAll(a.dir("disk"), 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default(a.home)
	cfg.Disk.Roots, cfg.Disk.Containers, cfg.Disk.Track = nil, nil, nil
	cfg.Disk.FreeMode = disk.FreeOff
	statePath := filepath.Join(a.dir("disk"), "state.json")
	oldAt := time.Now().Add(-30 * time.Hour)
	initial := &disk.State{LastWalk: time.Now().Add(-48 * time.Hour), Told: map[string]time.Time{"grew /old": oldAt}}
	if err := initial.Save(statePath); err != nil {
		t.Fatal(err)
	}
	if err := a.diskRound(t.Context(), &cfg); err != nil {
		t.Fatal(err)
	}
	got, _, err := disk.LoadRound(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := got.Told["grew /old"]; ok {
		t.Fatalf("отметка старше суток воскресла: %v", got.Told)
	}
}

func TestDiskRoundKeepsOwnLaterTold(t *testing.T) {
	a, _ := testIOApp(t)
	if err := os.MkdirAll(a.dir("disk"), 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default(a.home)
	cfg.Disk.Roots, cfg.Disk.Containers, cfg.Disk.Track = nil, nil, nil
	cfg.Disk.FreeMode = disk.FreeOff
	statePath := filepath.Join(a.dir("disk"), "state.json")
	initial := &disk.State{LastWalk: time.Now().Add(24 * time.Hour), Told: map[string]time.Time{}}
	if err := initial.Save(statePath); err != nil {
		t.Fatal(err)
	}
	ownAt := time.Now()
	a.diskLoadRound = func(path string) (*disk.State, bool, error) {
		st, loaded, err := disk.LoadRound(path)
		if err != nil {
			return nil, false, err
		}
		st.Told["k"] = ownAt
		if st.Letters == nil {
			st.Letters = map[string]disk.FastTold{}
		}
		st.Letters["l"] = disk.FastTold{At: ownAt, Free: 1}
		foreign := &disk.State{Told: map[string]time.Time{"k": ownAt.Add(-time.Hour)},
			Letters: map[string]disk.FastTold{"l": {At: ownAt.Add(-time.Hour), Free: 2}}}
		if err := foreign.SaveFrequent(path); err != nil {
			return nil, false, err
		}
		setDiskMtime(t, disk.RoundStatePath(path), ownAt.Add(time.Minute))
		return st, loaded, nil
	}
	if err := a.diskRound(t.Context(), &cfg); err != nil {
		t.Fatal(err)
	}
	got, _, err := disk.LoadRound(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Told["k"].Equal(ownAt) {
		t.Fatalf("своя более поздняя told уступила старой чужой: %v", got.Told)
	}
	if l := got.Letters["l"]; !l.At.Equal(ownAt) || l.Free != 1 {
		t.Fatalf("своё более позднее письмо уступило старому чужому: %+v", got.Letters)
	}
}

func TestDiskRoundKeepsManualTickTold(t *testing.T) {
	d, _ := testIOApp(t)
	if err := os.MkdirAll(d.dir("disk"), 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default(d.home)
	cfg.Disk.Roots, cfg.Disk.Containers, cfg.Disk.Track = nil, nil, nil
	cfg.Disk.FreeMode = disk.FreeOff
	statePath := filepath.Join(d.dir("disk"), "state.json")
	initial := &disk.State{LastWalk: time.Now().Add(24 * time.Hour), Told: map[string]time.Time{}}
	if err := initial.Save(statePath); err != nil {
		t.Fatal(err)
	}
	at := time.Now()
	manualRan := false
	d.diskLoadRound = func(path string) (*disk.State, bool, error) {
		st, loaded, err := disk.LoadRound(path)
		if err != nil {
			return nil, false, err
		}
		st.Told["daemon"] = at
		if !manualRan {
			manualRan = true
			m := &app{}
			*m = *d
			m.diskState, m.diskStateMtimes = nil, diskStateMtimes{}
			m.diskLoadRound = func(p string) (*disk.State, bool, error) {
				s, loaded, err := disk.LoadRound(p)
				if err == nil {
					s.Told["manual"] = at
				}
				return s, loaded, err
			}
			if err := m.diskRound(t.Context(), &cfg); err != nil {
				return nil, false, err
			}
		}
		return st, loaded, nil
	}
	for range 2 {
		if err := d.diskRound(t.Context(), &cfg); err != nil {
			t.Fatal(err)
		}
	}
	got, _, err := disk.LoadRound(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if got.Told["manual"].IsZero() || got.Told["daemon"].IsZero() {
		t.Fatalf("told потеряна: %v", got.Told)
	}
}

func TestDiskRoundDetectsReplacementWithSameMtime(t *testing.T) {
	a, _ := testIOApp(t)
	if err := os.MkdirAll(a.dir("disk"), 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default(a.home)
	cfg.Disk.Roots, cfg.Disk.Containers, cfg.Disk.Track = nil, nil, nil
	cfg.Disk.FreeMode = disk.FreeOff
	statePath := filepath.Join(a.dir("disk"), "state.json")
	oldAt := time.Now().Truncate(time.Second)
	initial := &disk.State{LastWalk: time.Now().Add(24 * time.Hour), Told: map[string]time.Time{"foreign": oldAt}}
	if err := initial.Save(statePath); err != nil {
		t.Fatal(err)
	}
	var before statefile.FileStamp
	newAt := oldAt.Add(time.Hour)
	a.diskLoadRound = func(path string) (*disk.State, bool, error) {
		st, loaded, err := disk.LoadRound(path)
		if err != nil {
			return nil, false, err
		}
		roundPath := disk.RoundStatePath(path)
		oldFile, err := os.Open(roundPath) // держим старый inode до завершения атомарной замены
		if err != nil {
			return nil, false, err
		}
		defer oldFile.Close()
		before, err = statefile.FileStampOf(roundPath)
		if err != nil {
			return nil, false, err
		}
		foreign := *st
		foreign.Told = map[string]time.Time{"foreign": newAt}
		if err := foreign.SaveFrequent(path); err != nil {
			return nil, false, err
		}
		setDiskMtime(t, roundPath, time.Unix(0, before.Mtime))
		after, err := statefile.FileStampOf(roundPath)
		if err != nil {
			return nil, false, err
		}
		if after.Size != before.Size || after.Mtime != before.Mtime || after.Inode == before.Inode {
			return nil, false, fmt.Errorf("замена не сохранила size/mtime и новый inode: before=%+v after=%+v", before, after)
		}
		return st, loaded, nil
	}
	if err := a.diskRound(t.Context(), &cfg); err != nil {
		t.Fatal(err)
	}
	got, _, err := disk.LoadRound(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Told["foreign"].Equal(newAt) {
		t.Fatalf("чужая замена с прежним mtime не распознана: got=%v want=%v", got.Told, newAt)
	}
}

func setDiskMtime(t *testing.T, path string, at time.Time) {
	t.Helper()
	if err := os.Chtimes(path, at, at); err != nil {
		t.Fatal(err)
	}
}

func TestDiskRoundYieldsAndMarksInterrupted(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir()) // нет pressure.yaml пользователя
	if err := os.MkdirAll(filepath.Join(state, "akit"), 0o700); err != nil {
		t.Fatal(err)
	}
	quietUntil := time.Now().Add(time.Hour).Format(time.RFC3339) + "\n"
	if err := os.WriteFile(filepath.Join(state, "akit", "quiet-until"), []byte(quietUntil), 0o600); err != nil {
		t.Fatal(err)
	}
	a, _ := testIOApp(t)
	var logged bytes.Buffer
	a.log = slog.New(slog.NewTextHandler(&logged, nil))
	a.reg = session.Registry{Dir: filepath.Join(t.TempDir(), "sessions"), ProcRoot: "/proc"}
	if err := os.MkdirAll(a.dir("disk"), 0o700); err != nil { // папку заводит run демона
		t.Fatal(err)
	}
	cache := filepath.Join(a.home, ".cache", "big")
	if err := os.MkdirAll(cache, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cache, "fixture"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default(a.home)
	cfg.Disk.Roots, cfg.Disk.Containers, cfg.Disk.Track = []string{filepath.Join(a.home, ".cache")}, nil, nil
	cfg.Disk.FreeMode = disk.FreeOff
	stopped, cancel := context.WithCancel(t.Context())
	cancel()
	before := time.Now().Add(-48 * time.Hour)
	if err := (&disk.State{LastWalk: before, Told: map[string]time.Time{}}).Save(filepath.Join(a.dir("disk"), "state.json")); err != nil {
		t.Fatal(err)
	}
	if err := a.diskRound(stopped, &cfg); err != nil {
		t.Fatal(err)
	}
	if a.diskState == nil || !a.diskState.LastWalk.Equal(before) {
		t.Fatalf("cancelled round did not restore in-memory state: %+v", a.diskState)
	}
	if !strings.Contains(logged.String(), "interrupted=true") {
		t.Fatalf("оборванный обход не помечен:\n%s", logged.String())
	}
	logged.Reset()
	if err := a.diskRound(t.Context(), &cfg); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logged.String(), "interrupted=false") {
		t.Fatalf("обход после отмены не завершился:\n%s", logged.String())
	}
}

func TestDiskMeasureCancelsWalkWhenYieldFails(t *testing.T) {
	a, _ := testIOApp(t)
	want := fmt.Errorf("yield failed")
	var sawCanceled bool
	measure := func(ctx context.Context, _ []string, yield func()) map[string]disk.Usage {
		yield()
		sawCanceled = ctx.Err() != nil
		return nil
	}
	_, err := a.measureDiskEntriesWith(t.Context(), nil, "test", time.Now(), func(context.Context) (bool, error) { return false, want }, measure, func() (time.Duration, int) { return 0, 0 })
	if err == nil || !strings.Contains(err.Error(), want.Error()) || !sawCanceled {
		t.Fatalf("yield error did not cancel disk walk: err=%v canceled=%v", err, sawCanceled)
	}
}

func TestDiskMeasureContinuesAfterPressureErrorPause(t *testing.T) {
	configHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", configHome)
	pressureDir := filepath.Join(configHome, "akit")
	if err := os.MkdirAll(pressureDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pressureDir, "pressure.yaml"), []byte("runnable: broken\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	a, _ := testIOApp(t)
	var logged bytes.Buffer
	a.log = slog.New(slog.NewTextHandler(&logged, nil))
	warned := false
	const testPause = 10 * time.Millisecond
	yielder := yield.NewWithPause(procRoot, func(error) { warned = true }, testPause)
	var sawCanceled bool
	measure := func(ctx context.Context, _ []string, checkpoint func()) map[string]disk.Usage {
		checkpoint()
		sawCanceled = ctx.Err() != nil
		return map[string]disk.Usage{"fixture": {Files: 1}}
	}
	usage, err := a.measureDiskEntriesWith(t.Context(), []string{"fixture"}, "test", time.Now(), yielder.Wait, measure, func() (time.Duration, int) {
		return yielder.Paused, yielder.Pauses
	})
	if err != nil || !warned || sawCanceled || len(usage) != 1 || yielder.Pauses != 1 || yielder.Paused < testPause || !strings.Contains(logged.String(), "pauses=1") {
		t.Fatalf("disk did not continue after pressure-error pause: err=%v warned=%v canceled=%v usage=%v pauses=%d duration=%v log=%s", err, warned, sawCanceled, usage, yielder.Pauses, yielder.Paused, logged.String())
	}
}

func TestDiskCreatorsPrefersLiveSnapshotAndFallsBackFromEmpty(t *testing.T) {
	runDir, stateDir := t.TempDir(), t.TempDir()
	runPath := filepath.Join(runDir, record.StateFile)
	diskPath := filepath.Join(stateDir, record.StateFile)
	now := time.Now()
	write := func(path, command string, updated time.Time) {
		t.Helper()
		b, err := json.Marshal(record.State{Updated: updated, Entries: []record.Entry{{Path: "/home/u/.cache/item", Born: now,
			Owner: &record.Owner{Proc: record.Proc{Args: command}}}}})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(runPath, "run-file", now.Add(-2*time.Minute))
	write(diskPath, "disk-file", now.Add(-time.Minute))
	cfg := &config.Config{}
	cfg.Disk.Track = []string{runPath, diskPath}
	var logbuf bytes.Buffer
	a := &app{log: slog.New(slog.NewTextHandler(&logbuf, nil))}
	facts := &disk.Facts{Created: map[string]disk.Creator{}}
	track.PublishSnapshot(runDir, &record.State{Updated: now, Entries: []record.Entry{{Path: "/home/u/.cache/item", Born: now,
		Owner: &record.Owner{Proc: record.Proc{Args: "memory"}}}}})
	if err := os.WriteFile(diskPath, []byte("invalid JSON must not be read while memory is live"), 0o600); err != nil {
		t.Fatal(err)
	}
	a.diskCreators(cfg, facts)
	if got := facts.Created["/home/u/.cache/item"].Command; got != "memory" {
		t.Fatalf("creator from memory = %q", got)
	}
	if logbuf.Len() != 0 {
		t.Fatalf("disk decoded a file despite a live snapshot: %s", logbuf.String())
	}

	write(diskPath, "disk-file", now.Add(-time.Minute))
	track.PublishSnapshot(runDir, &record.State{})
	facts = &disk.Facts{Created: map[string]disk.Creator{}}
	a.diskCreators(cfg, facts)
	if got := facts.Created["/home/u/.cache/item"].Command; got != "disk-file" {
		t.Fatalf("creator fallback = %q", got)
	}
}

// Вид письма и учёт у сигнала о месте — свои: не forecast, которым идёт прогноз.
func TestDiskFreeLetterKindAndAccounting(t *testing.T) {
	a, logged := diskRouteApp(t)
	got := liveNamed(t, a, "lead")
	cfg := disk.Default()
	cfg.Lead, cfg.FreeTell, cfg.FreeMode, cfg.FreeMin = "lead", nil, disk.FreeAlert, 150<<30
	if err := a.diskFree(&cfg, &disk.State{}, time.Now(), 140<<30, "/home", "free.json", true, nil); err != nil {
		t.Fatal(err)
	}
	letter(t, got["lead"], "о месте")
	log := logged.String()
	for _, want := range []string{"kind=disk.low_free", "kind=free"} {
		if !strings.Contains(log, want) {
			t.Fatalf("в журнале нет %q: %s", want, log)
		}
	}
	if strings.Contains(log, "forecast") {
		t.Fatalf("сигнал о месте записан как прогноз: %s", log)
	}
}

// free-test -to: строка «кому» — о явном адресате, без пояснения о чужой живости.
func TestDiskFreeTestExplicitRecipient(t *testing.T) {
	a, out := testIOApp(t)
	t.Setenv("XDG_STATE_HOME", t.TempDir()) // нет тихого режима
	got := liveNamed(t, a, "lead", "other")
	cfg := disk.Default()
	cfg.Lead, cfg.FreeTell, cfg.FreeMin = "lead", []string{"git-admin"}, 100<<50
	if err := os.MkdirAll(a.dir("disk"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := (&disk.State{}).Save(filepath.Join(a.dir("disk"), "state.json")); err != nil {
		t.Fatal(err)
	}
	if err := a.diskFreeTest(&cfg, "", "other"); err != nil {
		t.Fatal(err)
	}
	letter(t, got["other"], "явному адресату")
	if !strings.Contains(out.String(), "кому: other\n") || strings.Contains(out.String(), "не в сети") {
		t.Fatalf("строка адресата: %q", out.String())
	}
}
