package main

import (
	"context"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/selinux"
)

// TestLiveSelinuxContainer — поиск виновника на настоящем docker, без остановки команды: запускать из Bash агента с
// AGUARD_LIVE_SELINUX=<образ, который уже есть на машине>. Проверяет формат docker inspect и командную строку клиента.
func TestLiveSelinuxContainer(t *testing.T) {
	image := os.Getenv("AGUARD_LIVE_SELINUX")
	if image == "" {
		t.Skip("живая проверка: AGUARD_LIVE_SELINUX=<образ> из Bash агента")
	}
	a := testSigguardApp(t.TempDir())
	a.uid = os.Getuid()
	w := a.newSelinuxWatch()
	seconds := strconv.Itoa(60 + os.Getpid()%1000)
	// Метка проекта — как у образа, собранного compose: она контейнер в чужие не записывает.
	run := exec.CommandContext(t.Context(), "docker", "run", "--rm", "--network", "none", "--label", "com.docker.compose.project=x", image, "sleep", seconds)
	if err := run.Start(); err != nil {
		t.Fatal(err)
	}
	var own *selinux.Container
	var all []selinux.Container
	for deadline := time.Now().Add(30 * time.Second); own == nil; time.Sleep(100 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("контейнер не запустился")
		}
		var err error
		if all, err = w.docker.containers(t.Context()); err != nil {
			t.Fatal(err)
		}
		for i := range all {
			if c := &all[i]; c.Running && len(c.Cmd) == 2 && c.Cmd[1] == seconds {
				own = c
			}
		}
	}
	t.Cleanup(func() {
		if err := w.docker.stop(context.Background(), own.ID); err != nil {
			t.Error(err)
		}
		_ = run.Wait()
	})
	d := selinux.Denial{PID: 1, Comm: "postgres", SContext: "system_u:system_r:postgresql_t:s0", TContext: own.MountLabel, At: time.Now()}
	o := w.finder.Blame(selinux.Origin{}, d, all)
	if o.Command == nil || o.Container.ID != own.ID || len(o.Containers) != 1 {
		t.Fatalf("виновник не найден: %+v", o)
	}

	id, err := exec.CommandContext(t.Context(), "docker", "run", "-d", "--rm", "--network", "none", image, "sleep", seconds).Output()
	if err != nil {
		t.Fatal(err)
	}
	background := strings.TrimSpace(string(id))
	t.Cleanup(func() {
		if err := w.docker.stop(context.Background(), background); err != nil {
			t.Error(err)
		}
	})
	if all, err = w.docker.containers(t.Context()); err != nil {
		t.Fatal(err)
	}
	for i := range all {
		if c := &all[i]; c.ID == own.ID && c.Background || c.ID == background && !c.Background {
			t.Errorf("контейнер %s: запущен в фоне — %v", c.Name, c.Background)
		}
	}
	t.Logf("контейнер %s, unit %s, команда %.200q", own.Name, o.Unit, o.Line)
}
