package main

import (
	"flag"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/aiseeq/aguard/internal/config"
)

func (a *app) configCmd(args []string) error {
	cmd, rest := sub(args)
	if cmd != "check" {
		usage()
		return exitCode(2)
	}
	fl := flag.NewFlagSet("config check", flag.ContinueOnError)
	fl.SetOutput(io.Discard)
	path := fl.String("file", a.cfgPath, "путь к config.toml")
	if err := fl.Parse(rest); err != nil {
		return err
	}
	if fl.NArg() != 0 {
		return fmt.Errorf("config check: лишние аргументы: %v", fl.Args())
	}
	if _, err := config.Load(*path, a.home, a.uid); err != nil {
		return err
	}
	_, err := fmt.Fprintln(a.out, *path)
	return err
}

const configNoticeRetry = 10 * time.Minute

// configKept — последняя годная настройка и ошибка, о которой уже сказано; retry — когда повторить недошедшее письмо,
// ноль — дошло.
type configKept struct {
	mu    sync.Mutex
	good  *config.Config
	text  string
	retry time.Time
}

func (k *configKept) set(c *config.Config) {
	if k == nil {
		return
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	k.good, k.text, k.retry = c, "", time.Time{}
}

// instead — настройка вместо негодной, nil — её не было. report — пора писать об ошибке text; попытка этим занята,
// остальные наблюдатели её не повторят.
func (k *configKept) instead(text string, now time.Time) (good *config.Config, report bool) {
	if k == nil {
		return nil, false
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.good == nil || k.text == text && (k.retry.IsZero() || now.Before(k.retry)) {
		return k.good, false
	}
	k.text, k.retry = text, now.Add(configNoticeRetry)
	return k.good, true
}

func (k *configKept) delivered(text string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.text == text {
		k.retry = time.Time{}
	}
}

func (a *app) reportConfigFailure(good *config.Config, cause error) {
	a.log.Warn("aguard: негодная настройка, работаю по последней годной", "err", cause)
	if err := a.sendConfigNotice(good, cause); err != nil {
		a.log.Warn("aguard: письмо о негодной настройке не доставлено, повторю", "through", configNoticeRetry, "err", err)
		return
	}
	a.configKept.delivered(cause.Error())
}

// sendConfigNotice пишет мастеру aguard, а когда его сессии нет — лиду.
func (a *app) sendConfigNotice(good *config.Config, cause error) error {
	message := fmt.Sprintf("Настройка aguard негодна, сторожа работают по последней годной. После перезапуска службы они встанут: исправь %s и проверь `aguard config check`. Ошибка: %v", a.cfgPath, cause)
	if a.configNoticeSend != nil {
		return a.configNoticeSend(waveMaster, message)
	}
	alive, err := a.reg.Alive()
	if err != nil {
		return fmt.Errorf("живые сессии: %w", err)
	}
	to := waveMaster
	if _, err := aliveSocket(alive, to); err != nil {
		to = good.Lead
	}
	return a.sendAlive(alive, to, good.SendAuth, "config.invalid", message)
}
