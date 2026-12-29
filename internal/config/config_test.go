package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/cpuwatch"
	"github.com/aiseeq/aguard/internal/policy"
	"github.com/aiseeq/aguard/internal/queue"
	"github.com/aiseeq/aguard/internal/restart"
	"github.com/aiseeq/aguard/internal/selinux"
	"github.com/aiseeq/aguard/internal/sigguard"
)

const home = "/home/u"

func TestCodexBothMode(t *testing.T) {
	for _, mode := range []string{"", "off", "alert", "log", "bad"} {
		src := "[codex]\n"
		want := mode
		if mode == "" {
			want = "alert"
		} else {
			src += "both_mode = \"" + mode + "\"\n"
		}
		c, err := Load(write(t, src), home, 1000)
		if mode == "bad" {
			if err == nil || !strings.Contains(err.Error(), "both_mode") {
				t.Fatal(err)
			}
		} else if err != nil || c.Codex.BothMode != want {
			t.Fatal(mode, c.Codex.BothMode, err)
		}
	}
}

func TestForkguardAcceptsAct(t *testing.T) {
	c, err := Load(write(t, "[forkguard]\nmode = \"act\"\n"), home, 1000)
	if err != nil || c.Forkguard.Mode != "act" {
		t.Fatalf("act config = %+v, error=%v", c.Forkguard, err)
	}
}

func TestLoadForkguardIgnoresOtherObserverSettings(t *testing.T) {
	path := write(t, "[forkguard]\nmode = \"log\"\n[io]\ninterval = \"not-a-duration\"\n")
	c, err := LoadForkguard(path)
	if err != nil {
		t.Fatal(err)
	}
	if c.Mode != "log" || c.Interval.D() != time.Second {
		t.Fatalf("forkguard settings: %+v", c)
	}
}

func TestLoadForkguardUsesConfiguredLead(t *testing.T) {
	path := write(t, "lead = \"forkguard-lead\"\n[forkguard]\nmode = \"act\"\n")
	c, err := LoadForkguard(path)
	if err != nil {
		t.Fatal(err)
	}
	if c.Lead != "forkguard-lead" {
		t.Fatalf("forkguard lead=%q, want configured lead", c.Lead)
	}
}

func TestLoadForkguardDefaultsPCFromCPUHosts(t *testing.T) {
	c, err := LoadForkguard(write(t, "[forkguard]\nmode = \"log\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	if c.PC != cpuwatch.DefaultHosts()[0] || c.PC != "pc" {
		t.Fatalf("forkguard PC host=%q, want shared CPU default %q", c.PC, cpuwatch.DefaultHosts()[0])
	}
}

func TestLoadForkguardRejectsUnknownOwnKey(t *testing.T) {
	path := write(t, "[forkguard]\nhrad = 100\n[io]\nunknown = 1\n")
	if _, err := LoadForkguard(path); err == nil || !strings.Contains(err.Error(), "forkguard.hrad") {
		t.Fatalf("опечатка в [forkguard]: %v", err)
	}
}

func TestClaudeTmpDefaults(t *testing.T) {
	c := Default(home).ClaudeTmp
	if c.Mode != "log" || c.OutsideMode != "log" || c.Age.D() != 7*24*time.Hour || c.Window != "02:00-05:00" {
		t.Fatalf("claude_tmp defaults: %+v", c)
	}
}

func TestTranscriptRotateDefaultsAndValidation(t *testing.T) {
	c := Default(home).TranscriptRotate
	if c.Mode != "log" || c.Age.D() != 168*time.Hour || c.Every.D() != time.Hour || c.TrashAge.D() != 7*time.Hour {
		t.Fatalf("transcript_rotate defaults: %+v", c)
	}
	loaded, err := Load(write(t, "[transcript_rotate]\nmode = \"off\"\nage = \"168h\"\nevery = \"1h\"\n"), home, 1000)
	if err != nil || loaded.TranscriptRotate.Mode != "off" {
		t.Fatalf("loaded=%+v err=%v", loaded.TranscriptRotate, err)
	}
	acting, err := Load(write(t, "[transcript_rotate]\nmode = \"act\"\ntrash_age = \"2h\"\n"), home, 1000)
	if err != nil || acting.TranscriptRotate.Mode != "act" || acting.TranscriptRotate.TrashAge.D() != 2*time.Hour {
		t.Fatalf("act: %+v err=%v", acting.TranscriptRotate, err)
	}
	if _, err := Load(write(t, "[transcript_rotate]\ntrash_age = \"0s\"\n"), home, 1000); err == nil {
		t.Fatal("zero transcript_rotate trash_age accepted")
	}
	if _, err := Load(write(t, "[transcript_rotate]\nmode = \"delete\"\n"), home, 1000); err == nil {
		t.Fatal("invalid transcript_rotate mode accepted")
	}
	for _, age := range []string{"0s", "-1h"} {
		if _, err := Load(write(t, "[transcript_rotate]\nage = \""+age+"\"\n"), home, 1000); err == nil {
			t.Fatalf("invalid transcript_rotate age %q accepted", age)
		}
	}
}

func TestClaudeTmpAcceptsModesAndAge(t *testing.T) {
	c, err := Load(write(t, "[claude_tmp]\nmode = \"act\"\noutside_mode = \"log\"\nage = \"48h\"\n"), home, 1000)
	if err != nil {
		t.Fatal(err)
	}
	if c.ClaudeTmp.Mode != "act" || c.ClaudeTmp.OutsideMode != "log" || c.ClaudeTmp.Age.D() != 48*time.Hour || c.ClaudeTmp.Window != "02:00-05:00" {
		t.Fatalf("claude_tmp keys/default window: %+v", c.ClaudeTmp)
	}
	if c.Disk.ScratchLife != 48*time.Hour {
		t.Fatalf("срок scratchpad в следах диска = %s, ожидался claude_tmp.age", c.Disk.ScratchLife)
	}
	if _, err := Load(write(t, "[claude_tmp]\nwindow = \"01:00-02:00\"\n"), home, 1000); err == nil {
		t.Fatal("unexpected claude_tmp.window key was accepted")
	}
	if _, err := Load(write(t, "[claude_tmp]\noutside_mode = \"delete\"\n"), home, 1000); err == nil {
		t.Fatal("invalid outside_mode accepted")
	}
}

func TestClaudeTmpAgeMinimumIs24Hours(t *testing.T) {
	if _, err := Load(write(t, "[claude_tmp]\nage = \"23h\"\n"), home, 1000); err == nil {
		t.Fatal("claude_tmp age below 24h was accepted")
	}
	if _, err := Load(write(t, "[claude_tmp]\nage = \"24h\"\n"), home, 1000); err != nil {
		t.Fatalf("claude_tmp age at 24h was rejected: %v", err)
	}
}

func write(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLoad(t *testing.T) {
	p := write(t, `lead = "boss"
[admins]
"~/proj" = "proj-admin"
[tmp]
mode = "alert"
interval = "2m"
roots = ["/tmp", "/var/tmp"]
var_tmp_age = "168h"
[tmp.policy]
min_entry = "2MB"
budget_gb_min = 6
[memory]
interval = "30s"
`)
	c, err := Load(p, home, 1000)
	if err != nil {
		t.Fatal(err)
	}
	if c.Tmp.Mode != policy.ModeAlert || c.Tmp.Interval.D() != 2*time.Minute || c.Tmp.Policy.MinEntry != policy.Size(2<<20) {
		t.Errorf("tmp разобран неверно: %+v", c.Tmp)
	}
	if len(c.Tmp.Roots) != 2 || c.Tmp.Roots[0] != "/tmp" || c.Tmp.Roots[1] != "/var/tmp" || c.Tmp.VarTmpAge.D() != 7*24*time.Hour {
		t.Errorf("корни/срок tmp разобраны неверно: roots=%v age=%v", c.Tmp.Roots, c.Tmp.VarTmpAge.D())
	}
	if c.Tmp.Policy.MinOwner != policy.Size(5<<20) || c.Tmp.Escalation.After != 2 {
		t.Error("значения tmp по умолчанию потерялись")
	}
	for _, admins := range []map[string]string{c.Tmp.Escalation.Admins} {
		if admins["/home/u/proj"] != "proj-admin" || len(admins) != 1 {
			t.Errorf("общие admins не дошли до раздела: %v", admins)
		}
	}
	if c.Tmp.Lead != "boss" {
		t.Errorf("общий lead не дошёл до tmp: %q", c.Tmp.Lead)
	}
	if c.Memory.Interval.D() != 30*time.Second || !strings.HasSuffix(c.Memory.Slice, "user@1000.service/agents.slice") {
		t.Errorf("memory разобран неверно: %+v", c.Memory)
	}
}

func TestLoadErrors(t *testing.T) {
	cases := map[string]string{
		"неизвестный режим":  "[tmp]\nmode = \"loud\"\n",
		"ключ старого вида":  "mode = \"act\"\n",
		"частый memory":      "[memory]\ninterval = \"1s\"\n",
		"лишний ceiling max": "[ceiling]\nmax = \"12G\"\n",
	}
	for name, body := range cases {
		if _, err := Load(write(t, body), home, 1000); err == nil {
			t.Errorf("%s: ждали ошибку", name)
		}
	}
}

func TestBtrfsIntervalIndependentOfDisk(t *testing.T) {
	c, err := Load(write(t, "[disk]\ninterval = \"10m\"\n[btrfs]\ninterval = \"1m\"\n"), home, 1000)
	if err != nil {
		t.Fatalf("btrfs interval should not depend on disk interval: %v", err)
	}
	if c.Disk.Interval.D() != 10*time.Minute || c.Btrfs.Interval.D() != time.Minute {
		t.Fatalf("intervals not preserved: disk=%s btrfs=%s", c.Disk.Interval.D(), c.Btrfs.Interval.D())
	}
	if c.IO.Home != home || c.IO.Device != "" {
		t.Fatalf("диск io: home %q, device %q", c.IO.Home, c.IO.Device)
	}
	if c.IO.BtrfsSysfsRoot != c.Btrfs.SysfsRoot || c.IO.BtrfsCommitReportMS != 2000 {
		t.Fatalf("IO Btrfs config root/threshold = %q/%d", c.IO.BtrfsSysfsRoot, c.IO.BtrfsCommitReportMS)
	}
	if _, err := Load(write(t, "[btrfs]\ninterval = \"59s\"\n"), home, 1000); err == nil {
		t.Fatal("btrfs interval below 1m accepted")
	}
}

func TestDiskTraceMode(t *testing.T) {
	c, err := Load(write(t, "[disk]\ntrace_mode = \"alert\"\n"), home, 1000)
	if err != nil {
		t.Fatal(err)
	}
	if c.Disk.TraceMode != "alert" {
		t.Fatalf("disk.trace_mode = %q, want alert", c.Disk.TraceMode)
	}
	defaults, err := Load(filepath.Join(t.TempDir(), "absent"), home, 1000)
	if err != nil {
		t.Fatal(err)
	}
	if defaults.Disk.TraceMode != "log" {
		t.Fatalf("disk.trace_mode default = %q, want log", defaults.Disk.TraceMode)
	}
	if _, err := Load(write(t, "[disk]\ntrace_mode = \"off\"\n"), home, 1000); err == nil {
		t.Fatal("invalid disk.trace_mode accepted")
	}
}

func TestLoadMissing(t *testing.T) {
	c, err := Load(filepath.Join(t.TempDir(), "нет.toml"), home, 1000)
	if err != nil || c.Tmp.Mode != policy.ModeObserve {
		t.Errorf("без файла — observe по умолчанию: %v %v", c.Tmp.Mode, err)
	}
	if c.Tmp.Escalation.Admins["/home/u/git"] != "git-admin" {
		t.Errorf("админы по умолчанию: %v", c.Tmp.Escalation.Admins)
	}
	if c.Queue.BootGrace.D() != time.Hour {
		t.Errorf("queue.boot_grace по умолчанию %s, хотим 1h", c.Queue.BootGrace.D())
	}
	if c.Queue.RestartGrace.D() != 3*time.Minute {
		t.Errorf("queue.restart_grace по умолчанию %s, хотим 3m", c.Queue.RestartGrace.D())
	}
}

// Хозяева контейнеров из [io.owners] доходят до писем о перегрузке.
func TestContainerOwnersReachCPU(t *testing.T) {
	c, err := Load(write(t, "[io.owners]\n\"games-*\" = \"games-master\"\n"), home, 1000)
	if err != nil || c.Cpu.Containers["games-*"] != "games-master" {
		t.Fatalf("cpu.Containers: %v, %v", c.Cpu.Containers, err)
	}
}

func TestSigguardConfig(t *testing.T) {
	c, err := Load(write(t, "[sigguard]\nmode = \"log\"\nwindow = \"7s\"\nstale = \"12m\"\n"), home, 1000)
	if err != nil {
		t.Fatal(err)
	}
	if c.Sigguard.Mode != "log" || c.Sigguard.Window.D() != 7*time.Second || c.Sigguard.Stale.D() != 12*time.Minute || c.Sigguard.Lead != c.Lead {
		t.Fatalf("sigguard config: %+v", c.Sigguard)
	}
	defaults, err := Load(filepath.Join(t.TempDir(), "absent"), home, 1000)
	if err != nil {
		t.Fatal(err)
	}
	if defaults.Sigguard.Mode != sigguard.ModeAlert || defaults.Sigguard.Window.D() != 3*time.Second || defaults.Sigguard.Stale.D() != 10*time.Minute {
		t.Fatalf("sigguard defaults: %+v", defaults.Sigguard)
	}
}

func TestSelinuxConfig(t *testing.T) {
	c, err := Load(write(t, "[selinux]\nmode = \"alert\"\nwindow = \"7s\"\nfighter_denials = 50\n"), home, 1000)
	if err != nil {
		t.Fatal(err)
	}
	if c.Selinux.Mode != selinux.ModeAlert || c.Selinux.Window.D() != 7*time.Second || c.Selinux.FighterDenials != 50 || c.Selinux.Lead != c.Lead {
		t.Fatalf("selinux config: %+v", c.Selinux)
	}
	defaults, err := Load(filepath.Join(t.TempDir(), "absent"), home, 1000)
	if err != nil {
		t.Fatal(err)
	}
	if defaults.Selinux.Mode != selinux.ModeAct || defaults.Selinux.FighterDenials != 20 || defaults.Selinux.FighterRepeat.D() != time.Hour {
		t.Fatalf("selinux defaults: %+v", defaults.Selinux)
	}
	// Порог 1–2 снимал бы бойца за одиночный отказ.
	for _, bad := range []string{"mode = \"kill\"", "fighter_denials = 2"} {
		if _, err := Load(write(t, "[selinux]\n"+bad+"\n"), home, 1000); err == nil {
			t.Errorf("принят конфиг %s", bad)
		}
	}
}

func TestLoadQueueRestartGrace(t *testing.T) {
	c, err := Load(write(t, "[queue]\nrestart_grace = \"0s\"\n"), home, 1000)
	if err != nil || c.Queue.RestartGrace.D() != 0 {
		t.Fatalf("queue.restart_grace = %s, хотим 0: %v", c.Queue.RestartGrace.D(), err)
	}
	if _, err := Load(write(t, "[queue]\nrestart_grace = \"-1s\"\n"), home, 1000); err == nil {
		t.Fatal("принят отрицательный queue.restart_grace")
	}
}

func TestLoadQueueBootGrace(t *testing.T) {
	c, err := Load(write(t, "[queue]\nboot_grace = \"45m\"\n"), home, 1000)
	if err != nil {
		t.Fatal(err)
	}
	if c.Queue.BootGrace.D() != 45*time.Minute {
		t.Errorf("queue.boot_grace = %s, хотим 45m", c.Queue.BootGrace.D())
	}
}

// TestExample — пример из deploy читается без ошибок: он же ставится первым конфигом.
func TestExample(t *testing.T) {
	c, err := Load(filepath.Join("..", "..", "deploy", "config.example.toml"), home, 1000)
	if err != nil {
		t.Fatal(err)
	}
	if c.Restart.Mode != restart.ModeLog {
		t.Errorf("раздел restart примера: %+v", c.Restart)
	}
	if c.Cpu.SpinnerAfter.D() != 10*time.Minute || c.Cpu.SpinnerCPU != 0.8 || c.Cpu.SpinnerIO != 1<<20 {
		t.Errorf("пороги spinner из примера: after=%s cpu=%v io=%d", c.Cpu.SpinnerAfter.D(), c.Cpu.SpinnerCPU, c.Cpu.SpinnerIO)
	}
	defaults := cpuwatch.Default(home)
	if c.Cpu.After.D() != 0 || c.Cpu.Repeat.D() != 10*time.Minute {
		t.Errorf("overload intervals from example = %s/%s, want 0s/10m", c.Cpu.After.D(), c.Cpu.Repeat.D())
	}
	if c.Cpu.UnderloadAfter != defaults.UnderloadAfter || c.Cpu.UnderloadRepeat != defaults.UnderloadRepeat {
		t.Errorf("underload intervals from example = %s/%s, want defaults %s/%s", c.Cpu.UnderloadAfter.D(), c.Cpu.UnderloadRepeat.D(), defaults.UnderloadAfter.D(), defaults.UnderloadRepeat.D())
	}
	if c.Cpu.UnderloadBelow != defaults.UnderloadBelow {
		t.Errorf("underload_below примера %v, Default %v", c.Cpu.UnderloadBelow, defaults.UnderloadBelow)
	}
	if c.Cpu.OverloadRatio != defaults.OverloadRatio {
		t.Errorf("overload_ratio примера %v, Default %v", c.Cpu.OverloadRatio, defaults.OverloadRatio)
	}
	if c.Cpu.SpinnerAfter != defaults.SpinnerAfter || c.Cpu.SpinnerCPU != defaults.SpinnerCPU || c.Cpu.SpinnerIO != defaults.SpinnerIO {
		t.Errorf("spinner значения примера не совпадают с Default: example=%+v default=%+v", c.Cpu, defaults)
	}
}

// Порог недогрузки один на ноут и PC — 8.
func TestCPUUnderloadBelow(t *testing.T) {
	for body, want := range map[string]float64{"": 8, "[cpu]\nunderload_below = 10.5\n": 10.5} {
		c, err := Load(write(t, body), home, 1000)
		if err != nil || c.Cpu.UnderloadBelow != want {
			t.Errorf("%q: underload_below = %v, want %v, err=%v", body, c.Cpu.UnderloadBelow, want, err)
		}
	}
	for _, bad := range []string{"0", "-1", "nan", "inf"} {
		if _, err := Load(write(t, "[cpu]\nunderload_below = "+bad+"\n"), home, 1000); err == nil {
			t.Errorf("underload_below = %s accepted", bad)
		}
	}
}

func TestCPUOverloadRatio(t *testing.T) {
	for body, want := range map[string]float64{"": 1.5, "[cpu]\noverload_ratio = 1.25\n": 1.25} {
		c, err := Load(write(t, body), home, 1000)
		if err != nil || c.Cpu.OverloadRatio != want {
			t.Errorf("%q: overload_ratio = %v, want %v, err=%v", body, c.Cpu.OverloadRatio, want, err)
		}
	}
	for _, bad := range []string{"0", "-1", "nan", "inf", "-inf"} {
		if _, err := Load(write(t, "[cpu]\noverload_ratio = "+bad+"\n"), home, 1000); err == nil {
			t.Errorf("overload_ratio = %s accepted", bad)
		}
	}
}

func TestQuietAfterBootConfig(t *testing.T) {
	c, err := Load(write(t, ""), home, 1000)
	if err != nil || c.Quiet.AfterBoot.D() != 45*time.Minute {
		t.Fatalf("after_boot default = %s, err=%v", c.Quiet.AfterBoot.D(), err)
	}
	for _, body := range []string{"[quiet]\nafter_boot = \"0\"\n", "[quiet]\nafter_boot = \"12m\"\n"} {
		if _, err := Load(write(t, body), home, 1000); err != nil {
			t.Errorf("valid quiet config %q: %v", body, err)
		}
	}
	if _, err := Load(write(t, "[quiet]\nafter_boot = \"-1s\"\n"), home, 1000); err == nil {
		t.Fatal("negative quiet.after_boot accepted")
	}
	if c.Quiet.Overload != "02:00-09:00" {
		t.Fatalf("overload default = %q", c.Quiet.Overload)
	}
	for body, ok := range map[string]bool{"\"\"": true, "\"23:00-05:30\"": true, "\"ночью\"": false, "\"25:00-09:00\"": false} {
		if _, err := Load(write(t, "[quiet]\noverload = "+body+"\n"), home, 1000); (err == nil) != ok {
			t.Errorf("quiet.overload = %s: err=%v", body, err)
		}
	}
}

// Ступени ворот — слово пользователя: строка HIGH, MED или LOW; прежний сдвиг числом — ошибка с понятным текстом,
// старые ключи таблицы и поправок — неизвестные ключи (пользователь 10.11: «Только этот механизм должен действовать сейчас»).
func TestLoadQueueLevels(t *testing.T) {
	c, err := Load(write(t, "[queue]\nspaces = {\"~/git\" = \"MED\", \"~/work\" = \"LOW\"}\n"), home, 1000)
	if err != nil {
		t.Fatal(err)
	}
	if c.Queue.Spaces["/home/u/git"] != queue.LevelMed || c.Queue.Spaces["/home/u/work"] != queue.LevelLow || c.Queue.Level != queue.LevelHigh {
		t.Fatalf("ступени: %q %v", c.Queue.Level, c.Queue.Spaces)
	}
	if c, err = Load(write(t, "[queue]\nlevel = \"MED\"\n"), home, 1000); err != nil || c.Queue.Level != queue.LevelMed {
		t.Fatalf("level: %q %v", c.Queue.Level, err)
	}
	for name, body := range map[string]string{
		"число в spaces": "[queue]\nspaces = {\"~/git\" = 1}\n",
		"неизвестная":    "[queue]\nspaces = {\"~/git\" = \"MEDIUM\"}\n",
		"число в level":  "[queue]\nlevel = 2\n",
		"таблица ворот":  "[queue]\ntable = \"~/.config/queue/gate.tsv\"\n",
		"поправки ворот": "[queue]\noverride = \"~/.config/queue/override.tsv\"\n",
	} {
		_, err := Load(write(t, body), home, 1000)
		if err == nil {
			t.Errorf("%s: принято", name)
			continue
		}
		if strings.HasPrefix(name, "число") && (!strings.Contains(err.Error(), "HIGH, MED или LOW") || !strings.Contains(err.Error(), "сдвиг")) {
			t.Errorf("%s: текст не говорит, что нужно: %v", name, err)
		}
	}
}
