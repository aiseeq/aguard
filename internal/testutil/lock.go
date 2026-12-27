package testutil

import (
	"os"
	"syscall"
	"testing"
	"time"
)

// HoldLock запирает файл прямым flock, как это делает другой процесс; unlock отпускает замок, повторный вызов безвреден.
func HoldLock(t testing.TB, path string, how int) (unlock func()) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(f.Fd()), how); err != nil {
		t.Fatal(err)
	}
	unlock = func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN) //nolint:ignored-error // копию дескриптора мог унаследовать процесс соседнего теста
		_ = f.Close()
	}
	t.Cleanup(unlock)
	return unlock
}

// WriterWaits проверяет, что fn берёт замок path исключительным: ждёт даже читателя и отпускает замок за собой.
func WriterWaits(t testing.TB, path string, fn func() error) {
	t.Helper()
	waits(t, path, syscall.LOCK_SH, fn)
}

// ReaderWaits проверяет, что fn берёт замок path общим: ждёт писателя, но не другого читателя, и отпускает его за собой.
func ReaderWaits(t testing.TB, path string, fn func() error) {
	t.Helper()
	waits(t, path, syscall.LOCK_EX, fn)
	defer HoldLock(t, path, syscall.LOCK_SH)()
	finishes(t, path, run(fn))
}

func waits(t testing.TB, path string, holder int, fn func() error) {
	t.Helper()
	unlock := HoldLock(t, path, holder)
	done := run(fn)
	select {
	case err := <-done:
		t.Fatalf("не ждёт замка %s: %v", path, err)
	case <-time.After(50 * time.Millisecond):
	}
	unlock()
	finishes(t, path, done)
	HoldLock(t, path, syscall.LOCK_EX|syscall.LOCK_NB)() // свой замок отпущен
}

func run(fn func() error) <-chan error {
	done := make(chan error, 1)
	go func() { done <- fn() }()
	return done
}

func finishes(t testing.TB, path string, done <-chan error) {
	t.Helper()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("замок %s не мешает, а работа стоит", path)
	}
}
