package main

import (
	"bytes"
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/iowatch"
	"github.com/aiseeq/aguard/internal/policy"
)

func historyAnswer(t *testing.T, a iowatch.Answer) iowatch.Answer {
	t.Helper()
	var buf bytes.Buffer
	if err := a.StreamJSON(&buf); err != nil {
		t.Fatal(err)
	}
	var got iowatch.Answer
	if err := json.Unmarshal(buf.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	return got
}

func TestIOHistoryProfiles(t *testing.T) {
	a, _ := testIOApp(t)
	s := testIOService(t, a)
	s.cfg = iowatch.Default()
	now := time.Now().Round(0)
	at := now.Add(-time.Hour)
	profiles := []iowatch.Profile{
		{Kind: "expired", End: now.Add(-s.cfg.ProfilesKeep.D() - 1)},
		{Kind: "x", Name: "a", End: at},
		{Kind: "y", Name: "b", End: at},
		{Kind: "x", Name: "c", End: at.Add(time.Second)},
	}
	if err := iowatch.SaveProfiles(s.profilesPath, profiles); err != nil {
		t.Fatal(err)
	}
	if err := s.loadProfiles(now); err != nil {
		t.Fatal(err)
	}
	if len(s.ended) != 0 || len(s.profileArchive.rows) != 3 {
		t.Fatal("loaded full profiles or retained expired rows")
	}
	s.ended = []iowatch.Profile{{Kind: "x", Name: "d", End: at}, {Kind: "x", Name: "e", End: at.Add(-time.Second)}}
	snapshot := s.profileHistory("x", at)
	save := s.saveProfileHistory(now)
	s.ended = append(s.ended, iowatch.Profile{Kind: "x", Name: "f", End: at.Add(-time.Second)})
	apply, err := save()
	if err != nil {
		t.Fatal(err)
	}
	apply()
	if len(s.ended) != 1 || s.ended[0].Name != "f" {
		t.Fatalf("pending: %v", s.ended)
	}
	check := func(src iowatch.HistorySource, want string) {
		t.Helper()
		got := historyAnswer(t, iowatch.Answer{ProfilesSource: src})
		var names string
		for _, p := range got.Profiles {
			names += p.Name
		}
		if names != want {
			t.Fatalf("names %q, want %q", names, want)
		}
	}
	check(snapshot.source, "adc")
	check(s.profileHistory("", time.Time{}).source, "efabdc")
	check(s.profileHistory("", at.Add(time.Nanosecond)).source, "c")
	check(s.profileHistory("y", at).source, "b")
	if saved, err := iowatch.LoadProfiles(s.profilesPath, time.Time{}); err != nil || len(saved) != 5 || saved[0].Name != "e" {
		t.Fatalf("file: %v %v", saved, err)
	}
	s.trimProfiles(now.Add(31 * 24 * time.Hour))
	check(s.profileHistory("", time.Time{}).source, "")
}

func TestIOHistoryReadFailure(t *testing.T) {
	a, _ := testIOApp(t)
	s := testIOService(t, a)
	s.cfg = iowatch.Default()
	now := time.Now()
	if err := iowatch.SaveProfiles(s.profilesPath, []iowatch.Profile{{Name: "disk", End: now}}); err != nil {
		t.Fatal(err)
	}
	if err := s.loadProfiles(now); err != nil {
		t.Fatal(err)
	}
	// Ошибка чтения самого снимка. Повреждение публичного файла отдельно
	// проверяется в TestDamage и не должно мешать следующей записи.
	s.profileArchive.file = bytes.NewReader([]byte("{"))
	before, err := os.ReadFile(s.profilesPath)
	if err != nil {
		t.Fatal(err)
	}
	s.ended = []iowatch.Profile{{Name: "pending", End: now}}
	if _, err := s.saveProfileHistory(now)(); err == nil {
		t.Fatal("short read replaced the file")
	}
	if data, err := os.ReadFile(s.profilesPath); err != nil || !bytes.Equal(data, before) || len(s.ended) != 1 {
		t.Fatalf("lost data: %q %v", data, err)
	}
}

func TestProfileKeepReload(t *testing.T) {
	for _, name := range []string{"wider", "fixed"} {
		t.Run(name, func(t *testing.T) {
			a, _ := testIOApp(t)
			s := testIOService(t, a)
			s.cfg = iowatch.Default()
			s.cfg.ProfilesKeep = policy.Duration(time.Hour)
			s.rec = iowatch.NewRecorder(s.cfg)
			s.rec.Attach(s.series, s.profiles, s.live)
			now := time.Now().Truncate(time.Second)
			old := now.Add(-90 * time.Minute)
			s.ended = []iowatch.Profile{{Name: "already-expired", End: old}}
			const dormant = "/system.slice/dormant.service"
			const short = "/system.slice/short.service"
			s.rec.Detail(iowatch.Step{At: old, Cgroups: []iowatch.Cgroup{{Path: dormant, WriteBytes: 30 << 20}}})
			s.rec.Detail(iowatch.Step{At: now.Add(-time.Minute), Cgroups: []iowatch.Cgroup{{Path: short, WriteBytes: 30 << 20}}})
			s.endProfiles(map[string]string{short: "service"}, now)
			want := "short.service"
			if name == "wider" {
				cfg := s.cfg
				cfg.ProfilesKeep = policy.Duration(2 * time.Hour)
				s.reconfigure(s.gen, cfg, nil)
				want = "dormant.service" + want
			}
			s.endProfiles(map[string]string{dormant: "service"}, now.Add(time.Minute))
			reply := historyAnswer(t, iowatch.Answer{ProfilesSource: s.profileHistory("", time.Time{}).source})
			s.saveStop(now.Add(2 * time.Minute))
			saved, err := iowatch.LoadProfiles(s.profilesPath, time.Time{})
			if err != nil {
				t.Fatal(err)
			}
			for _, list := range [][]iowatch.Profile{reply.Profiles, saved} {
				var got string
				for _, p := range list {
					got += p.Name
				}
				if got != want {
					t.Fatalf("profiles %q, want %q", got, want)
				}
			}
		})
	}
}

func TestProfileLegacy(t *testing.T) {
	a, _ := testIOApp(t)
	s := testIOService(t, a)
	now := time.Now().Truncate(time.Second)
	writeIOFile(t, s.profilesPath, `{"name":"old","end":"`+now.Format(time.RFC3339)+`"}`+"\n")
	s.load()
	profiles := []iowatch.Profile{{Name: "old", End: now}}
	answer := make(chan any, 1)
	go func() { answer <- s.answer([]byte(`{"v":1,"q":"profiles"}`)) }()
	select {
	case f := <-s.extra:
		f()
	case <-time.After(3 * time.Second):
		t.Fatal("no profile request")
	}
	got := (<-answer).(iowatch.Answer)
	var out bytes.Buffer
	if err := got.StreamJSON(&out); err != nil {
		t.Fatal(err)
	}
	want, err := json.Marshal(iowatch.Answer{V: 1, Profiles: profiles})
	if err != nil || !bytes.Equal(out.Bytes(), want) {
		t.Fatalf("reply %s, want %s: %v", out.Bytes(), want, err)
	}
	s.saveStop(now)
	raw, err := os.ReadFile(s.profilesPath)
	if err != nil {
		t.Fatal(err)
	}
	line, err := json.Marshal(&profiles[0])
	if err != nil || !bytes.Equal(raw, append(line, '\n')) {
		t.Fatalf("file %s, want %s: %v", raw, line, err)
	}
}

// Пока писался часовой снимок, срок хранения уменьшился, а затем снова вырос.
// Снимок не должен вернуть удалённые строки или вытеснить новое завершение.
func TestProfileTrimDuringSave(t *testing.T) {
	a, _ := testIOApp(t)
	s := testIOService(t, a)
	s.cfg = iowatch.Default()
	now := time.Now().Round(0)
	at := now.Add(-2 * time.Hour)
	if err := iowatch.SaveProfiles(s.profilesPath, []iowatch.Profile{{Name: "old", End: at}}); err != nil {
		t.Fatal(err)
	}
	if err := s.loadProfiles(now); err != nil {
		t.Fatal(err)
	}
	s.ended = []iowatch.Profile{{Name: "dropped", End: at}, {Name: "ok", End: now}}
	write := s.saveProfileHistory(now)
	s.cfg.ProfilesKeep = policy.Duration(time.Hour)
	s.trimProfiles(now)
	s.cfg.ProfilesKeep = policy.Duration(3 * time.Hour)
	s.ended = append(s.ended, iowatch.Profile{Name: "new", End: at})
	s.trimProfiles(now)
	apply, err := write()
	if err != nil {
		t.Fatal(err)
	}
	apply()
	s.saveStop(now)
	got, err := iowatch.LoadProfiles(s.profilesPath, time.Time{})
	if err != nil || len(got) != 2 || got[0].Name != "new" || got[1].Name != "ok" {
		t.Fatalf("profiles after trim: %+v %v", got, err)
	}
}

func TestProfileHourlySnapshots(t *testing.T) {
	a, _ := testIOApp(t)
	s := testIOService(t, a)
	s.cfg = iowatch.Default()
	now := time.Now().Round(0)
	save := func() func() {
		t.Helper()
		s.save()
		select {
		case apply := <-s.extra:
			return apply
		case <-time.After(5 * time.Second):
			t.Fatal("часовая запись не завершилась")
			return nil
		}
	}
	s.ended = []iowatch.Profile{{Name: "a", End: now}}
	first := save()
	s.ended = append(s.ended, iowatch.Profile{Name: "b", End: now})
	second := save()
	first()
	if len(s.ended) != 2 {
		t.Fatal("устаревший снимок вытеснил новые данные")
	}
	second()
	if len(s.ended) != 0 || len(s.profileArchive.rows) != 2 {
		t.Fatal("новый снимок не принят")
	}
	s.saveStop(now)
	got, err := iowatch.LoadProfiles(s.profilesPath, time.Time{})
	if err != nil || len(got) != 2 || got[0].Name != "a" || got[1].Name != "b" {
		t.Fatalf("профили после остановки: %+v %v", got, err)
	}
}

// Первая строка просрочена, но остальные записи ещё не отсортированы.
// Изменение порядка не должно портить ответ или снимок, взятый до завершения.
func TestProfileUnorderedTrim(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	s := profileTestService(t, []iowatch.Profile{
		{Name: "expired", End: now.Add(-2 * time.Hour)},
		{Name: "late", End: now.Add(-time.Minute)},
		{Name: "old", End: now.Add(-3 * time.Hour)},
		{Name: "early", End: now.Add(-time.Hour)},
	})
	s.cfg.ProfilesKeep = policy.Duration(time.Hour)
	s.trimProfiles(now)
	answer := profileTestRequest(t, s)
	save := s.saveProfileHistory(now)
	finishTestProfile(s, now)
	apply, err := save()
	if err != nil {
		t.Fatal(err)
	}
	apply()
	checkProfileNames(t, historyAnswer(t, answer).Profiles, "late", "early")
	checkProfileFile(t, s.profilesPath, "late", "early")
	checkProfileNames(t, historyAnswer(t, profileTestRequest(t, s)).Profiles, "early", "late", "new.service")
}

func TestProfileLoadedSnapshot(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	s := profileTestService(t, []iowatch.Profile{{Name: "B", End: now}})
	damageProfiles(t, s, "valid")
	checkProfileNames(t, historyAnswer(t, profileTestRequest(t, s)).Profiles, "B")
	s.saveStop(now)
	checkProfileFile(t, s.profilesPath, "B")
}
