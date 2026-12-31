package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/aiseeq/akit/v2/gitroot"
)

// recordGitTimeout — срок на все команды git одного проекта; у sc2go со 140 деревьями они занимают 1–2 с.
var recordGitTimeout = queueExternalTimeout

// recordTrees — рабочие деревья проекта dir, где лежат невлитые записи мастера. У sc2go записи копятся в отдельной
// ветке и входят в main пачками, поэтому основное дерево отстаёт от них на часы.
//
// Ветка записей — та, чьи невлитые коммиты меняют тикетов и их журналов больше, чем всех остальных файлов: постоянного
// имени у неё нет, а кроме записей мастер кладёт в неё мелкие правки. По reflog sc2go за 26–31.12.2026 так узнаются 476
// из 481 состояния ветки записей: в пяти рядом лежали 16–65 прочих файлов, в основном эталоны, и тогда действует одно
// основное дерево. Из 204 состояний других веток с тикетами за записи принято одно, и в нём был коммит записей.
func recordTrees(ctx context.Context, dir string) ([]string, error) {
	repo, err := gitroot.Read(dir)
	if errors.Is(err, gitroot.ErrNotRepository) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("ветка записей: %w", err)
	}
	if _, err := os.Stat(filepath.Join(repo.CommonDir, "worktrees")); errors.Is(err, fs.ErrNotExist) {
		return nil, nil // других деревьев нет, git не нужен
	}
	ctx, cancel := context.WithTimeout(ctx, recordGitTimeout)
	defer cancel()
	list, err := projectGit(ctx, repo.Root, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return nil, err
	}
	var trees []string
	records := map[string]bool{} // коммит дерева → это записи: на одном коммите стоят и несколько деревьев
	for block := range strings.SplitSeq(list, "\x00\x00") {
		tree, head := worktreeHead(block)
		if head == "" || tree == repo.Root {
			continue
		}
		known, seen := records[head]
		if !seen {
			names, err := projectGit(ctx, repo.Root, "log", "--format=", "--name-only", "--no-renames", "-z", "HEAD.."+head)
			if err != nil {
				return nil, err
			}
			known = mostlyRecords(strings.Split(names, "\x00"))
			records[head] = known
		}
		if known {
			trees = append(trees, tree)
		}
	}
	return trees, nil
}

// worktreeHead разбирает блок git worktree list --porcelain -z; head пуст, если коммита нет или папка пропала.
func worktreeHead(block string) (tree, head string) {
	for field := range strings.SplitSeq(block, "\x00") {
		name, value, _ := strings.Cut(field, " ")
		switch name {
		case "worktree":
			tree = value
		case "HEAD":
			if strings.Trim(value, "0") != "" { // у ветки без единого коммита — одни нули
				head = value
			}
		case "bare", "prunable":
			return tree, ""
		}
	}
	return tree, head
}

func mostlyRecords(names []string) bool {
	slices.Sort(names)
	records, other := 0, 0
	for _, name := range slices.Compact(names) {
		switch {
		case name == "":
		case strings.HasPrefix(name, "docs/tasks/"), strings.HasPrefix(name, "docs/tasks-archive/"):
			records++
		default:
			other++
		}
	}
	return records > other
}

func projectGit(ctx context.Context, dir string, args ...string) (string, error) {
	env, err := gitroot.CleanLocalEnv(os.Environ()) // GIT_DIR родителя увёл бы git в другой репозиторий
	if err != nil {
		return "", fmt.Errorf("git %s: %w", args[0], err)
	}
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	cmd.Env = env
	cmd.WaitDelay = queueExternalKillWait
	out, err := cmd.Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return "", fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(string(exit.Stderr)))
		}
		return "", fmt.Errorf("git %s: %w", args[0], err)
	}
	return string(out), nil
}
