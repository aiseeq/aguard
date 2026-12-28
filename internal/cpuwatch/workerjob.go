package cpuwatch

import (
	"path/filepath"
	"slices"
	"strings"
	"unicode"

	"github.com/aiseeq/aguard/internal/unitname"
)

// WorkerScopeJob — id задания из Description scope worker на PC и хвост после него. Форм у llmark три, побуквенно:
// «worker job <id>», «worker job <id> command» и «worker job <id> ssh» (tool/cmd/worker/pc.go, ssh.go); разделитель —
// один пробел. Любой другой хвост, таб, вторая строка или префикс — чужая форма, без id.
func WorkerScopeJob(description string) (id, tail string, ok bool) {
	rest, ok := strings.CutPrefix(description, "worker job ")
	if !ok {
		return "", "", false
	}
	id, tail, hasTail := strings.Cut(rest, " ")
	if hasTail && tail != "command" && tail != "ssh" || !ValidWorkerJobID(id) {
		return "", "", false
	}
	return id, tail, true
}

// WorkerScopeTree — корень дерева на ноутбуке из Description scope разового `worker pc`: «worker pc tree=<путь>» и та
// же строка с хвостом « command». Без корня или с чужой формой — пусто.
func WorkerScopeTree(description string) string {
	tree, ok := strings.CutPrefix(description, "worker pc tree=")
	tree = strings.TrimSuffix(tree, " command")
	if !ok || !filepath.IsAbs(tree) || strings.ContainsAny(tree, "\n\t") {
		return ""
	}
	return tree
}

// SentScope — scope с таким Description создал `worker pc` на ноутбуке: им graft отправляет тяжёлое на PC. Прямой запуск
// бойца по ssh (хвост « ssh») и уже идущая команда (« command») — не он. Ручной `worker pc` от graft не отличить.
func SentScope(description string) bool {
	if id, tail, ok := WorkerScopeJob(description); ok && id != "" {
		return tail == ""
	}
	return WorkerScopeTree(description) != "" && !strings.HasSuffix(description, " command")
}

// ValidWorkerJobID — id задачи llmark (taskIDBase, tool/cmd/worker/job.go): «MMDD-HHMM-» и слаг из букв,
// цифр, «.», «_», «-»; без «/», чтобы id из Description или события PC не вёл в чужой каталог
// задач и не останавливал чужую задачу (ревью 4).
func ValidWorkerJobID(id string) bool {
	// слаг может быть пустым: taskIDBase даёт «MMDD-HHMM-», если в имени задачи не осталось допустимых знаков
	if len(id) < len("0102-1504-") {
		return false
	}
	for i, r := range id {
		if i < 10 {
			// «MMDD-HHMM-»: цифры, дефисы на местах 4 и 9; байт i совпадает с руной — тут только ASCII
			if (i == 4 || i == 9) != (r == '-') || r != '-' && (r < '0' || r > '9') {
				return false
			}
			continue
		}
		// \p{N} llmark slugRe — вся категория чисел (Ⅻ, ²), не только десятичные цифры
		if !unicode.IsLetter(r) && !unicode.IsNumber(r) && r != '.' && r != '_' && r != '-' {
			return false
		}
	}
	return slices.Contains(unitname.JobIDs("worker-"+id+".service"), id)
}
