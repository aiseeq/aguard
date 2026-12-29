package codexwatch

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestBothDroppedKey(t *testing.T) {
	dir := t.TempDir()
	name := "1102-1159-dropped"
	bothFile(t, filepath.Join(dir, name, "status.json"), "{}")
	task := func(deadline string) Launch {
		reason := "ключ кончается до задачи, " + deadline + "; обновить не вышло: истекло время ожидания"
		rule := "правило 3: ближайший сброс " + deadline + "; personal выпала: " + reason
		bothFile(t, filepath.Join(dir, name, "job.json"), fmt.Sprintf(`{"created":%q,"account":"work","account_pick":{"rule":%q,"accounts":[{"name":"personal","status":"короткий срок","reason":%q}]}}`, t0.Format(time.RFC3339), rule, reason))
		l, _, err := workerLaunch(dir, name)
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	first := task("02.11 12:10 CET")
	second := task("02.11 12:15 CET")
	if first.Why != second.Why || first.KeyFailure != second.KeyFailure || strings.Contains(first.Why, "12:10") {
		t.Fatal(first, second)
	}
	var st BothState
	msg := st.CheckKey(t0, []Launch{first}, []Reading{{Account: Account{Name: "work"}, Used: 15}}, true)
	for _, part := range []string{"personal выпала", "задачи ушли на work", "Задач за час — 1", "ключ кончается до задачи", "истекло время ожидания", "починить вход", "15%"} {
		if !strings.Contains(msg, part) {
			t.Fatal(part, msg)
		}
	}
	path := filepath.Join(dir, "both.json")
	if err := st.Save(path); err != nil {
		t.Fatal(err)
	}
	back, err := LoadBoth(path)
	if err != nil {
		t.Fatal(err)
	}
	if msg := back.CheckKey(t0.Add(BothStep), []Launch{first, second}, nil, true); msg != "" {
		t.Fatal("повтор", msg)
	}
	back.CheckKey(t0.Add(quietPeriod), nil, nil, true)
	if !back.KeyOpen {
		t.Fatal("вторая задача должна продлить случай")
	}
	next := t0.Add(quietPeriod + BothStep)
	back.CheckKey(next, nil, nil, false)
	if !back.KeyOpen {
		t.Fatal("сбой журнала закрыл случай")
	}
	back.CheckKey(next, nil, nil, true)
	if back.KeyOpen {
		t.Fatal("случай не закрылся")
	}
	first.At, second.At = next, next
	if msg := back.CheckKey(next, []Launch{first, second}, nil, true); !strings.Contains(msg, "Задач за час — 2") {
		t.Fatal(msg)
	}
}

func TestBothDroppedKeyIndependent(t *testing.T) {
	key := Launch{At: t0, Account: "personal", Tool: "worker", KeyFailure: "нет ответа"}
	for _, keyFirst := range []bool{true, false} {
		s := bothGrowth(t0)
		mixed := func() string { return s.Check(t0, alternating(t0), true) }
		dropped := func() string { return s.CheckKey(t0, []Launch{key}, nil, true) }
		if keyFirst {
			mixed, dropped = dropped, mixed
		}
		if mixed() == "" || dropped() == "" {
			t.Fatal("случаи заглушили друг друга")
		}
	}
	var s BothState
	if s.CheckKey(t0.Add(time.Hour+time.Second), []Launch{key}, nil, true) != "" {
		t.Fatal("старая задача")
	}
}

func TestBothShortSubscriptionAndGoodKey(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range []struct{ status, reason string }{
		{"годна", "ключ заранее не обновлён: нет ответа"},
		{"короткий срок", "подписка кончается до задачи"},
		{"короткий срок", "ключ или подписка кончаются до задачи"},
	} {
		bothFile(t, filepath.Join(dir, "job/job.json"), fmt.Sprintf(`{"created":%q,"account":"personal","account_pick":{"rule":"правило 1: остаток 80 при темпе 1.2","accounts":[{"name":"work","status":%q,"reason":%q}]}}`, t0.Format(time.RFC3339), tc.status, tc.reason))
		bothFile(t, filepath.Join(dir, "job/status.json"), "{}")
		x, _, err := workerLaunch(dir, "job")
		if err != nil || x.KeyFailure != "" || strings.Contains(x.Why, "1.2") {
			t.Fatal(x, err)
		}
	}
}
