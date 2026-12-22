package main

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/aiseeq/aguard/internal/config"
	"github.com/aiseeq/aguard/internal/cpuwatch"
	"github.com/aiseeq/aguard/internal/forkguard"
	"github.com/aiseeq/aguard/internal/guide"
	"github.com/aiseeq/akit/v2/proc"
	"github.com/aiseeq/akit/v2/session"
)

type forkguardLetterRequest struct {
	decision forkguard.Decision
	outcome  string
	lead     string
}

type forkguardLetterQueue struct {
	mu          sync.Mutex
	queue       []forkguardLetterRequest
	running     bool
	inFlight    bool
	closing     bool
	stopped     bool
	dropped     int
	done        chan struct{}
	stopTimeout time.Duration
	held        forkguardHeldLetters
}

const (
	forkguardStderrLimit       = 300
	forkguardLetterQueueLimit  = 64
	forkguardLetterStopTimeout = 10 * time.Second
)

func (a *app) forkguardCmd(ctx context.Context, args []string) error {
	cmd, rest := sub(args)
	if cmd == "decisions" {
		return a.forkguardDecisionsCmd(rest)
	}
	var runFor time.Duration
	if cmd == "run" {
		fl := flag.NewFlagSet("forkguard run", flag.ContinueOnError)
		fl.SetOutput(a.out)
		fl.DurationVar(&runFor, "for", 0, "завершиться через заданное время; 0 — без срока")
		if err := fl.Parse(rest); err != nil {
			return fmt.Errorf("aguard forkguard run: %w", err)
		}
		if len(fl.Args()) != 0 || runFor < 0 {
			return fmt.Errorf("aguard forkguard run [-for duration]")
		}
	}
	if cmd != "run" && len(rest) != 0 {
		return fmt.Errorf("aguard forkguard %s не принимает аргументы", cmd)
	}
	forkCfg, err := config.LoadForkguard(a.cfgPath)
	if err != nil {
		return err
	}
	switch cmd {
	case "tick":
		s, err := a.forkguardSample(forkCfg)
		if err != nil {
			return err
		}
		engine := forkguard.New(forkCfg.EngineConfig())
		result := engine.Observe(s)
		fmt.Fprintf(a.out, "forkguard tick: at=%s slice_current=%d slice_max=%d units=%d\n", s.At.Format(time.RFC3339), s.SliceCurrent, s.SliceMax, len(s.Units))
		for _, line := range result.Lines {
			fmt.Fprintln(a.out, line)
		}
		for i := range result.Decisions {
			fmt.Fprintln(a.out, decisionLineWithTree(result.Decisions[i]))
		}
		return nil
	case "run":
		if err := a.loadQuietConfig(); err != nil { // окна тишины — по умолчанию; сторожу чужие разделы не нужны
			a.log.Warn("forkguard: окна тишины из конфига не прочитаны", "err", err)
		}
		if runFor > 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, runFor)
			defer cancel()
		}
		return a.forkguardRun(ctx, &forkCfg)
	default:
		return fmt.Errorf("aguard forkguard: ожидалось run или tick")
	}
}

func (a *app) forkguardRun(ctx context.Context, c *config.ForkguardConfig) error {
	if a.forkguardActions == nil {
		a.forkguardActions = &sync.WaitGroup{}
	}
	if a.forkguardLetters == nil {
		a.forkguardLetters = &forkguardLetterQueue{}
	}
	defer a.forkguardWaitLetters()
	a.forkguardLoadHeld()
	go a.forkguardHeldLoop(ctx, c.Lead)
	engine := forkguard.New(c.EngineConfig())
	attempts := map[string]int{}
	active := map[string]bool{}
	disappeared := map[string]bool{}
	var pendingDecisionEvents []forkguardEvent
	var actionMu sync.Mutex
	var pcPollDone chan struct{}
	if c.PC != "" && !a.forkguardRunningOnPC(ctx, c.PC) {
		pcPollDone = make(chan struct{})
		go func() {
			defer close(pcPollDone)
			a.forkguardPCPoll(ctx, c)
		}()
	}
	for {
		var s forkguard.Sample
		var err error
		if a.forkguardSampleSource != nil {
			s, err = a.forkguardSampleSource(*c)
		} else {
			s, err = a.forkguardSample(*c)
		}
		if err != nil {
			a.log.Error("aguard forkguard: sample", "err", err)
		} else {
			if a.forkguardSampled != nil {
				a.forkguardSampled(s)
			}
			r := engine.Observe(s)
			a.forkguardHandleResult(ctx, c, r, attempts, active, disappeared, &actionMu)
			pendingDecisionEvents = a.forkguardAppendPending(ctx, pendingDecisionEvents, r)
		}
		t := time.NewTimer(c.Interval.D())
		select {
		case <-ctx.Done():
			t.Stop()
			if pcPollDone != nil {
				<-pcPollDone
			}
			return nil
		case <-t.C:
		}
	}
}

func (a *app) forkguardRunningOnPC(parent context.Context, pc string) bool {
	if pc == "" {
		return false
	}
	ctx, cancel := context.WithTimeout(parent, sshTimeout)
	defer cancel()
	resolve := a.forkguardResolveSSHHost
	if resolve == nil {
		resolve = resolveForkguardSSHHost
	}
	remote, err := resolve(ctx, pc)
	if err != nil {
		a.log.Warn("forkguard resolve PC host", "host", pc, "err", err)
		return false
	}
	hostname := os.Hostname
	if a.forkguardHostname != nil {
		hostname = a.forkguardHostname
	}
	local, err := hostname()
	if err != nil {
		a.log.Warn("forkguard local hostname", "err", err)
		return false
	}
	interfaceAddrs := a.forkguardInterfaceAddrs
	if interfaceAddrs == nil {
		interfaceAddrs = net.InterfaceAddrs
	}
	addresses, err := interfaceAddrs()
	if err != nil {
		a.log.Warn("forkguard local interface addresses", "err", err)
		return forkguardSSHHostIsLocal(remote, local, nil)
	}
	return forkguardSSHHostIsLocal(remote, local, addresses)
}

func resolveForkguardSSHHost(ctx context.Context, alias string) (string, error) {
	cmd := exec.CommandContext(ctx, "ssh", "-G", alias)
	cmd.WaitDelay = queueExternalKillWait
	output, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("ssh -G %s: %w", alias, err)
	}
	for line := range strings.SplitSeq(string(output), "\n") {
		key, value, ok := strings.Cut(strings.TrimSpace(line), " ")
		if ok && key == "hostname" {
			value = strings.TrimSpace(value)
			if value != "" {
				return value, nil
			}
		}
	}
	return "", fmt.Errorf("ssh -G %s returned no hostname", alias)
}

func forkguardSSHHostIsLocal(remote, local string, addresses []net.Addr) bool {
	remote = normalizeForkguardHostname(remote)
	if remote == "" {
		return false
	}
	if remote == "localhost" || remote == "::1" {
		return true
	}
	if ip := net.ParseIP(remote); ip != nil {
		if ip.IsLoopback() {
			return true
		}
		for _, address := range addresses {
			var localIP net.IP
			switch value := address.(type) {
			case *net.IPNet:
				localIP = value.IP
			case *net.IPAddr:
				localIP = value.IP
			}
			if localIP != nil && ip.Equal(localIP) {
				return true
			}
		}
		return false
	}
	return remote == normalizeForkguardHostname(local)
}

func normalizeForkguardHostname(name string) string {
	name = strings.ToLower(strings.TrimSpace(strings.TrimSuffix(name, ".")))
	return strings.TrimSuffix(name, ".local")
}

// forkguardAttachPCTaskIDs — id задачи бойца из Description scope PC для решений одной выборки: один общий срок
// на все чтения; что не успело — без id, одной строкой журнала со счётом пропущенных.
func (a *app) forkguardAttachPCTaskIDs(ctx context.Context, events []forkguardEvent) {
	budget := a.forkguardDescBudget
	if budget <= 0 {
		budget = 3 * time.Second
	}
	deadline := time.Now().Add(budget)
	if parentDeadline, ok := ctx.Deadline(); ok && parentDeadline.Before(deadline) {
		deadline = parentDeadline
	}
	skipped := 0
	var deadlineErr error
	for i := range events {
		if events[i].Decision.Reason == "" || events[i].Disappeared || forkguard.PCWorkerID(cpuwatch.UnescapeUnit(events[i].Decision.Unit.Name)) == "" {
			continue
		}
		remaining := time.Until(deadline)
		if ctx.Err() != nil || remaining <= 0 {
			skipped++
			continue
		}
		waitDelay := min(2*time.Second, remaining/2)
		readCtx, cancel := context.WithTimeout(ctx, remaining-waitDelay)
		description, err := a.forkguardPCWorkerDescription(readCtx, events[i].Decision.Unit.Name, waitDelay)
		// срок вышел, а exec вернул «signal: killed», не ошибку контекста: такое чтение тоже пропущено по сроку
		// и идёт в общий счёт, а не отдельной строкой журнала (ревью 2)
		// ответ, пришедший уже после срока, тоже не берётся: решение без id, в общем счёте (ревью 3)
		// и по часам: срок прошёл, а таймер контекста ещё не успел отменить readCtx (ревью 4)
		readDeadline, _ := readCtx.Deadline()
		timedOut := readCtx.Err() != nil || !a.currentTime().Before(readDeadline)
		cancel()
		if timedOut || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			skipped++
			if deadlineErr == nil {
				deadlineErr = cmp.Or(err, readCtx.Err())
			}
			continue
		}
		if err != nil {
			a.log.Warn("forkguard PC worker description", "unit", events[i].Decision.Unit.Name, "err", err)
			continue
		}
		if id, ok := forkguardPCWorkerTaskID(events[i].Decision.Unit.Name, description); ok {
			events[i].TaskID = id
		}
	}
	if skipped != 0 {
		a.log.Warn("forkguard PC worker descriptions skipped at deadline", "count", skipped, "err", deadlineErr)
	}
}

func (a *app) forkguardAppendPending(ctx context.Context, pending []forkguardEvent, result forkguard.Result) []forkguardEvent {
	events := forkguardEventList(result)
	a.forkguardAttachPCTaskIDs(ctx, events)
	pending = append(pending, events...)
	if len(pending) == 0 {
		return nil
	}
	var err error
	if a.forkguardAppendForTest != nil {
		err = a.forkguardAppendForTest(pending)
	} else {
		err = appendForkguardEvents(a.dir("forkguard"), pending)
	}
	if err != nil {
		a.log.Error("forkguard decisions append", "err", err)
		return pending
	}
	return nil
}

func (a *app) forkguardHandleResult(ctx context.Context, c *config.ForkguardConfig, r forkguard.Result, attempts map[string]int, active, disappeared map[string]bool, mu *sync.Mutex) {
	if r.Summary != "" {
		a.log.Info(r.Summary)
	}
	for _, line := range r.Lines {
		a.log.Warn(line)
	}
	for i := range r.Decisions {
		a.forkguardHandleDecision(ctx, c, &r.Decisions[i], attempts, active, disappeared, mu)
	}
	for i := range r.Disappeared {
		a.forkguardHandleDisappearance(c, &r.Disappeared[i], attempts, active, disappeared, mu)
	}
	a.forkguardLogDroppedLetters()
}

func (a *app) forkguardLogDroppedLetters() {
	letters := a.forkguardLetters
	if letters == nil {
		return
	}
	letters.mu.Lock()
	dropped := letters.dropped
	letters.dropped = 0
	letters.mu.Unlock()
	a.forkguardLogDroppedCount(dropped)
}

func (a *app) forkguardLogDroppedCount(dropped int) {
	if dropped > 0 {
		a.log.Warn("forkguard letters dropped", "count", dropped)
	}
}

func (a *app) forkguardEnqueueLetter(d forkguard.Decision, outcome, lead string) {
	letters := a.forkguardLetters
	if letters == nil {
		letters = &forkguardLetterQueue{}
		a.forkguardLetters = letters
	}
	letters.mu.Lock()
	if letters.closing || letters.stopped || len(letters.queue)+forkguardLetterBoolInt(letters.inFlight) >= forkguardLetterQueueLimit {
		letters.dropped++
		letters.mu.Unlock()
		return
	}
	letters.queue = append(letters.queue, forkguardLetterRequest{decision: d, outcome: outcome, lead: lead})
	if !letters.running {
		letters.running = true
		letters.done = make(chan struct{})
		go a.forkguardDrainLetters(letters)
	}
	letters.mu.Unlock()
}

func (a *app) forkguardDrainLetters(letters *forkguardLetterQueue) {
	for {
		letters.mu.Lock()
		if letters.stopped || len(letters.queue) == 0 {
			letters.running = false
			letters.inFlight = false
			close(letters.done)
			letters.mu.Unlock()
			return
		}
		request := letters.queue[0]
		letters.queue[0] = forkguardLetterRequest{}
		letters.queue = letters.queue[1:]
		letters.inFlight = true
		letters.mu.Unlock()
		a.forkguardLetter(request.decision, request.outcome, request.lead)
		letters.mu.Lock()
		letters.inFlight = false
		letters.mu.Unlock()
	}
}

func (a *app) forkguardWaitLetters() {
	letters := a.forkguardLetters
	if letters == nil {
		return
	}
	letters.mu.Lock()
	if letters.stopped {
		dropped := letters.dropped
		letters.dropped = 0
		letters.mu.Unlock()
		a.forkguardLogDroppedCount(dropped)
		return
	}
	timeout := letters.stopTimeout
	letters.mu.Unlock()
	if timeout <= 0 {
		timeout = forkguardLetterStopTimeout
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	actionsDone := make(chan struct{})
	if a.forkguardActions == nil {
		close(actionsDone)
	} else {
		go func() {
			a.forkguardActions.Wait()
			close(actionsDone)
		}()
	}
	select {
	case <-actionsDone:
	case <-timer.C:
		a.forkguardStopLetters(letters)
		return
	}
	letters.mu.Lock()
	letters.closing = true
	if !letters.running {
		dropped := letters.dropped
		letters.dropped = 0
		letters.mu.Unlock()
		a.forkguardLogDroppedCount(dropped)
		return
	}
	done := letters.done
	letters.mu.Unlock()
	select {
	case <-done:
		letters.mu.Lock()
		unsent, dropped := len(letters.queue), letters.dropped
		letters.dropped = 0
		letters.mu.Unlock()
		a.forkguardLogDroppedCount(dropped)
		a.forkguardLogUnsentLetters(unsent)
	case <-timer.C:
		a.forkguardStopLetters(letters)
	}
}

func (a *app) forkguardStopLetters(letters *forkguardLetterQueue) {
	letters.mu.Lock()
	unsent := len(letters.queue) + forkguardLetterBoolInt(letters.inFlight)
	dropped := letters.dropped
	letters.dropped = 0
	letters.queue = nil
	letters.stopped = true
	letters.mu.Unlock()
	a.forkguardLogDroppedCount(dropped)
	a.forkguardLogUnsentLetters(unsent)
}

func forkguardLetterBoolInt(value bool) int {
	if value {
		return 1
	}
	return 0
}

func (a *app) forkguardLogUnsentLetters(unsent int) {
	if unsent > 0 {
		a.log.Warn("forkguard letters not sent", "count", unsent)
	}
}

func (a *app) forkguardHandleDecision(ctx context.Context, c *config.ForkguardConfig, d *forkguard.Decision, attempts map[string]int, active, disappeared map[string]bool, mu *sync.Mutex) {
	d.Hard = c.Hard
	key := fmt.Sprintf("%s/%d", d.Unit.Name, d.Unit.Inode)
	if isForkguardWorkerCommandScope(d.Unit.Name) {
		a.forkguardHandleCommandScope(c, d, key, disappeared, mu)
		return
	}
	if isForkguardAgentScope(d.Unit.Name) {
		a.forkguardHandleAgentScope(c, d)
		return
	}
	command := forkguard.Would(d.Unit.Name)
	if a.forkguardScheduleDecision(c, d, command, key, attempts, active, disappeared, mu) {
		decision := *d
		if a.forkguardActions == nil {
			a.forkguardActions = &sync.WaitGroup{}
		}
		a.forkguardActions.Go(func() {
			a.forkguardAttempt(ctx, decision, key, attempts, active, disappeared, mu)
		})
	}
}

func (a *app) forkguardHandleCommandScope(c *config.ForkguardConfig, d *forkguard.Decision, key string, disappeared map[string]bool, mu *sync.Mutex) {
	a.log.Warn(d.LogLine())
	if c.Mode == "act" && d.Reason != "rapid growth" {
		a.forkguardEnqueueLetter(*d, "worker command scope достиг порога; сторож его не останавливает", c.Lead)
		mu.Lock()
		disappeared[key] = true
		mu.Unlock()
	}
}

func (a *app) forkguardHandleAgentScope(c *config.ForkguardConfig, d *forkguard.Decision) {
	if d.TreePID == 0 {
		d.TreePID, d.TreeName, d.TreeCount, d.TreeUnavailable = a.forkguardTreeSummary(d.Unit.Path)
	}
	a.log.Warn(d.LogLine())
	if c.Mode == "act" && d.Reason != "rapid growth" {
		a.forkguardEnqueueLetter(*d, "в сессии лавина процессов, снимать её — решение сессии; диагностика: systemd-cgls "+d.Unit.Name, c.Lead)
	}
}

func (a *app) forkguardScheduleDecision(c *config.ForkguardConfig, d *forkguard.Decision, command, key string, attempts map[string]int, active, disappeared map[string]bool, mu *sync.Mutex) bool {
	d.Would = command
	missingBeforeAction := c.Mode == "act" && d.Reason != "rapid growth" && command != "" && forkguardUnitMissing(d.Unit.Path)
	mu.Lock()
	launch := c.Mode == "act" && d.Reason != "rapid growth" && command != "" && !missingBeforeAction && !active[key] && attempts[key] == 0
	d.Stopping = launch
	if launch {
		active[key] = true
	} else if missingBeforeAction {
		disappeared[key] = true
	}
	mu.Unlock()
	a.log.Warn(d.LogLine())
	if !launch && missingBeforeAction {
		a.forkguardEnqueueLetter(*d, "unit исчез до действия; команда: "+command, c.Lead)
	}
	return launch
}

func (a *app) forkguardTreeSummary(cgroup string) (int, string, int, string) {
	root := a.forkguardProcRoot
	if root == "" {
		root = procRoot
	}
	pid, name, count, err := selectForkguardTreeSummary(cgroup, root)
	if err != nil {
		return pid, name, count, err.Error()
	}
	return pid, name, count, ""
}

func forkguardUnitMissing(path string) bool {
	_, err := os.Stat(path)
	return errors.Is(err, fs.ErrNotExist)
}

func (a *app) forkguardHandleDisappearance(c *config.ForkguardConfig, d *forkguard.Decision, attempts map[string]int, active, disappeared map[string]bool, mu *sync.Mutex) {
	key := fmt.Sprintf("%s/%d", d.Unit.Name, d.Unit.Inode)
	mu.Lock()
	letter := c.Mode == "act" && !isForkguardAgentScope(d.Unit.Name) && !active[key] && attempts[key] == 0 && !disappeared[key]
	if active[key] {
		disappeared[key] = true
	} else {
		delete(disappeared, key)
		delete(attempts, key)
		delete(active, key)
	}
	mu.Unlock()
	if letter {
		command := forkguard.Would(d.Unit.Name)
		outcome := "unit исчез до действия"
		if command != "" {
			outcome += "; команда: " + command
		}
		a.forkguardEnqueueLetter(*d, outcome, c.Lead)
	}
}

func (a *app) forkguardAttempt(parent context.Context, d forkguard.Decision, key string, attempts map[string]int, active map[string]bool, disappeared map[string]bool, mu *sync.Mutex) {
	defer func() {
		mu.Lock()
		delete(active, key)
		if disappeared[key] {
			delete(disappeared, key)
			delete(attempts, key)
		}
		mu.Unlock()
	}()
	for attempt := 1; attempt <= 2; attempt++ {
		mu.Lock()
		attempts[key] = attempt
		mu.Unlock()
		ctx, cancel := context.WithTimeout(parent, 60*time.Second)
		var err error
		err = a.forkguardRunCommand(ctx, d.Unit.Name)
		cancel()
		if err == nil {
			a.log.Warn("forkguard action complete", "unit", d.Unit.Name, "attempt", attempt, "command", d.Would)
			a.forkguardEnqueueLetter(d, "действие выполнено: "+d.Would, "")
			return
		}
		a.log.Error("forkguard action failed", "unit", d.Unit.Name, "attempt", attempt, "command", d.Would, "err", err)
		if attempt == 2 {
			a.forkguardEnqueueLetter(d, "действие не выполнено после двух попыток: "+err.Error()+"; команда: "+d.Would, "")
		}
	}
}

func (a *app) forkguardRunCommand(ctx context.Context, unit string) error {
	command := forkguard.Would(unit)
	name, args, ok := strings.Cut(command, " ")
	if !ok {
		return fmt.Errorf("no safe action for command %q", command)
	}
	return a.forkguardExecCommand(ctx, name, strings.Fields(args)...)
}

func (a *app) forkguardExecCommand(ctx context.Context, name string, args ...string) error {
	if a.forkguardExec != nil {
		return a.forkguardExec(ctx, name, args...)
	}
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.WaitDelay = queueExternalKillWait
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err := cmd.Run()
	if errors.Is(err, exec.ErrWaitDelay) {
		a.log.Warn("forkguard command exited successfully but stderr remained open", "command", strings.Join(append([]string{name}, args...), " "))
		return nil
	}
	if err != nil && stderr.Len() > 0 {
		return fmt.Errorf("%w: stderr=%q", err, truncateForkguardStderr(stderr.String()))
	}
	return err
}

func (a *app) forkguardPCWorkerDescription(ctx context.Context, unit string, waitDelay time.Duration) (string, error) {
	if a.forkguardDescForTest != nil {
		return a.forkguardDescForTest(ctx, unit)
	}
	cmd := exec.CommandContext(ctx, "systemctl", "--user", "show", "-p", "Description", "--value", unit)
	cmd.WaitDelay = waitDelay
	output, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("systemctl --user show Description %s: %w", unit, err)
	}
	return strings.TrimSpace(string(output)), nil
}

func (a *app) forkguardLetter(d forkguard.Decision, outcome, lead string) {
	var alive map[string]session.Info
	var to string
	switch {
	case isForkguardAgentScope(d.Unit.Name):
		alive, to, _ = a.forkguardAgentRecipient(d)
	case isForkguardWorkerCommandScope(d.Unit.Name):
		alive, to, _ = a.forkguardCommandRecipient(d, lead)
	case isForkguardWorker(d.Unit.Name):
		alive, to, _ = a.forkguardWorkerRecipient(d)
	}
	if to == "" {
		return
	}
	msg := fmt.Sprintf("Сторож процессов: %s. Причина: %s. current=%d, max=%s, рост=%d. %s.", d.Unit.Name, d.Reason, d.Unit.Current, limitStringForkguard(d.Unit.Max), d.Growth, outcome)
	if !isForkguardAgentScope(d.Unit.Name) {
		msg += " Перезапуск: проверьте задачу и повторите команду владельца."
	}
	if err := a.forkguardSendLetter(alive, forkguardLetterKind(&d), to, msg); err != nil {
		a.log.Warn("forkguard letter failed", "unit", d.Unit.Name, "to", to, "err", err)
	}
}

func (a *app) forkguardAgentRecipient(d forkguard.Decision) (map[string]session.Info, string, bool) {
	to, _, _ := proc.ScopeName(d.Unit.Name)
	alive, err := a.forkguardSessions()
	if err != nil {
		a.log.Warn("forkguard session registry", "err", err)
		return nil, "", false
	}
	if _, ok := alive[to]; !ok {
		a.log.Warn("forkguard owner session absent", "unit", d.Unit.Name, "session", to)
		return nil, "", false
	}
	return alive, to, true
}

func (a *app) forkguardCommandRecipient(d forkguard.Decision, lead string) (map[string]session.Info, string, bool) {
	to := lead
	name := cpuwatch.UnescapeUnit(d.Unit.Name)
	id := strings.TrimSuffix(strings.TrimPrefix(name, "worker-"), "-command.scope")
	if id != "" && id != "." && id != ".." && filepath.Base(id) == id {
		jobsDir := a.workerJobsDir
		if jobsDir == "" {
			if home, err := os.UserHomeDir(); err == nil {
				jobsDir = filepath.Join(home, ".local/state/worker")
			}
		}
		if jobsDir != "" {
			jobs := cpuwatch.Jobs{Dir: jobsDir}
			job, err := jobs.ByID(id)
			if err != nil {
				a.log.Warn("forkguard worker command owner", "err", err)
			} else if job != nil && job.Master != "" {
				to = job.Master
			}
		}
	}
	alive, err := a.forkguardSessions()
	if err != nil {
		a.log.Warn("forkguard session registry", "err", err)
		return nil, "", false
	}
	return alive, to, true
}

func (a *app) forkguardWorkerRecipient(d forkguard.Decision) (map[string]session.Info, string, bool) {
	jobsDir := a.workerJobsDir
	if jobsDir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			a.log.Warn("forkguard worker home", "err", err)
			return nil, "", false
		}
		jobsDir = filepath.Join(home, ".local/state/worker")
	}
	jobs := cpuwatch.Jobs{Dir: jobsDir, Units: a.workerUnitDirs()}
	job, err := jobs.ByUnit(d.Unit.Name)
	if err != nil || job == nil || job.Master == "" {
		if err != nil {
			a.log.Warn("forkguard worker owner", "err", err)
		}
		return nil, "", false
	}
	alive, err := a.forkguardSessions()
	if err != nil {
		a.log.Warn("forkguard session registry", "err", err)
		return nil, "", false
	}
	return alive, job.Master, true
}

// Виды писем forkguard: об остановке задачи пишут и в ночном окне, предупреждение в нём молчит.
const (
	forkguardStopped guide.Kind = "forkguard.stopped"
	forkguardWarned  guide.Kind = "forkguard.warned"
)

func forkguardLetterKind(d *forkguard.Decision) guide.Kind {
	if d.Stopping {
		return forkguardStopped
	}
	return forkguardWarned
}

// forkguardSendLetter — письмо сессии to; в тишину оно отложено до её конца, предупреждение в ночном окне — только
// в журнал. Для вызывающего это успех: ни остановка задачи, ни курсор журнала PC письма не ждут.
func (a *app) forkguardSendLetter(alive map[string]session.Info, kind guide.Kind, to, msg string) error {
	err := a.forkguardDeliver(alive, kind, to, msg)
	if errors.Is(err, errOverloadQuiet) {
		a.log.Info("forkguard: ночное окно, письмо не отправлено и не отложено", "to", to, "msg", msg)
		return nil
	}
	if errors.Is(err, errQuiet) {
		a.forkguardHold(kind, to, msg)
		return nil
	}
	return err
}

func (a *app) forkguardDeliver(alive map[string]session.Info, kind guide.Kind, to, msg string) error {
	if a.forkguardSend != nil {
		return a.forkguardSend(alive, to, false, kind, msg)
	}
	return a.sendAlive(alive, to, false, kind, msg)
}

func (a *app) forkguardSessions() (map[string]session.Info, error) {
	if a.forkguardAlive != nil {
		return a.forkguardAlive()
	}
	return a.reg.Alive()
}

func isForkguardWorker(unit string) bool {
	name := cpuwatch.UnescapeUnit(unit)
	return strings.HasPrefix(name, "worker-job-") && strings.HasSuffix(name, ".service") || strings.HasPrefix(name, "worker-round-") && strings.HasSuffix(name, ".service")
}

func limitStringForkguard(n int64) string {
	if n == 0 {
		return "max"
	}
	return strconv.FormatInt(n, 10)
}

func (a *app) forkguardSample(c config.ForkguardConfig) (forkguard.Sample, error) {
	base := a.cgroupDir
	if base == "" {
		base = "/sys/fs/cgroup"
	}
	root := filepath.Join(base, "user.slice", fmt.Sprintf("user-%d.slice", a.uid), fmt.Sprintf("user@%d.service", a.uid), c.Slice)
	now := time.Now
	if a.forkguardNow != nil {
		now = a.forkguardNow
	}
	s, err := ReadForkguardTree(root, now())
	return s, err
}

// ReadForkguardTree recursively reads cgroup v2 counters, including nested slices.
func ReadForkguardTree(root string, at time.Time) (forkguard.Sample, error) {
	if _, err := os.Stat(root); os.IsNotExist(err) {
		return forkguard.Sample{At: at, SliceMissing: true}, nil
	} else if err != nil {
		return forkguard.Sample{}, fmt.Errorf("stat slice directory: %w", err)
	}
	cur, max, events, err := readForkguardCounters(root)
	if err != nil {
		return forkguard.Sample{}, err
	}
	peak, err := readPidsPeak(root)
	if err != nil {
		return forkguard.Sample{}, err
	}
	s := forkguard.Sample{At: at, SliceCurrent: cur, SliceMax: max, SliceEventsMax: events, SlicePidsPeak: peak}
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if path == root {
				return walkErr
			}
			if isForkguardUnitPath(path) {
				unit, exists, statErr := existingForkguardUnit(path)
				if statErr != nil {
					unit.Error = statErr.Error()
					s.Skipped = append(s.Skipped, unit)
				} else if exists {
					unit.Error = walkErr.Error()
					s.Skipped = append(s.Skipped, unit)
				}
			}
			return nil
		}
		if !d.IsDir() || path == root {
			return nil
		}
		if isForkguardUnitPath(path) {
			id, exists, statErr := existingForkguardUnit(path)
			if statErr != nil {
				id.Error = statErr.Error()
				s.Skipped = append(s.Skipped, id)
				return fs.SkipDir
			}
			if !exists {
				return fs.SkipDir
			}
			if id.Inode == 0 {
				s.Skipped = append(s.Skipped, id)
				return fs.SkipDir
			}
			uc, um, events, e := readForkguardCounters(path)
			if e == nil {
				s.Units = append(s.Units, forkguard.Unit{Name: id.Name, Path: path, Inode: id.Inode, Current: uc, Max: um, EventsMax: events})
			} else {
				_, statErr := os.Stat(path)
				if errors.Is(statErr, os.ErrNotExist) {
					return fs.SkipDir
				}
				if statErr != nil {
					e = errors.Join(e, statErr)
				}
				id.Error = e.Error()
				s.Skipped = append(s.Skipped, id)
			}
			return fs.SkipDir
		}
		return nil
	})
	return s, err
}

func isForkguardUnitPath(path string) bool {
	name := filepath.Base(path)
	return strings.HasSuffix(name, ".scope") || strings.HasSuffix(name, ".service")
}

func existingForkguardUnit(path string) (forkguard.UnitIdentity, bool, error) {
	info, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return forkguard.UnitIdentity{}, false, nil
		}
		return forkguard.UnitIdentity{Name: filepath.Base(path)}, true, fmt.Errorf("stat cgroup directory: %w", err)
	}
	if !info.IsDir() {
		return forkguard.UnitIdentity{}, false, nil
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return forkguard.UnitIdentity{Name: filepath.Base(path)}, true, fmt.Errorf("cgroup stat has unexpected type %T", info.Sys())
	}
	return forkguard.UnitIdentity{Name: filepath.Base(path), Inode: stat.Ino}, true, nil
}

func readForkguardCounters(dir string) (int64, int64, int64, error) {
	readNum := func(name string) (int64, error) {
		b, e := os.ReadFile(filepath.Join(dir, name))
		if e != nil {
			return 0, fmt.Errorf("read %s: %w", name, e)
		}
		n, e := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
		if e != nil {
			return 0, fmt.Errorf("parse %s: %w", name, e)
		}
		return n, nil
	}
	cur, err := readNum("pids.current")
	if err != nil {
		return 0, 0, 0, fmt.Errorf("pids.current: %w", err)
	}
	maxRaw, err := os.ReadFile(filepath.Join(dir, "pids.max"))
	if err != nil {
		return 0, 0, 0, fmt.Errorf("read pids.max: %w", err)
	}
	max := int64(0)
	if strings.TrimSpace(string(maxRaw)) != "max" {
		max, err = strconv.ParseInt(strings.TrimSpace(string(maxRaw)), 10, 64)
		if err != nil {
			return 0, 0, 0, fmt.Errorf("parse pids.max: %w", err)
		}
	}
	eventsRaw, err := os.ReadFile(filepath.Join(dir, "pids.events"))
	if err != nil {
		return 0, 0, 0, fmt.Errorf("read pids.events: %w", err)
	}
	var events int64
	for line := range strings.SplitSeq(string(eventsRaw), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[0] == "max" {
			events, err = strconv.ParseInt(fields[1], 10, 64)
			if err != nil {
				return 0, 0, 0, fmt.Errorf("parse pids.events max: %w", err)
			}
		}
	}
	return cur, max, events, nil
}

func decisionLineWithTree(d forkguard.Decision) string {
	if isForkguardAgentScope(d.Unit.Name) && d.TreePID == 0 {
		var treeErr error
		d.TreePID, d.TreeName, d.TreeCount, treeErr = selectForkguardTreeSummary(d.Unit.Path, "/proc")
		if treeErr != nil {
			d.TreeUnavailable = treeErr.Error()
		}
	}
	return d.LogLine()
}

func isForkguardAgentScope(name string) bool {
	return strings.HasPrefix(name, "agent-") && strings.HasSuffix(name, ".scope")
}

func isForkguardWorkerCommandScope(name string) bool {
	return strings.HasPrefix(name, "worker-") && strings.HasSuffix(name, "-command.scope")
}

type forkProc struct {
	ppid      int
	name      string
	startTime uint64
	threads   int
}

// The oldest process in cgroup.procs is treated as the scope main process and is never an action root.
func selectForkguardTreeSummary(cgroup, procRoot string) (int, string, int, error) {
	pids, err := forkguardScopePIDs(cgroup)
	if err != nil {
		return 0, "", 0, err
	}
	procs, unreadable := forkguardScopeProcs(pids, procRoot)
	return selectForkguardRoot(procs, pids, unreadable)
}

func forkguardScopePIDs(cgroup string) (map[int]bool, error) {
	b, err := os.ReadFile(filepath.Join(cgroup, "cgroup.procs"))
	if err != nil {
		return nil, fmt.Errorf("read scope cgroup.procs: %w", err)
	}
	pids := map[int]bool{}
	for f := range strings.FieldsSeq(string(b)) {
		p, parseErr := strconv.Atoi(f)
		if parseErr != nil {
			return nil, fmt.Errorf("parse PID %q in cgroup.procs: %w", f, parseErr)
		}
		if p <= 0 {
			return nil, fmt.Errorf("invalid PID %d in cgroup.procs", p)
		}
		pids[p] = true
	}
	return pids, nil
}

func forkguardScopeProcs(pids map[int]bool, procRoot string) (map[int]forkProc, int) {
	procs, unreadable := make(map[int]forkProc, len(pids)), 0
	for pid := range pids {
		b, err := os.ReadFile(filepath.Join(procRoot, strconv.Itoa(pid), "stat"))
		if err != nil {
			unreadable++
			continue
		}
		p, err := parseForkProc(string(b))
		if err != nil {
			unreadable++
			continue
		}
		procs[pid] = p
	}
	return procs, unreadable
}

func selectForkguardRoot(procs map[int]forkProc, scope map[int]bool, unreadable int) (int, string, int, error) {
	mainPID := forkguardMainPID(procs)
	children := map[int][]int{}
	for pid, p := range procs {
		children[p.ppid] = append(children[p.ppid], pid)
	}
	best, bestN := 0, 0
	bestName := ""
	for pid, p := range procs {
		if pid == mainPID || p.ppid != mainPID && scope[p.ppid] {
			continue
		}
		n := countForkguardSubtreeTasks(pid, procs, children, map[int]bool{})
		if n > bestN || n == bestN && n > 0 && (best == 0 || pid < best) {
			best, bestN, bestName = pid, n, p.name
		}
	}
	if best == 0 {
		return 0, "", 0, fmt.Errorf("no command root found in scope (unreadable proc entries: %d)", unreadable)
	}
	var err error
	if unreadable > 0 {
		err = fmt.Errorf("incomplete proc tree: %d entries unreadable", unreadable)
	}
	return best, bestName, bestN, err
}

func countForkguardSubtreeTasks(pid int, procs map[int]forkProc, children map[int][]int, seen map[int]bool) int {
	if seen[pid] {
		return 0
	}
	seen[pid] = true
	n := procs[pid].threads
	for _, child := range children[pid] {
		n += countForkguardSubtreeTasks(child, procs, children, seen)
	}
	return n
}

func forkguardMainPID(procs map[int]forkProc) int {
	mainPID, mainStart := 0, ^uint64(0)
	for pid, p := range procs {
		if p.startTime < mainStart || p.startTime == mainStart && (mainPID == 0 || pid < mainPID) {
			mainPID, mainStart = pid, p.startTime
		}
	}
	return mainPID
}

func truncateForkguardStderr(s string) string {
	s = strings.TrimSpace(s)
	if len(s) <= forkguardStderrLimit {
		return s
	}
	end := forkguardStderrLimit - len("...")
	for end > 0 && !utf8.ValidString(s[:end]) {
		end--
	}
	return s[:end] + "..."
}

func parseForkProc(raw string) (forkProc, error) {
	i := strings.IndexByte(raw, '(')
	j := strings.LastIndexByte(raw, ')')
	if i < 0 || j <= i {
		return forkProc{}, fmt.Errorf("malformed proc stat command name")
	}
	f := strings.Fields(raw[j+1:])
	if len(f) < 2 {
		return forkProc{}, fmt.Errorf("proc stat lacks ppid")
	}
	if len(f) < 20 {
		return forkProc{}, fmt.Errorf("proc stat lacks start time")
	}
	ppid, err := strconv.Atoi(f[1])
	if err != nil {
		return forkProc{}, fmt.Errorf("parse proc stat ppid: %w", err)
	}
	if _, pidErr := strconv.Atoi(strings.TrimSpace(raw[:i])); pidErr != nil {
		return forkProc{}, fmt.Errorf("parse proc stat pid: %w", pidErr)
	}
	startTime, err := strconv.ParseUint(f[19], 10, 64)
	if err != nil {
		return forkProc{}, fmt.Errorf("parse proc stat start time: %w", err)
	}
	threads, err := strconv.Atoi(f[17])
	if err != nil {
		return forkProc{}, fmt.Errorf("parse proc stat num_threads: %w", err)
	}
	if threads < 1 {
		return forkProc{}, fmt.Errorf("invalid proc stat num_threads %d", threads)
	}
	return forkProc{ppid: ppid, name: raw[i+1 : j], startTime: startTime, threads: threads}, nil
}

// readPidsPeak — pids.peak слайса (с ядра 6.x); нет файла — пик 0, замер идёт без него.
func readPidsPeak(root string) (int64, error) {
	b, err := os.ReadFile(filepath.Join(root, "pids.peak"))
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("read slice pids.peak: %w", err)
	}
	peak, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("parse slice pids.peak: %w", err)
	}
	return peak, nil
}
