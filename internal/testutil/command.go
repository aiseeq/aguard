package testutil

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// FakeCommand кладёт во временную папку команду name с телом на sh и возвращает PATH, где она первая.
func FakeCommand(t *testing.T, name, body string) string {
	t.Helper()
	dir := t.TempDir()
	WriteExecutable(t, filepath.Join(dir, name), "#!/bin/sh\n"+body+"\n")
	return dir + string(os.PathListSeparator) + os.Getenv("PATH")
}

// WriteExecutable пишет программу, которую тест сейчас же запустит. Замок не даёт параллельному тесту начать в это время
// свой процесс: тот унаследовал бы открытый на запись файл, и запуск упал бы с «text file busy» (на PC — каждый четвёртый
// из 24 одновременных, на ноутбуке не проявляется).
func WriteExecutable(t testing.TB, path, contents string) {
	t.Helper()
	syscall.ForkLock.RLock()
	err := os.WriteFile(path, []byte(contents), 0o700)
	syscall.ForkLock.RUnlock()
	if err != nil {
		t.Fatal(err)
	}
}
