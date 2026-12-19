package queue

import (
	"bufio"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/aiseeq/aguard/internal/policy"
	akitfrozen "github.com/aiseeq/akit/v2/frozen"
)

const frozenFields = 4 // путь, кто, дата, почему

// ReadFrozen читает список проектов, где работа допускается только при живом мастере; ключ — путь из FrozenPath.
// Путь строки и ссылки в нём разбирает akit/frozen, как у tk: плохая строка касается только себя, а неполная держит
// проект замороженным. Жалоб на дату и пустые поля у akit нет, они свои.
// Ошибка — только когда сам файл не прочитан; жалобы на строки — во втором значении.
func ReadFrozen(path, home string) (map[string]bool, []string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, fmt.Errorf("список замороженных %s: %w", path, err)
	}
	defer f.Close()
	result := map[string]bool{}
	var problems []string
	scanner := bufio.NewScanner(f)
	for line := 1; scanner.Scan(); line++ {
		text := strings.TrimSpace(scanner.Text())
		if text == "" || strings.HasPrefix(text, "#") {
			continue
		}
		problem := frozenFieldsProblem(text)
		dir, err := FrozenPath(akitfrozen.LinePath(text), home)
		switch {
		case dir == "":
			problem = fmt.Sprintf("путь не разобран (%v), строка не учтена", err)
		case err != nil:
			problem = fmt.Sprintf("ссылки в пути не раскрыты (%v), проект заморожен по записанному пути", err)
		}
		if dir != "" {
			result[dir] = true
		}
		if problem != "" {
			problems = append(problems, fmt.Sprintf("%s:%d: %s", path, line, problem))
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, nil, fmt.Errorf("список замороженных %s: %w", path, err)
	}
	return result, problems, nil
}

// FrozenPath — папка проекта для сверки со списком замороженных: ~/ и ссылки раскрыты. Папки нет на диске — путь как
// записан: запись о ней остаётся в силе. Ссылки не раскрылись по другой причине — путь как записан и ошибка.
// Относительный путь не годится: пустая строка и ошибка.
func FrozenPath(dir, home string) (string, error) {
	resolved, err := akitfrozen.ResolveListedPath(dir, home)
	if err == nil {
		return resolved, nil
	}
	written := filepath.Clean(policy.ExpandHome(dir, home))
	switch {
	case !filepath.IsAbs(written):
		return "", err
	case errors.Is(err, fs.ErrNotExist):
		return written, nil
	}
	return written, err
}

// frozenFieldsProblem — жалоба на поля строки; проект она не размораживает.
func frozenFieldsProblem(text string) string {
	fields := strings.Split(text, "\t")
	if len(fields) < frozenFields {
		return "неполная строка, проект остаётся замороженным"
	}
	if _, err := time.Parse("2006-01-02", strings.TrimSpace(fields[2])); err != nil {
		return fmt.Sprintf("дата не в виде ГГГГ-ММ-ДД (%v), проект остаётся замороженным", err)
	}
	if strings.TrimSpace(fields[1]) == "" || strings.TrimSpace(fields[3]) == "" {
		return "пустое поле, проект остаётся замороженным"
	}
	return ""
}
