package selinux

import (
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"time"

	"golang.org/x/sys/unix"
)

// Note — что увидит агент в выводе остановленной команды; c — контейнер, из-за метки которого идёт отказ.
func Note(d Denial, c *Container) string {
	const stopped = "\naguard: команда остановлена вместе с потомками, код выхода — от этой остановки, потому что "
	denied := fmt.Sprintf("программе %s: действие %s, цель %q. ", cut(d.Comm), d.Action, cut(d.Target))
	const last = "Без него нельзя — остановитесь и напишите об этом в итоге. Правила SELinux и алерты не трогайте.\n"
	if c != nil {
		return stopped + "из-за её контейнера " + c.Name + " SELinux отказал " + denied +
			"Контейнер тоже останавливается. Не повторяйте команду в прежнем виде: отказ повторится, а бойца worker за повтор снимают целиком. " + containerAdvice + " " + last
	}
	return stopped + "SELinux отказал её " + denied +
		"Не повторяйте команду в прежнем виде: отказ повторится, а бойца worker за повтор снимают целиком. Уберите из неё обращение к этой цели (rg и grep — сузьте путь, исключите /proc и /sys; " +
		"тест — не запускайте тот, что туда ходит). " + last
}

// tell дописывает text в вывод замороженной команды: в stderr её корня, а если он закрыт или направлен в /dev/null —
// в stdout, но только в трубу или терминал: обычным файлом там может быть результат, который команда сохраняет.
func (f *Finder) tell(pid int, text string) error {
	dir := filepath.Join(f.Root, strconv.Itoa(pid), "fd")
	err := f.appendTo(filepath.Join(dir, "2"), text, true)
	if err == nil {
		return nil
	}
	if out := f.appendTo(filepath.Join(dir, "1"), text, false); out != nil {
		return errors.Join(fmt.Errorf("stderr: %w", err), fmt.Errorf("stdout: %w", out))
	}
	return nil
}

// within ждёт do не дольше limit: на зависшей сетевой папке запись не возвращается, а команда в это время заморожена.
func within(limit time.Duration, do func() error) error {
	done := make(chan error, 1)
	go func() { done <- do() }()
	select {
	case err := <-done:
		return err
	case <-time.After(limit):
		return fmt.Errorf("вывод команды не ответил за %v", limit)
	}
}

func (f *Finder) appendTo(path, text string, file bool) error {
	var before, st unix.Stat_t
	if err := unix.Stat(path, &before); err != nil {
		return fmt.Errorf("stat %s: %w", path, err)
	}
	if err := f.writable(&before, file); err != nil { // до открытия: открытие устройства само может что-то сделать
		return err
	}
	fd, err := unix.Open(path, unix.O_WRONLY|unix.O_APPEND|unix.O_NONBLOCK|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("open %s: %w", path, err)
	}
	defer unix.Close(fd)
	if err := unix.Fstat(fd, &st); err != nil {
		return fmt.Errorf("fstat %s: %w", path, err)
	}
	if st.Dev != before.Dev || st.Ino != before.Ino {
		return errors.New("файл сменился при открытии")
	}
	n, err := unix.Write(fd, []byte(text))
	if err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	if n < len(text) {
		return fmt.Errorf("записано %d байт из %d", n, len(text))
	}
	return nil
}

func (f *Finder) writable(st *unix.Stat_t, file bool) error {
	if int(st.Uid) != f.UID {
		return errors.New("файл другого пользователя")
	}
	switch st.Mode & unix.S_IFMT {
	case unix.S_IFIFO:
		return nil
	case unix.S_IFREG:
		if file {
			return nil
		}
	case unix.S_IFCHR:
		if major := unix.Major(uint64(st.Rdev)); major >= 136 && major <= 143 { // псевдотерминалы
			return nil
		}
	}
	return errors.New("не труба, не терминал и не обычный файл")
}
