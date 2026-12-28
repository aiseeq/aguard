package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/aiseeq/aguard/internal/selinux"
)

const (
	selinuxDockerTries = 3 // контейнер, исчезнувший между списком и осмотром, — ошибка docker inspect
	selinuxDockerPause = 300 * time.Millisecond
	selinuxKillLimit   = 10 * time.Second // сколько ждать, что контейнер остановлен
)

// selinuxDocker — контейнеры машины и метки их путей.
type selinuxDocker struct {
	list func(context.Context) ([]selinux.Container, error)
	kill func(ctx context.Context, id string) error
	want func(path string) (string, error) // метка, положенная пути по правилам SELinux
}

func (a *app) selinuxContainers(ctx context.Context) ([]selinux.Container, error) {
	ids, err := dockerOutput(ctx, "ps", "-aq", "--no-trunc")
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(ids) == "" {
		return nil, nil
	}
	out, err := dockerOutput(ctx, append([]string{"inspect", "--type", "container", "--format", selinux.DockerInspectFormat}, strings.Fields(ids)...)...)
	if err != nil {
		return nil, err
	}
	return selinux.ParseContainers(out)
}

func dockerOutput(ctx context.Context, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, dockerTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.WaitDelay = queueExternalKillWait
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("docker %s: %w %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return string(out), nil
}

// containers — все контейнеры машины, и завершённые: их метка могла остаться на путях хоста.
func (d *selinuxDocker) containers(ctx context.Context) (all []selinux.Container, err error) {
	for try := range selinuxDockerTries {
		if try > 0 && !dockerPause(ctx, selinuxDockerPause) {
			break
		}
		if all, err = d.list(ctx); err == nil {
			return all, nil
		}
	}
	return nil, err
}

// dockerPause ждёт wait; false — ctx закончился раньше.
func dockerPause(ctx context.Context, wait time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(wait):
		return true
	}
}

// stop останавливает контейнер id и проверяет, что он больше не работает.
func (d *selinuxDocker) stop(ctx context.Context, id string) error {
	ctx, cancel := context.WithTimeout(ctx, selinuxKillLimit)
	defer cancel()
	killErr := d.kill(ctx, id) // уже завершённый — тоже ошибка, поэтому решает проверка
	for {
		all, err := d.containers(ctx)
		if err == nil && !selinux.Running(all, id) {
			return nil
		}
		if !dockerPause(ctx, selinuxDockerPause) {
			return errors.Join(killErr, err, errors.New("остановка не подтверждена"))
		}
	}
}

// selinuxWantLabel — метка по правилам SELinux; пусто — у пути её нет.
func selinuxWantLabel(path string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), dockerTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "matchpathcon", "-n", path).Output()
	if err != nil {
		return "", fmt.Errorf("matchpathcon %s: %w", path, err)
	}
	if want := strings.TrimSpace(string(out)); want != "<<none>>" {
		return want, nil
	}
	return "", nil
}
