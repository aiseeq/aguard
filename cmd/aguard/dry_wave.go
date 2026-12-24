package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/aiseeq/aguard/internal/restart"
	"github.com/aiseeq/akit/v2/proc"
)

// dryWaveTimeout leaves time for cl to shut down its child after the shared wave deadline.
var dryWaveTimeout = restart.WaveWait + 15*time.Second

func (a *app) dryWaveProbe(ctx context.Context) (string, error, bool) {
	if err := ctx.Err(); err != nil {
		return "", err, true
	}
	cl := filepath.Join(a.home, "bin", "cl")
	help, err := dryClHelp(cl)
	if err != nil {
		return "", fmt.Errorf("справка cl: %w", err), true
	}
	if !bytes.Contains(help, []byte("--cl-dry-start")) {
		return "", errors.New("cl не поддерживает пустой запуск"), true
	}
	if err := ctx.Err(); err != nil {
		return "", err, true
	}
	cmd := exec.Command(cl, "--cl-dry-start")
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	if err := cmd.Start(); err != nil {
		return "", err, true
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	err = nil
	timedOut := false
	select {
	case err = <-done:
	case <-ctx.Done():
		timedOut = true
		_, stopErr := proc.StopChild(cmd.Process.Pid, 3*time.Second, func() error { return cmd.Process.Signal(syscall.SIGTERM) })
		err = errors.Join(ctx.Err(), stopErr, <-done)
	case <-time.After(dryWaveTimeout):
		timedOut = true
		_, stopErr := proc.StopChild(cmd.Process.Pid, 3*time.Second, func() error { return cmd.Process.Signal(syscall.SIGTERM) })
		err = errors.Join(fmt.Errorf("пустая проба не завершилась за %s", dryWaveTimeout), stopErr, <-done)
	}
	text := strings.TrimSpace(output.String())
	var exit *exec.ExitError
	infra := timedOut || err != nil && (!errors.As(err, &exit) || exit.ExitCode() != restart.DryStartFailed)
	if err != nil && text == "" {
		text = err.Error()
	}
	return text, err, infra
}

func dryClHelp(cl string) ([]byte, error) {
	cmd := exec.Command(cl, "--cl-help")
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("запуск %s: %w", cl, err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		return out.Bytes(), err
	case <-time.After(3 * time.Second):
		_, stopErr := proc.StopChild(cmd.Process.Pid, 0, func() error { return cmd.Process.Kill() })
		return nil, errors.Join(errors.New("тайм-аут справки cl"), stopErr, <-done)
	}
}
