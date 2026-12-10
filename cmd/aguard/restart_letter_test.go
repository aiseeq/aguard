package main

import (
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/restart"
)

// Письмо cl доходит до сессии; сессии нет или aguard молчит — ошибка, а не «доставлено».
func TestRestartLetter(t *testing.T) {
	a, _ := testIOApp(t)
	got := liveNamed(t, a, "x-master")
	if ans := a.restartLetter(restart.Request{V: restart.Version, Name: "x-master", Letter: "пауза"}); !ans.LetterSent || ans.Error != "" {
		t.Fatalf("%+v", ans)
	}
	select {
	case msg := <-got["x-master"]:
		if !strings.Contains(msg, "пауза") {
			t.Errorf("письмо %q", msg)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("письма нет")
	}
	if ans := a.restartLetter(restart.Request{V: restart.Version, Name: "y-master", Letter: "пауза"}); ans.LetterSent || ans.Error == "" {
		t.Errorf("сессии нет: %+v", ans)
	}
}
