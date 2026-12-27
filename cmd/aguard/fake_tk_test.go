package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/aiseeq/akit/v2/taskstate"
)

// fakeTk — tk: ls отдаёт содержимое ls.json; остальные вызовы — строкой в calls.log (аргументы и stdin). На signal
// отвечает по последнему тикету из ls, класса не различая: открытый — noted, закрытый — none и created с номером. Иной ответ тест кладёт сам:
// signal-note — на вызов без --text, signal-text — с ним.
func fakeTk(t *testing.T, dir, lsJSON string) (tk, calls string) {
	t.Helper()
	tk, calls = filepath.Join(dir, "tk"), filepath.Join(dir, "calls.log")
	if err := os.WriteFile(filepath.Join(dir, "ls.json"), []byte(lsJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	type row struct{ Slug, Status, Path string }
	var rows []row
	if err := json.Unmarshal([]byte(lsJSON), &rows); err != nil {
		t.Fatal(err)
	}
	noteResponse, textResponse := "none\n", "created @CLASS@ @PWD@/docs/tasks/@CLASS@.md\n"
	for _, r := range rows {
		if r.Path == "" {
			r.Path = "docs/tasks/" + r.Slug + ".md"
		}
		if taskstate.ClosedStatus(r.Status) {
			noteResponse = "none " + r.Slug + " @PWD@/" + filepath.ToSlash(r.Path) + "\n"
			textResponse = "created @CLASS@-2 @PWD@/docs/tasks/@CLASS@-2.md\n"
		} else {
			noteResponse = "noted " + r.Slug + " @PWD@/" + filepath.ToSlash(r.Path) + "\n"
			textResponse = "noted " + r.Slug + " @PWD@/" + filepath.ToSlash(r.Path) + "\n"
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "signal-note"), []byte(noteResponse), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "signal-text"), []byte(textResponse), 0o600); err != nil {
		t.Fatal(err)
	}
	quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'" }
	script := "#!/bin/sh\nif [ \"$1\" = ls ]; then cat " + quote(filepath.Join(dir, "ls.json")) + "; exit 0; fi\n" +
		"echo \"$PWD|$*\" >> " + quote(calls) + "\n" +
		"if [ \"$1\" = signal ]; then\ncase \" $* \" in *' --text - '*) cat >> " + quote(calls) + ";; esac\n" +
		"case \" $* \" in *' --text - '*) response=" + quote(filepath.Join(dir, "signal-text")) + ";; *) response=" + quote(filepath.Join(dir, "signal-note")) + ";; esac\n" +
		"sed -e \"s|@PWD@|$PWD|g\" -e \"s|@CLASS@|$2|g\" \"$response\"\nfi\n"
	if err := os.WriteFile(tk, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return tk, calls
}

// signalNone — начало своего tk в тесте: на вызов без --text открытого тикета нет, дальше скрипт видит только --text.
// signalCreated — ответ на него: тикет заведён.
const (
	signalNone    = "#!/bin/sh\ncase \" $* \" in *' --text - '*) ;; *) echo none; exit 0;; esac\n"
	signalCreated = "echo created \"$2\" \"$PWD/docs/tasks/$2.md\"\n"
)

// newTickets — сколько раз по журналу fakeTk заводили тикет: tk signal из папки dir с --text; class "" — любой класс.
func newTickets(calls, dir, class string) int {
	name := regexp.QuoteMeta(class)
	if class == "" {
		name = `\S+`
	}
	return len(regexp.MustCompile(regexp.QuoteMeta(dir)+`\|signal `+name+` --note .* --text - `).FindAllString(calls, -1))
}
