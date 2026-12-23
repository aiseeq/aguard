package guide

import (
	"bytes"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func moduleRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("не найден корень Go-модуля")
		}
		dir = parent
	}
}

func goFiles(t *testing.T, dir string, includeTests bool) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(dir, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if path != dir && (entry.Name() == "vendor" || entry.Name() == ".git") {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(path, ".go") && (includeTests || !strings.HasSuffix(path, "_test.go")) {
			out = append(out, path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func parseFile(t *testing.T, fset *token.FileSet, path string) *ast.File {
	t.Helper()
	f, err := parser.ParseFile(fset, path, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func receiverTypeName(expr ast.Expr) string {
	for {
		switch x := expr.(type) {
		case *ast.StarExpr:
			expr = x.X
		case *ast.IndexExpr:
			expr = x.X
		case *ast.IndexListExpr:
			expr = x.X
		case *ast.Ident:
			return x.Name
		default:
			return ""
		}
	}
}

func namedBase(t types.Type) *types.Named {
	for {
		switch x := t.(type) {
		case *types.Pointer:
			t = x.Elem()
		case *types.Named:
			return x
		case *types.Alias:
			t = types.Unalias(x)
		default:
			return nil
		}
	}
}

func implementsReceiver(receiver string, iface types.Type, pkg *types.Package) bool {
	if pkg == nil {
		return false
	}
	typeName, ok := pkg.Scope().Lookup(receiver).(*types.TypeName)
	if !ok {
		return false
	}
	t := types.Unalias(typeName.Type())
	ifaceType, ok := interfaceType(iface)
	if !ok {
		return false
	}
	return types.Implements(t, ifaceType) || types.Implements(types.NewPointer(t), ifaceType)
}

func interfaceType(t types.Type) (*types.Interface, bool) {
	for {
		switch x := t.(type) {
		case *types.Pointer:
			t = x.Elem()
		case *types.Alias:
			t = types.Unalias(x)
		default:
			iface, ok := t.Underlying().(*types.Interface)
			return iface, ok
		}
	}
}

type listedPackage struct {
	ImportPath      string
	Dir             string
	Export          string
	CompiledGoFiles []string
	GoFiles         []string
	CgoFiles        []string
}

type sourcePackage struct {
	importPath string
	dir        string
	files      []string
}

// modulePath — путь модуля aguard: пакеты модуля проверяются из исходников, остальные — из export data.
const modulePath = "github.com/aiseeq/aguard"

func goTypePackages(t *testing.T, root string) ([]sourcePackage, map[string]string, map[string]string) {
	t.Helper()

	cmd := exec.Command("go", "list", "-export", "-deps", "-json", "./...")
	cmd.Dir = root
	out, err := cmd.Output()
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			t.Fatalf("go list -export -deps -json ./...: %v: %s", err, exitErr.Stderr)
		}
		t.Fatalf("go list -export -deps -json ./...: %v", err)
	}
	decoder := json.NewDecoder(bytes.NewReader(out))
	exports := map[string]string{}
	packageDirs := map[string]string{}
	var packages []sourcePackage
	for decoder.More() {
		var listed listedPackage
		if err := decoder.Decode(&listed); err != nil {
			t.Fatalf("decode go list output: %v", err)
		}
		if listed.Export != "" {
			exports[listed.ImportPath] = listed.Export
		}
		if listed.ImportPath != modulePath && !strings.HasPrefix(listed.ImportPath, modulePath+"/") {
			continue
		}
		rel, err := filepath.Rel(root, listed.Dir)
		if err != nil {
			t.Fatalf("package %s is outside module root: %v", listed.ImportPath, err)
		}
		dir := filepath.ToSlash(rel)
		if dir == "." {
			dir = ""
		}
		packageDirs[listed.ImportPath] = dir
		files := listed.CompiledGoFiles
		if len(files) == 0 {
			files = append(append([]string(nil), listed.GoFiles...), listed.CgoFiles...)
			for i := range files {
				if !filepath.IsAbs(files[i]) {
					files[i] = filepath.Join(listed.Dir, files[i])
				}
			}
		}
		packages = append(packages, sourcePackage{listed.ImportPath, dir, files})
	}
	return packages, exports, packageDirs
}

func TestCodexLetterNextText(t *testing.T) {
	want := map[string]string{"codex.rejected": "перепишите строку через `aguard codex approve` по реплике пользователя — coordinator, «Лимиты и темп»"}
	removed := map[string]bool{"codex.warn": true, "codex.full": true, "codex.blocked": true, "codex.all_out": true,
		"codex.other": true, "codex.outcome": true}
	for _, letter := range Letters() {
		if removed[string(letter.Kind)] {
			t.Errorf("снятый вид письма остался в справочнике: %s", letter.Kind)
		}
		if next, ok := want[string(letter.Kind)]; ok {
			if letter.Next != next {
				t.Errorf("%s Next = %q, ожидалось %q", letter.Kind, letter.Next, next)
			}
			delete(want, string(letter.Kind))
		}
	}
	if len(want) != 0 {
		t.Fatalf("не найдены письма: %v", want)
	}
}

func TestLetterRegistryMatchesSendCalls(t *testing.T) {
	root := moduleRoot(t)
	fset := token.NewFileSet()
	known := map[string]bool{}
	for _, x := range Letters() {
		known[string(x.Kind)] = true
	}
	used := map[string]bool{}
	calledMaps := map[string]bool{}
	mapFns := map[string]bool{"queueGuideKind": true, "ioGuideKind": true, "nightGuideKind": true, "codexGuideKind": true, "remoteGuideKind": true, "bgtaskGuideKind": true, "sigguardGuideKind": true, "claudeTmpGuideKind": true, "btrfsGuideKind": true, "livenessGuideKind": true, "ticketNoteGuideKind": true, "forkguardLetterKind": true}
	named := namedKinds(t, fset, filepath.Join(root, "cmd", "aguard"))
	for _, path := range goFiles(t, filepath.Join(root, "cmd", "aguard"), false) {
		file := parseFile(t, fset, path)
		enclosing := ""
		var enclosingBody *ast.BlockStmt
		nightMapped := false
		nightKindSent := false
		ast.Inspect(file, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.FuncDecl:
				enclosing = x.Name.Name
				enclosingBody = x.Body
			case *ast.CallExpr:
				name := ""
				if s, ok := x.Fun.(*ast.SelectorExpr); ok {
					name = s.Sel.Name
				} else if id, ok := x.Fun.(*ast.Ident); ok {
					name = id.Name
				}
				idx := -1
				switch name {
				case "sendSocket":
					idx = 3
				case "deliverSocket":
					idx = 3
				case "sendAlive", "sendUrgent":
					idx = 3
				case "diskSend":
					idx = 4
				case "diskFreeLetter":
					idx = 3
				case "ioSend", "tmpSend":
					idx = 2
				case "nightEmail":
					idx = 3
				case "codexSend", "forkguardSendLetter":
					idx = 1
				case "cpuSend":
					idx = 3
				}
				if name == "nightEmail" && len(x.Args) > 3 {
					if id, ok := x.Args[3].(*ast.Ident); ok && id.Name == "kind" {
						nightKindSent = true
					}
				}
				if idx < 0 || len(x.Args) <= idx {
					if name == "nightGuideKind" {
						nightMapped = true
					}
					return true
				}
				arg := x.Args[idx]
				switch v := arg.(type) {
				case *ast.BasicLit:
					k, e := strconv.Unquote(v.Value)
					if e != nil {
						t.Errorf("%s: вид не строка", fset.Position(v.Pos()))
					} else if !known[k] {
						t.Errorf("%s: нет вида письма %q в реестре", fset.Position(v.Pos()), k)
					} else {
						used[k] = true
					}
				case *ast.CallExpr:
					if selector, ok := v.Fun.(*ast.SelectorExpr); ok && selector.Sel.Name == "Kind" {
						if len(v.Args) != 1 {
							t.Errorf("%s: guide.Kind должен принимать один вид", fset.Position(v.Pos()))
							return true
						}
						lit, ok := v.Args[0].(*ast.BasicLit)
						kind, err := "", error(nil)
						if ok {
							kind, err = strconv.Unquote(lit.Value)
						}
						if !ok || err != nil || !known[kind] {
							t.Errorf("%s: неизвестный вид в guide.Kind", fset.Position(v.Pos()))
						} else {
							used[kind] = true
						}
					} else {
						id, ok := v.Fun.(*ast.Ident)
						if !ok || !mapFns[id.Name] {
							t.Errorf("%s: вид вычислен не функцией-отображением", fset.Position(v.Pos()))
						} else {
							calledMaps[id.Name] = true
						}
					}
				case *ast.Ident:
					if k, ok := named[v.Name]; ok {
						if !known[k] {
							t.Errorf("%s: нет вида письма %q в реестре", fset.Position(v.Pos()), k)
						}
						used[k] = true
						return true
					}
					forwarded := v.Name == "kind" && (enclosing == "forkguardDeliver" || enclosing == "sendAlive" || enclosing == "sendUrgent" || enclosing == "sendSocket" || enclosing == "deliverSocket" || enclosing == "tmpSend" || enclosing == "nightEmail" || enclosing == "codexSend" || enclosing == "cpuSend" || enclosing == "nightRound")
					forwarded = forwarded || v.Name == "guideKind" && (enclosing == "diskSend" || enclosing == "diskFreeLetter" || enclosing == "ioSend" || enclosing == "tmpSend" || enclosing == "nightEmail")
					mappedAt := token.NoPos
					if enclosingBody != nil {
						ast.Inspect(enclosingBody, func(inner ast.Node) bool {
							assign, ok := inner.(*ast.AssignStmt)
							if !ok {
								return true
							}
							if assign.Pos() >= x.Pos() {
								return true
							}
							for i, lhs := range assign.Lhs {
								id, ok := lhs.(*ast.Ident)
								if !ok || id.Name != v.Name || len(assign.Rhs) == 0 {
									continue
								}
								rhs := assign.Rhs[min(i, len(assign.Rhs)-1)]
								call, ok := rhs.(*ast.CallExpr)
								if !ok {
									continue
								}
								mapID, ok := call.Fun.(*ast.Ident)
								if ok && mapFns[mapID.Name] {
									forwarded = true
									mappedAt = assign.Pos()
									ast.Inspect(enclosingBody, func(candidate ast.Node) bool {
										later, ok := candidate.(*ast.AssignStmt)
										if !ok || later.Pos() <= mappedAt || later.Pos() >= x.Pos() {
											return true
										}
										for _, left := range later.Lhs {
											if ident, ok := left.(*ast.Ident); ok && ident.Name == v.Name {
												forwarded = false
											}
										}
										return true
									})
									calledMaps[mapID.Name] = true
								}
							}
							return true
						})
						if mappedAt == token.NoPos {
							ast.Inspect(enclosingBody, func(inner ast.Node) bool {
								assign, ok := inner.(*ast.AssignStmt)
								if !ok || assign.Pos() >= x.Pos() {
									return true
								}
								for _, lhs := range assign.Lhs {
									if id, ok := lhs.(*ast.Ident); ok && id.Name == v.Name {
										forwarded = false
									}
								}
								return true
							})
						}
					}
					if !forwarded {
						t.Errorf("%s: передача переменного вида вне функции доставки или после переприсваивания", fset.Position(v.Pos()))
					}
				default:
					t.Errorf("%s: неподдерживаемое выражение вида письма", fset.Position(arg.Pos()))
				}
			}
			return true
		})
		if nightMapped && nightKindSent {
			calledMaps["nightGuideKind"] = true
		}
	}
	for _, path := range goFiles(t, filepath.Join(root, "cmd", "aguard"), false) {
		file := parseFile(t, fset, path)
		function := ""
		ast.Inspect(file, func(n ast.Node) bool {
			if fn, ok := n.(*ast.FuncDecl); ok {
				function = fn.Name.Name
			}
			r, ok := n.(*ast.ReturnStmt)
			if !ok || len(r.Results) != 1 {
				return true
			}
			var k string
			var e error
			switch lit := r.Results[0].(type) {
			case *ast.BasicLit:
				if lit.Kind != token.STRING {
					return true
				}
				k, e = strconv.Unquote(lit.Value)
			case *ast.Ident:
				if k = named[lit.Name]; k == "" {
					return true
				}
			default:
				return true
			}
			if e == nil && mapFns[function] && calledMaps[function] {
				if !known[k] {
					t.Errorf("%s: отображение %s возвращает вид %q без записи guide", fset.Position(r.Pos()), function, k)
				} else {
					used[k] = true
				}
			} else if e == nil && known[k] && isSendFunction(function) {
				used[k] = true
			}
			return true
		})
	}
	for k := range known {
		if !used[k] {
			t.Errorf("мёртвый вид guide %q: нет вызова или отображения", k)
		}
	}
}

// namedKinds — виды писем, заведённые в папке константами типа guide.Kind.
func namedKinds(t *testing.T, fset *token.FileSet, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, path := range goFiles(t, dir, false) {
		ast.Inspect(parseFile(t, fset, path), func(n ast.Node) bool {
			spec, ok := n.(*ast.ValueSpec)
			if !ok {
				return true
			}
			kind, ok := spec.Type.(*ast.SelectorExpr)
			if !ok || kind.Sel.Name != "Kind" || len(spec.Values) != len(spec.Names) {
				return true
			}
			for i, name := range spec.Names {
				if lit, ok := spec.Values[i].(*ast.BasicLit); ok && lit.Kind == token.STRING {
					k, err := strconv.Unquote(lit.Value)
					if err != nil {
						t.Fatal(err)
					}
					out[name.Name] = k
				}
			}
			return true
		})
	}
	return out
}

func isSendFunction(name string) bool {
	switch name {
	case "sendSocket", "sendAlive", "sendUrgent", "deliverSocket", "diskSend", "ioSend", "tmpSend", "nightEmail", "codexSend", "cpuSend":
		return true
	default:
		return false
	}
}

func TestGuideHasAllObserverSections(t *testing.T) {
	want := []string{"bgtask", "remote", "orphans", "night", "disk", "disk, track", "names_table", "io_route", "codex", "tmp", "cpu", "ceiling", "sigguard", "selinux", "said", "queue", "claude-tmp", "btrfs", "liveness", "forkguard", "restart", "config"}
	seen := map[string]bool{}
	for _, x := range Letters() {
		seen[x.Observer] = true
	}
	if len(seen) != len(want) {
		t.Fatalf("наблюдателей %d, ожидалось %d: %v", len(seen), len(want), seen)
	}
	for _, name := range want {
		if _, ok := ByName(name); !ok {
			t.Errorf("нет раздела наблюдателя %s", name)
		}
	}
}

func TestQueueWakeGuideNextText(t *testing.T) {
	letter, ok := Lookup("queue.wake")
	if !ok {
		t.Fatal("нет записи queue.wake")
	}
	want := "выполните `tk next`; первый тикет не взять: ждёт внешнего (срок, человек, чужой тикет) — `tk wait <X> --until <когда и чего>`; ждёт своего тикета ID — `tk set <ID> --blocks <X>`, X — первый; просто не сейчас — оставьте открытым, но админу уйдёт «встал»"
	if letter.Next != want {
		t.Fatalf("строка guide: %q, ожидалось %q", letter.Next, want)
	}
}

func TestLettersUseOnlyThreeQuietOutcomes(t *testing.T) {
	for _, letter := range Letters() {
		switch letter.Quiet {
		case QuietWait, QuietPass, QuietLose:
		default:
			t.Errorf("%s: неизвестное значение тишины %q", letter.Kind, letter.Quiet)
		}
	}
	for _, kind := range []Kind{"ceiling.oom", "selinux.denied", "sigguard.denied", "sigguard.unparsed"} {
		letter, ok := Lookup(kind)
		if !ok || letter.Quiet != QuietPass {
			t.Errorf("%s: аварийное письмо должно проходить сквозь тишину", kind)
		}
	}
}

func TestOnlyApprovedDeliveryChannelsAndCommands(t *testing.T) {
	root := moduleRoot(t)
	allowedNet := map[string]bool{"internal/restart/serve.go": true, "internal/linesock/linesock.go": true, "internal/trackfd/trackfd.go": true, "cmd/aguard/forkguard.go": true, "cmd/aguard/main.go": true}
	commands := map[string]bool{"sh": true, "systemctl": true, "journalctl": true, "ssh": true, "git": true, "tmux": true, "systemd-run": true, "podman": true, "graft": true, "tl": true, "worker": true, "docker": true}
	variableCommands := map[string]string{
		"internal/testutil/agent_tree.go:StartAgentTreeOutput": "тестовый помощник: bash под именем claude",
		"cmd/cl/supervise.go:compactSession":                   "configured systemd-run command",
		"cmd/cl/supervise.go:start":                            "configured systemd-run command",
		"cmd/aguard/ticket.go:findClassTicket":                 "configured tk executable",
		"cmd/aguard/ticket.go:tkRun":                           "configured tk executable",
		"cmd/aguard/queue.go:writeQueueTicketNote":             "configured tk executable",
		"cmd/aguard/queue.go:queueTicketsWithTable":            "configured tk executable",
		"cmd/aguard/queue.go:queueTicketsProject":              "configured tk executable",
		"cmd/aguard/queue_wake.go:nextForQueue":                "configured tk executable",
		"cmd/aguard/queue_wake.go:wakeCandidates":              "configured tk executable",
		"cmd/aguard/queue_external.go:readQueueExternal":       "configured tk executable",
		"cmd/aguard/codex.go:appServer":                        "configured codex executable",
		"cmd/aguard/codex.go:noteTicket":                       "configured tk executable",
		"cmd/aguard/said.go:saidWorkerPick":                    "configured worker executable: worker account pick",
		"cmd/aguard/night.go:nightPauseHolds":                  "configured night command",
		"cmd/aguard/io_bench.go:startBenchChild":               "fixed sh -c command from io bench variant",
		"cmd/aguard/forkguard.go:forkguardExecCommand":         "fixed worker stop or systemctl stop action selected from a cgroup unit name",
	}
	deliverCalls := 0
	knownVariableCalls := map[string]bool{}
	for _, path := range goFiles(t, root, false) {
		rel, _ := filepath.Rel(root, path)
		file := parseFile(t, token.NewFileSet(), path)
		imports := map[string]string{}
		for _, imp := range file.Imports {
			name, _ := strconv.Unquote(imp.Path.Value)
			if name == "net/http" || name == "net/smtp" || name == "net/mail" {
				t.Errorf("%s: импорт запрещённого канала %s", rel, name)
			}
			if name == "net" && !allowedNet[filepath.ToSlash(rel)] {
				t.Errorf("%s: импорт net не разрешён; новый канал или команда — добавить в список осознанно", rel)
			}
			if name == "github.com/aiseeq/akit/v2/deliver" {
				alias := filepath.Base(name)
				if imp.Name != nil {
					alias = imp.Name.Name
				}
				imports[alias] = name
			}
		}
		fnName := "<file>"
		ast.Inspect(file, func(n ast.Node) bool {
			if fn, ok := n.(*ast.FuncDecl); ok {
				fnName = fn.Name.Name
			}
			if selector, ok := n.(*ast.SelectorExpr); ok && (selector.Sel.Name == "Send" || selector.Sel.Name == "ToSession") {
				if id, ok := selector.X.(*ast.Ident); ok && imports[id.Name] == "github.com/aiseeq/akit/v2/deliver" {
					if filepath.ToSlash(rel) != "cmd/aguard/send.go" {
						t.Errorf("%s: deliver.%s вне cmd/aguard/send.go", rel, selector.Sel.Name)
					}
					deliverCalls++
				}
			}
			c, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			if s, ok := c.Fun.(*ast.SelectorExpr); ok && (s.Sel.Name == "Command" || s.Sel.Name == "CommandContext") {
				if id, ok := s.X.(*ast.Ident); ok && id.Name == "exec" {
					idx := 0
					if s.Sel.Name == "CommandContext" {
						idx = 1
					}
					if len(c.Args) <= idx {
						return true
					}
					loc := filepath.ToSlash(rel) + ":" + fnName
					if lit, ok := c.Args[idx].(*ast.BasicLit); ok && lit.Kind == token.STRING {
						cmd, e := strconv.Unquote(lit.Value)
						if e == nil && !commands[cmd] {
							t.Errorf("%s: exec.Command(%q): новый канал или команда — добавить в список осознанно", rel, cmd)
						}
					} else if variableCommands[loc] == "" {
						t.Errorf("%s: переменное имя команды: новый канал или команда — добавить в список осознанно", loc)
					} else {
						knownVariableCalls[loc] = true
					}
				}
			}
			return true
		})
	}
	if deliverCalls != 1 {
		t.Errorf("deliver.Send и ToSession: найдено %d вызовов, ожидался один в cmd/aguard/send.go", deliverCalls)
	}
	for loc, reason := range variableCommands {
		if !knownVariableCalls[loc] {
			t.Errorf("разрешённый вызов команды отсутствует: %s (%s)", loc, reason)
		}
	}
}

func TestInterruptionRegistryMatchesCode(t *testing.T) {
	root := moduleRoot(t)
	fset := token.NewFileSet()
	parsed := make(map[string]*ast.File)
	parse := func(path string) *ast.File {
		if f := parsed[path]; f != nil {
			return f
		}
		f := parseFile(t, fset, path)
		parsed[path] = f
		return f
	}
	functionsByPath := make(map[string]map[string]*ast.FuncDecl)
	function := func(path, name string) *ast.FuncDecl {
		byName := functionsByPath[path]
		if byName == nil {
			byName = make(map[string]*ast.FuncDecl)
			ast.Inspect(parse(filepath.Join(root, filepath.FromSlash(path))), func(n ast.Node) bool {
				if fn, ok := n.(*ast.FuncDecl); ok {
					if byName[fn.Name.Name] == nil {
						byName[fn.Name.Name] = fn
					}
				}
				return true
			})
			functionsByPath[path] = byName
		}
		return byName[name]
	}
	locations := map[string][]string{
		"orphans.stop": {"internal/orphans/stop.go:Stop"}, "orphans.term": {"internal/orphans/stop.go:term"},
		"orphans.kill": {"internal/orphans/stop.go:Stop"}, "orphans.container": {"internal/orphans/stop.go:podmanStop"},
		"forkguard.action": {"cmd/aguard/main.go:dispatch", "cmd/aguard/main.go:dispatchLate", "cmd/aguard/forkguard.go:forkguardCmd", "cmd/aguard/forkguard.go:forkguardRun", "cmd/aguard/forkguard.go:forkguardHandleResult", "cmd/aguard/forkguard.go:forkguardHandleDecision", "cmd/aguard/forkguard.go:forkguardAttempt", "cmd/aguard/forkguard.go:forkguardRunCommand", "cmd/aguard/forkguard.go:forkguardExecCommand", "cmd/aguard/forkguard_delivery.go:forkguardPCPoll", "cmd/aguard/forkguard_delivery.go:forkguardConsumePC", "cmd/aguard/forkguard_delivery.go:forkguardHandlePCEvent", "cmd/aguard/forkguard_delivery.go:forkguardStopPCWorker"},
		"sigguard.deny":    {"cmd/aguard/sigguard.go:sigguardSend"}, "ceiling.oom": {"cmd/aguard/ceiling.go:ceilingGoneNotice"},
		"selinux.stop":   {"internal/selinux/stop.go:Stop", "internal/selinux/stop.go:freeze", "internal/selinux/stop.go:round", "internal/selinux/stop.go:sendAll", "internal/selinux/stop.go:send", "cmd/aguard/selinux.go:selinuxLoop", "cmd/aguard/selinux.go:newSelinuxWatch"},
		"io.bench.scope": {"cmd/aguard/io_bench.go:Stop", "cmd/aguard/io_bench.go:Signal", "cmd/aguard/io_bench.go:benchHold", "cmd/aguard/io_bench.go:runBenchHold", "cmd/aguard/io.go:ioCmd"},
		"night.run":      {"cmd/aguard/night_fallback.go:clean"}, "io.service": {"cmd/aguard/io_report.go:ioImport"},
		"io.dump_signal": {"cmd/aguard/io.go:ioSignal", "cmd/aguard/io.go:ioDump"}, "cl.supervise": {"cmd/cl/supervise.go:watch", "cmd/cl/supervise.go:compactSession", "cmd/cl/supervise.go:start"},
		"cl.signal":  {"cmd/cl/supervise.go:watch", "cmd/cl/supervise.go:signalChild"},
		"cl.console": {"cmd/cl/console.go:start", "cmd/cl/console.go:stopChild"}, "track.check.cleanup": {"internal/track/check.go:stopChild", "internal/track/check.go:Check"},
		"child.timeout": {
			"internal/guiwatch/watch.go:journalWindow", "internal/guiwatch/watch.go:kernelJournalWindow", "cmd/aguard/disk.go:diskFacts",
			"cmd/aguard/ticket.go:findClassTicket", "cmd/aguard/ticket.go:tkRun", "cmd/aguard/codex.go:appServer",
			"cmd/aguard/codex.go:noteTicket", "cmd/aguard/said.go:saidWorkerPick", "cmd/aguard/codex_userref.go:tlUserRef", "cmd/aguard/transcript_rotate.go:storedTranscript", "cmd/aguard/sigguard.go:startJournal", "cmd/aguard/ceiling.go:ceilingJournalCursor",
			"cmd/aguard/cpu.go:cpuRemote", "cmd/aguard/cpu.go:cpuSSH", "cmd/aguard/cpu.go:dockerNames", "cmd/aguard/resource_days.go:resourceEnded", "cmd/aguard/queue.go:writeQueueTicketNote", "cmd/aguard/queue.go:ticketFileTracked", "cmd/aguard/queue.go:queueTicketsWithTable", "cmd/aguard/queue.go:queueTicketsProject",
			"cmd/aguard/queue_wake.go:nextForQueue", "cmd/aguard/queue_wake.go:wakeCandidates", "cmd/aguard/queue_wake.go:workerOwners", "cmd/aguard/queue_external.go:readQueueExternal",
			"cmd/aguard/cpu_stray.go:readStrays", "internal/orphans/stop.go:podmanStop",
			"cmd/aguard/night.go:nightPauseHolds", "cmd/aguard/io_sudo.go:readJournal",
			"cmd/aguard/ceiling.go:setCeiling", "cmd/aguard/io.go:ioSignal",
			"cmd/aguard/night_fallback.go:start", "cmd/aguard/night_fallback.go:status", "cmd/aguard/night_fallback.go:tail", "cmd/aguard/night_fallback.go:clean",
			"cmd/aguard/io_bench.go:startBenchChild", "cmd/aguard/io_bench.go:Stop",
			"cmd/aguard/user_freeze.go:seedJournalCursor", "cmd/aguard/user_freeze.go:followKwinJournal", "cmd/aguard/user_freeze.go:followKwinJournalOnce",
			"cmd/aguard/forkguard.go:resolveForkguardSSHHost", "cmd/aguard/forkguard.go:forkguardAppendPending",
			"cmd/aguard/forkguard.go:forkguardPCWorkerDescription",
			"cmd/aguard/journal_lag.go:readJournalLag", "cmd/aguard/journal_lag.go:readJournalLagWithWarning", "cmd/aguard/journal_lag.go:readJournalLagRange", "cmd/aguard/journal_lag.go:journalLagLoop", "cmd/aguard/journal_lag.go:consumeJournalLagChild", "cmd/aguard/journal_lag.go:stopJournalChild", "cmd/aguard/journal_lag.go:stopJournalChildByDefault", "cmd/aguard/journal_lag.go:stopJournalProcess",
		},
	}
	entries := map[string]bool{}
	for _, x := range Interruptions() {
		entries[x.ID] = true
	}
	allowed := map[string]bool{}
	allowedPairs := map[string]map[string]bool{}
	for id, locs := range locations {
		if !entries[id] {
			t.Errorf("нет таблицы прерываний %s", id)
			continue
		}
		for _, loc := range locs {
			allowed[loc] = true
			path, fnName, _ := strings.Cut(loc, ":")
			if function(path, fnName) == nil {
				t.Errorf("%s: место %s отсутствует", id, loc)
			}
		}
	}
	for caller, targets := range map[string][]string{
		"cmd/cl/supervise.go:compactSession":          {"cmd/cl/supervise.go:signalChild"},
		"cmd/aguard/orphans.go:orphansAct":            {"internal/orphans/stop.go:Stop"},
		"cmd/aguard/track.go:trackCmd":                {"internal/track/check.go:Check"},
		"cmd/aguard/forkguard.go:forkguardAttempt":    {"cmd/aguard/forkguard.go:forkguardRunCommand"},
		"cmd/aguard/forkguard.go:forkguardRunCommand": {"cmd/aguard/forkguard.go:forkguardExecCommand"},

		"cmd/aguard/forkguard_delivery.go:forkguardPCPoll":        {"cmd/aguard/forkguard_delivery.go:forkguardConsumePC"},
		"cmd/aguard/forkguard_delivery.go:forkguardConsumePC":     {"cmd/aguard/forkguard_delivery.go:forkguardHandlePCEvent"},
		"cmd/aguard/forkguard_delivery.go:forkguardHandlePCEvent": {"cmd/aguard/forkguard_delivery.go:forkguardStopPCWorker"},
		"cmd/aguard/forkguard_delivery.go:forkguardStopPCWorker":  {"cmd/aguard/forkguard.go:forkguardExecCommand"},
		"cmd/aguard/io_report.go:ioImport":                        {"cmd/aguard/io.go:ioSignal"},
		"cmd/cl/supervise.go:start":                               {"cmd/cl/supervise.go:launch"},
		"cmd/aguard/main.go:main":                                 {"cmd/aguard/main.go:dispatch"},
		"cmd/aguard/orphans.go:orphansRound":                      {"cmd/aguard/orphans.go:orphansAct"},
		"cmd/aguard/io_bench.go:ioBench":                          {"cmd/aguard/io_bench.go:runIOBench"},
		"cmd/aguard/main.go:watchers":                             {"cmd/aguard/orphans.go:orphansRound"},
		"cmd/aguard/io.go:ioCmd":                                  {"cmd/aguard/io.go:ioDump", "cmd/aguard/io_report.go:ioImport", "cmd/aguard/io_bench.go:ioBench", "cmd/aguard/io_bench.go:benchHold", "cmd/aguard/journal_lag.go:ioJournalLag"},
		"cmd/aguard/orphans.go:orphansCmd":                        {"cmd/aguard/orphans.go:orphansRound"},
		"cmd/aguard/main.go:run":                                  {"cmd/aguard/main.go:watchers", "cmd/aguard/io_service.go:ioLoop", "cmd/aguard/selinux.go:selinuxLoop"},
		"cmd/aguard/selinux.go:selinuxLoop":                       {"cmd/aguard/selinux.go:newSelinuxWatch"},
		"cmd/aguard/selinux.go:newSelinuxWatch":                   {"cmd/aguard/forkguard.go:forkguardExecCommand"},
		"internal/selinux/stop.go:Stop":                           {"internal/selinux/stop.go:freeze", "internal/selinux/stop.go:sendAll"},
		"internal/selinux/stop.go:freeze":                         {"internal/selinux/stop.go:round", "internal/selinux/stop.go:sendAll"},
		"internal/selinux/stop.go:round":                          {"internal/selinux/stop.go:send"},
		"internal/selinux/stop.go:sendAll":                        {"internal/selinux/stop.go:send"},
		"cmd/aguard/io_service.go:ioLoop":                         {"cmd/aguard/journal_lag.go:journalLagLoop"},
		"cmd/aguard/journal_lag.go:journalLagLoop":                {"cmd/aguard/journal_lag.go:consumeJournalLagChild"},
		"cmd/aguard/journal_lag.go:consumeJournalLagChild":        {"cmd/aguard/journal_lag.go:stopJournalChild"},
		"cmd/aguard/journal_lag.go:readJournalLagRange":           {"cmd/aguard/journal_lag.go:stopJournalProcess"},
		"cmd/aguard/journal_lag.go:stopJournalChild":              {"cmd/aguard/journal_lag.go:stopJournalProcess"},
		"cmd/cl/supervise.go:supervise":                           {"cmd/cl/supervise.go:start", "cmd/cl/supervise.go:watch", "cmd/cl/supervise.go:compactSession"},
		"cmd/cl/main.go:main":                                     {"cmd/cl/supervise.go:supervise"},
		"cmd/cl/supervise.go:launch":                              {"cmd/cl/console.go:start"},
		"cmd/cl/console.go:start":                                 {"cmd/cl/console.go:stopChild"},
		"internal/track/check.go:Check":                           {"internal/track/check.go:stopChild"},
		"internal/orphans/stop.go:Stop":                           {"internal/orphans/stop.go:term"},
		"cmd/aguard/io_bench.go:benchHold":                        {"cmd/aguard/io_bench.go:runBenchHold"},
		"cmd/aguard/io.go:ioDump":                                 {"cmd/aguard/io.go:ioSignal"},
		"cmd/aguard/journal_lag.go:readJournalLagWithWarning":     {"cmd/aguard/journal_lag.go:readJournalLagRange"},
		"cmd/aguard/journal_lag.go:readJournalLag":                {"cmd/aguard/journal_lag.go:readJournalLagWithWarning"},
		"cmd/aguard/journal_lag.go:ioJournalLag":                  {"cmd/aguard/journal_lag.go:readJournalLagWithWarning"},
		"cmd/cl/supervise.go:watch":                               {"cmd/cl/supervise.go:signalChild"},
		"cmd/aguard/io_bench.go:runBenchHold":                     {"cmd/aguard/io_bench.go:Signal"},
		"cmd/aguard/io_bench.go:runBenchTrial":                    {"cmd/aguard/io_bench.go:Stop"},
		"cmd/aguard/io_bench.go:runIOBench":                       {"cmd/aguard/io_bench.go:runBenchTrial"},
		"cmd/aguard/main.go:dispatch":                             {"cmd/aguard/main.go:run", "cmd/aguard/orphans.go:orphansCmd", "cmd/aguard/track.go:trackCmd", "cmd/aguard/io.go:ioCmd", "cmd/aguard/main.go:dispatchLate"},
		"cmd/aguard/main.go:dispatchLate":                         {"cmd/aguard/forkguard.go:forkguardCmd"},
		"cmd/aguard/forkguard.go:forkguardCmd":                    {"cmd/aguard/forkguard.go:forkguardRun"},
		"cmd/aguard/forkguard.go:forkguardRun":                    {"cmd/aguard/forkguard.go:forkguardHandleResult", "cmd/aguard/forkguard_delivery.go:forkguardPCPoll"},
		"cmd/aguard/forkguard.go:forkguardHandleResult":           {"cmd/aguard/forkguard.go:forkguardHandleDecision"},
		"cmd/aguard/forkguard.go:forkguardHandleDecision":         {"cmd/aguard/forkguard.go:forkguardAttempt"},
	} {
		if allowedPairs[caller] == nil {
			allowedPairs[caller] = map[string]bool{}
		}
		for _, target := range targets {
			allowedPairs[caller][target] = true
		}
	}
	wants := map[string]string{
		"internal/orphans/stop.go:Stop":       "PidfdSendSignal",
		"internal/orphans/stop.go:term":       "PidfdSendSignal",
		"internal/orphans/stop.go:podmanStop": "CommandContext", "cmd/aguard/sigguard.go:sigguardSend": "sendUrgent",
		"cmd/aguard/ceiling.go:ceilingGoneNotice": "sendCeilingOOMNotice", "cmd/aguard/night_fallback.go:clean": "Command",
		"cmd/aguard/io.go:ioSignal":                    "Command",
		"cmd/aguard/io_bench.go:Stop":                  "CommandContext",
		"cmd/aguard/forkguard.go:forkguardExecCommand": "CommandContext",

		"cmd/cl/supervise.go:signalChild": "SignalChild", "cmd/cl/supervise.go:watch": "signalChild",
		"cmd/cl/supervise.go:compactSession": "signalChild", "cmd/cl/console.go:start": "stopChild",
		"cmd/cl/console.go:stopChild": "StopChild", "internal/track/check.go:Check": "stopChild",
		"internal/track/check.go:stopChild":                   "StopChild",
		"cmd/aguard/journal_lag.go:stopJournalProcess":        "journalStopChild",
		"cmd/aguard/journal_lag.go:stopJournalChildByDefault": "StopChild",
	}
	for loc, want := range wants {
		path, fnName, _ := strings.Cut(loc, ":")
		found := false
		if fn := function(path, fnName); fn != nil {
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				if call, ok := n.(*ast.CallExpr); ok {
					switch x := call.Fun.(type) {
					case *ast.Ident:
						if x.Name == want {
							found = true
						}
					case *ast.SelectorExpr:
						if x.Sel.Name == want {
							found = true
						}
					}
				}
				return true
			})
		}
		if !found {
			t.Errorf("%s: ожидаемое действие %s не найдено", loc, want)
		}
	}
	// Вычисляем сигналящие функции из AST и распространяем свойство по вызовам
	// функций и методов как внутри пакета, так и через импорт модулей.
	type fnKey struct{ dir, receiver, name string }
	functions := map[fnKey]*ast.FuncDecl{}
	methodsByName := map[string][]fnKey{}
	functionLocations := map[fnKey]string{}
	direct := map[fnKey]bool{}
	callers := map[fnKey][]fnKey{}
	type interfaceCall struct {
		caller fnKey
		method string
		iface  types.Type
	}
	var interfaceCalls []interfaceCall
	packages, exportFiles, packageDirs := goTypePackages(t, root)
	pkgByDir := map[string]*types.Package{}
	lookup := func(importPath string) (io.ReadCloser, error) {
		path := exportFiles[importPath]
		if path == "" {
			return nil, fmt.Errorf("go list did not provide export data for %s", importPath)
		}
		return os.Open(path)
	}
	exportImp := importer.ForCompiler(token.NewFileSet(), "gc", lookup)
	checkedByPath := map[string]*types.Package{}
	imp := importerFunc(func(path string) (*types.Package, error) {
		if pkg := checkedByPath[path]; pkg != nil {
			return pkg, nil
		}
		return exportImp.Import(path)
	})
	for _, source := range packages {
		files := make([]*ast.File, 0, len(source.files))
		for _, path := range source.files {
			f := parse(path)
			files = append(files, f)
		}
		packageImports := map[string]bool{}
		shadowed := map[string]bool{}
		// Пакет, который импортирует пакеты модуля, проверяется всегда: иначе зависимые от него пакеты получат его
		// из export data, с другими объектами типов модуля, и проверка типов ложно упадёт (ревью 3, 28.11).
		needsTypes := false
		for _, file := range files {
			for _, imp := range file.Imports {
				pkgPath, err := strconv.Unquote(imp.Path.Value)
				if err != nil {
					t.Fatalf("invalid import path %q in %s: %v", imp.Path.Value, source.importPath, err)
				}
				name := filepath.Base(pkgPath)
				if imp.Name != nil {
					name = imp.Name.Name
				}
				packageImports[name] = true
				if pkgPath == modulePath || strings.HasPrefix(pkgPath, modulePath+"/") {
					needsTypes = true
				}
			}
			ast.Inspect(file, func(n ast.Node) bool {
				var names []*ast.Ident
				switch x := n.(type) {
				case *ast.AssignStmt:
					if x.Tok == token.DEFINE {
						for _, lhs := range x.Lhs {
							if id, ok := lhs.(*ast.Ident); ok {
								names = append(names, id)
							}
						}
					}
				case *ast.Field:
					names = append(names, x.Names...)
				case *ast.RangeStmt:
					if x.Tok == token.DEFINE {
						for _, expr := range []ast.Expr{x.Key, x.Value} {
							if id, ok := expr.(*ast.Ident); ok {
								names = append(names, id)
							}
						}
					}
				case *ast.TypeSpec:
					names = append(names, x.Name)
				case *ast.ValueSpec:
					names = append(names, x.Names...)
				}
				for _, id := range names {
					if packageImports[id.Name] {
						shadowed[id.Name] = true
					}
				}
				return true
			})
		}
		// Package-qualified calls are resolved from imports below. Type-check
		// only packages that declare methods or call a method through a local
		// value; those are the only packages whose Selections affect this graph.
		for _, file := range files {
			if needsTypes {
				break
			}
			ast.Inspect(file, func(n ast.Node) bool {
				if fn, ok := n.(*ast.FuncDecl); ok && fn.Recv != nil {
					needsTypes = true
					return false
				}
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				id, ok := sel.X.(*ast.Ident)
				if !ok || !packageImports[id.Name] || shadowed[id.Name] {
					needsTypes = true
					return false
				}
				return true
			})
			if needsTypes {
				break
			}
		}
		info := &types.Info{Selections: map[*ast.SelectorExpr]*types.Selection{}}
		var checkedPkg *types.Package
		if needsTypes {
			var firstTypeError error
			conf := types.Config{
				Importer: imp,
				Error: func(err error) {
					if firstTypeError == nil {
						firstTypeError = err
					}
				},
			}
			var err error
			checkedPkg, err = conf.Check(source.importPath, fset, files, info)
			if err != nil {
				t.Fatalf("type check %s: %v (first error: %v)", source.importPath, err, firstTypeError)
			}
			checkedByPath[source.importPath] = checkedPkg
			pkgByDir[source.dir] = checkedPkg
		}
		dir := source.dir
		resolveReceiver := func(receiver string) string {
			if checkedPkg == nil {
				return receiver
			}
			if tn, ok := checkedPkg.Scope().Lookup(receiver).(*types.TypeName); ok {
				if named := namedBase(tn.Type()); named != nil {
					return named.Obj().Name()
				}
			}
			return receiver
		}
		for _, path := range source.files {
			file := parse(path)
			rel, _ := filepath.Rel(root, path)
			imports := map[string]string{}
			for _, imp := range file.Imports {
				pkgPath, err := strconv.Unquote(imp.Path.Value)
				if err != nil {
					t.Fatalf("invalid import path %q in %s: %v", imp.Path.Value, path, err)
				}
				if _, ok := packageDirs[pkgPath]; !ok {
					continue
				}
				name := filepath.Base(pkgPath)
				if imp.Name != nil {
					name = imp.Name.Name
				}
				imports[name] = packageDirs[pkgPath]
			}
			var current fnKey
			ast.Inspect(file, func(n ast.Node) bool {
				if fn, ok := n.(*ast.FuncDecl); ok {
					receiver := ""
					if fn.Recv != nil && len(fn.Recv.List) != 0 {
						field := fn.Recv.List[0]
						receiver = resolveReceiver(receiverTypeName(field.Type))
					}
					current = fnKey{dir, receiver, fn.Name.Name}
					functions[current] = fn
					if receiver != "" {
						methodsByName[fn.Name.Name] = append(methodsByName[fn.Name.Name], current)
					}
					functionLocations[current] = filepath.ToSlash(rel) + ":" + fn.Name.Name
					ast.Inspect(fn.Body, func(inner ast.Node) bool {
						call, ok := inner.(*ast.CallExpr)
						if !ok {
							return true
						}
						if sel, ok := call.Fun.(*ast.SelectorExpr); ok {
							name := sel.Sel.Name
							isSignalType := name == "Signal" && selectorRoot(sel.X) == "syscall"
							if (name == "Signal" && len(call.Args) > 0 && !isSignalType && !literalSignal(call.Args[0], "SIGWINCH")) || name == "Kill" || name == "Tgkill" || name == "PidfdSendSignal" || akitSignal[name] {
								if name != "PidfdSendSignal" || len(call.Args) <= 1 || !isZero(call.Args[1]) {
									direct[current] = true
								}
							}
							if (name == "Command" || name == "CommandContext") && (isStopExec(call) || functionLocations[current] == "cmd/aguard/forkguard.go:forkguardExecCommand") {
								direct[current] = true
							}
						}
						switch fun := call.Fun.(type) {
						case *ast.Ident:
							callers[current] = append(callers[current], fnKey{dir, "", fun.Name})
						case *ast.SelectorExpr:
							if id, ok := fun.X.(*ast.Ident); ok {
								if targetDir, ok := imports[id.Name]; ok {
									callers[current] = append(callers[current], fnKey{targetDir, "", fun.Sel.Name})
								}
							}
							if selection := info.Selections[fun]; selection != nil {
								method, ok := selection.Obj().(*types.Func)
								if !ok {
									return true
								}
								signature, ok := method.Type().(*types.Signature)
								if !ok {
									return true
								}
								methodRecv := selection.Recv()
								if declaredRecv := signature.Recv(); declaredRecv != nil {
									methodRecv = declaredRecv.Type()
								}
								if _, ok := interfaceType(methodRecv); ok {
									interfaceCalls = append(interfaceCalls, interfaceCall{current, fun.Sel.Name, methodRecv})
								} else if declaredRecv := signature.Recv(); declaredRecv != nil {
									if named := namedBase(declaredRecv.Type()); named != nil && named.Obj().Pkg() != nil {
										if targetDir, ok := packageDirs[named.Obj().Pkg().Path()]; ok {
											callers[current] = append(callers[current], fnKey{targetDir, named.Obj().Name(), fun.Sel.Name})
										}
									}
								}
							}
						}
						return true
					})
					return false
				}
				return true
			})
		}
	}
	for _, dispatch := range interfaceCalls {
		// Interface dispatch conservatively reaches every same-named method in
		// this module whose receiver type implements the interface, using the
		// same checked package objects used while resolving the interface.
		for _, candidate := range methodsByName[dispatch.method] {
			if implementsReceiver(candidate.receiver, dispatch.iface, pkgByDir[candidate.dir]) {
				callers[dispatch.caller] = append(callers[dispatch.caller], candidate)
			}
		}
	}
	actualPairs := map[string]bool{}
	for caller, targets := range callers {
		for _, target := range targets {
			actualPairs[functionLocations[caller]+"\x00"+functionLocations[target]] = true
		}
	}
	for caller, targets := range allowedPairs {
		for target := range targets {
			if !actualPairs[caller+"\x00"+target] {
				t.Errorf("разрешённая пара %s -> %s отсутствует в графе вызовов", caller, target)
			}
		}
	}
	signalFns := maps.Clone(direct)
	changed := true
	for changed {
		changed = false
		for caller, targets := range callers {
			for _, target := range targets {
				if signalFns[target] && !signalFns[caller] {
					signalFns[caller] = true
					changed = true
				}
			}
		}
	}
	for caller, targets := range callers {
		if !signalFns[caller] {
			continue
		}
		for _, target := range targets {
			if signalFns[target] && !allowedPairs[functionLocations[caller]][functionLocations[target]] {
				t.Errorf("%s: вызов сигналящей функции %s (%q) — новое место прерывания, добавьте в guide", functionLocations[caller], target.name, functionLocations[target])
			}
		}
	}
	allowedStop := map[string]map[string]bool{
		"cmd/aguard/night_fallback.go:clean":  {"dynamic": true},
		"cmd/aguard/io.go:ioSignal":           {"kill": true},
		"cmd/aguard/io_bench.go:Stop":         {"stop": true},
		"internal/orphans/stop.go:podmanStop": {"dynamic": true},
	}
	for _, path := range goFiles(t, root, false) {
		rel, _ := filepath.Rel(root, path)
		file := parse(path)
		fnName := ""
		ast.Inspect(file, func(n ast.Node) bool {
			if fn, ok := n.(*ast.FuncDecl); ok {
				fnName = fn.Name.Name
			}
			loc := filepath.ToSlash(rel) + ":" + fnName
			if s, ok := n.(*ast.SelectorExpr); ok {
				name := s.Sel.Name
				if name == "Kill" || name == "Tgkill" || name == "PidfdSendSignal" || name == "StopChild" || name == "Signal" || akitSignal[name] {
					if name == "Signal" {
						call, ok := parentCall(file, s)
						if !ok || len(call.Args) == 0 || selectorRoot(s.X) == "syscall" || literalSignal(call.Args[0], "SIGWINCH") {
							return true
						}
					}
					if name == "PidfdSendSignal" {
						if call, ok := parentCall(file, s); ok && len(call.Args) > 1 {
							if lit, ok := call.Args[1].(*ast.BasicLit); ok && lit.Value == "0" {
								return true
							}
						}
					}
					if !allowed[loc] {
						t.Errorf("%s: новое место прерывания %s — добавьте в guide", loc, name)
					}
				}
			}
			if call, ok := n.(*ast.CallExpr); ok {
				if s, ok := call.Fun.(*ast.SelectorExpr); ok && s.Sel.Name == "CommandContext" {
					if id, ok := s.X.(*ast.Ident); ok && id.Name == "exec" && !allowed[loc] {
						t.Errorf("%s: CommandContext прерывает дочернюю команду по контексту, добавьте в guide", loc)
					}
				}
				if s, ok := call.Fun.(*ast.SelectorExpr); ok && (s.Sel.Name == "Command" || s.Sel.Name == "CommandContext") {
					if id, ok := s.X.(*ast.Ident); ok && id.Name == "exec" {
						cmdIndex := 0
						if s.Sel.Name == "CommandContext" {
							cmdIndex = 1
						}
						cmdName := ""
						if len(call.Args) > cmdIndex {
							if lit, ok := call.Args[cmdIndex].(*ast.BasicLit); ok {
								cmdName, _ = strconv.Unquote(lit.Value)
							}
						}
						argsStart := cmdIndex + 1
						for _, arg := range call.Args[argsStart:] {
							if lit, ok := arg.(*ast.BasicLit); ok && lit.Kind == token.STRING {
								text, _ := strconv.Unquote(lit.Value)
								if cmdName == "sh" && strings.Contains(text, "kill") {
									t.Errorf("%s: shell-команда kill без строки в guide", loc)
								}
							}
							if lit, ok := arg.(*ast.BasicLit); ok {
								text, _ := strconv.Unquote(lit.Value)
								if text == "stop" || text == "kill" {
									if !allowedStop[loc][text] {
										t.Errorf("%s: стоп-команда без строки в guide", loc)
									}
								}
							}
						}
						if fnName == "clean" && !allowedStop[loc]["dynamic"] {
							t.Errorf("%s: команда с verb из конфигурации может быть stop/kill; добавьте в guide", loc)
						}
					}
				}
			}
			return true
		})
	}
}

func literalSignal(expr ast.Expr, want string) bool {
	sel, ok := expr.(*ast.SelectorExpr)
	return ok && sel.Sel.Name == want
}

func selectorRoot(expr ast.Expr) string {
	for {
		sel, ok := expr.(*ast.SelectorExpr)
		if !ok {
			break
		}
		expr = sel.X
	}
	if id, ok := expr.(*ast.Ident); ok {
		return id.Name
	}
	return ""
}

func isZero(expr ast.Expr) bool {
	lit, ok := expr.(*ast.BasicLit)
	return ok && lit.Value == "0"
}

func isStopExec(call *ast.CallExpr) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || (sel.Sel.Name != "Command" && sel.Sel.Name != "CommandContext") {
		return false
	}
	idx := 0
	if sel.Sel.Name == "CommandContext" {
		idx = 1
	}
	for _, arg := range call.Args[idx+1:] {
		if lit, ok := arg.(*ast.BasicLit); ok && lit.Kind == token.STRING {
			value, _ := strconv.Unquote(lit.Value)
			if value == "stop" || value == "kill" || strings.Contains(value, "kill ") {
				return true
			}
		}
	}
	return false
}

func parentCall(file *ast.File, node ast.Node) (*ast.CallExpr, bool) {
	var found *ast.CallExpr
	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		if call.Fun == node {
			found = call
		}
		if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel == node {
			found = call
		}
		return true
	})
	return found, found != nil
}

// akitSignal — функции akit/proc, которые шлют сигнал (go doc github.com/aiseeq/akit/v2/proc): место прерывания, как Kill.
var akitSignal = map[string]bool{"SignalChild": true, "SignalDescendant": true, "CancelByStop": true}

type importerFunc func(string) (*types.Package, error)

func (f importerFunc) Import(path string) (*types.Package, error) { return f(path) }
