package codexwatch

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
)

const shortKey = "ключ кончается до задачи"

// worker записывает выпадение учётки в rule и в reason. У годной учётки
// тоже бывает ошибка заблаговременного обновления, но ключа задаче хватает.
func (p pick) keyFailure(chosen string) string {
	dropped := otherAccount(chosen)
	_, detail, marked := strings.Cut(p.Rule, dropped+" выпала: "+shortKey)
	if !marked {
		for _, a := range p.Accounts {
			if a.Name == dropped && a.Status == "короткий срок" && strings.HasPrefix(a.Reason, shortKey) {
				detail = a.Reason
				break
			}
		}
	}
	_, why, ok := strings.Cut(detail, "обновить не вышло: ")
	if !ok {
		return ""
	}
	return strings.TrimSpace(why)
}

// CheckKey — независимый случай. Не ждёт роста лимита или даже ответа
// app-server: worker уже подтвердил, что обновить ключ не получилось.
// При неполных журналах отсутствие признака случай не закрывает.
func (s *BothState) CheckKey(now time.Time, launches []Launch, readings []Reading, complete bool) string {
	s.KeyChecked = now
	counts := map[string]int{}
	for _, l := range launches {
		if l.Tool != "worker" || l.KeyFailure == "" || l.At.Before(now.Add(-launchWindow)) || l.At.After(now) {
			continue
		}
		line := fmt.Sprintf("Учётка %s выпала из выбора, задачи ушли на %s. Причина — %s, обновить не вышло — %s", otherAccount(l.Account), l.Account, shortKey, l.KeyFailure)
		counts[line]++
	}
	if len(counts) == 0 {
		if complete && now.Sub(s.LastKeySign) >= quietPeriod {
			s.KeyOpen = false
		}
		return ""
	}
	s.LastKeySign = now
	if s.KeyOpen {
		return ""
	}
	s.KeyOpen = true
	var b strings.Builder
	fmt.Fprintf(&b, "aguard codex %s. Вход учётки ChatGPT сломан.", local(now))
	for _, line := range slices.Sorted(maps.Keys(counts)) {
		fmt.Fprintf(&b, "\n%s. Задач за час — %d.", line, counts[line])
	}
	for i := range readings {
		r := &readings[i]
		fmt.Fprintf(&b, " %s использовано %.0f%%.", r.Account.Name, r.Used)
	}
	b.WriteString("\nНужно починить вход выпавшей учётки.")
	return b.String()
}
