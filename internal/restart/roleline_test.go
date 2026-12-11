package restart

import (
	"testing"
	"time"
)

// Всё, что cl подставляет в строку роли, узнаётся как его реплика; слова человека о cl — нет.
func TestIsCLLineKnowsEveryLine(t *testing.T) {
	at := time.Date(2026, 12, 9, 22, 36, 0, 0, time.Local)
	for _, why := range []string{RoleWhy(false, "2.1.341", time.Time{}), RoleWhy(false, "2.1.341", at), RoleWhy(true, "2.1.341", at)} {
		if !IsCLLine("Ты лид (" + why + "): старт роли по скиллу coordinator.") {
			t.Errorf("строка роли не узнана: %q", why)
		}
	}
	if !IsCLLine(PauseResume) {
		t.Error("реплика после паузы не узнана")
	}
	for _, said := range []string{"Триггерни сброс личной учётки openai когда она кончится", "cl поднял сессию заново, сбрось учётку"} {
		if IsCLLine(said) {
			t.Errorf("слово человека принято за строку роли: %q", said)
		}
	}
}
