# aguard

`aguard` is a per-user daemon that watches Claude Code sessions and their child processes, along with the machine they run on. It records resource use and pressure, orphaned processes, `/tmp` usage, memory and disk growth, I/O and GUI stalls, forgotten background commands, agent waits and failures, context compaction, and scheduled overnight runs. It is designed to observe and report by default; it does not impose memory limits or routinely stop work. Alerts are sent as messages to agent sessions.

The daemon runs as a [systemd user service](deploy/aguard.service). Shared session and process handling uses [`github.com/aiseeq/akit`](go.mod). The design and implementation notes are in [docs/design.md](docs/design.md) and [docs/spec.md](docs/spec.md) (in Russian).

## Install

Requirements: Go 1.26.0 (the version declared in [go.mod](go.mod)) or newer, a running systemd user manager, and Linux with cgroup v2.

Build and install the binary, service unit, and example configuration:

```sh
go build -o bin/ ./cmd/...
install -D -m 0755 bin/aguard ~/.local/bin/aguard
install -D -m 0755 bin/cl ~/bin/cl                                   # optional session launcher
install -D -m 0644 deploy/aguard.service ~/.config/systemd/user/aguard.service
install -D -m 0644 cmd/cl/agents.slice ~/.config/systemd/user/agents.slice
[ -f ~/.config/aguard/config.toml ] || install -D -m 0644 deploy/config.example.toml ~/.config/aguard/config.toml
systemctl --user daemon-reload
systemctl --user enable --now aguard
```

The project’s [graft install task](.graft.yaml) also builds the tools and installs the user service; it preserves an existing configuration. `/tmp` ownership tracking runs inside the daemon; its fanotify and proc connector descriptors come from a small root helper, `aguard-track-helper`, installed once with `graft install-helper` (sudo). Later daemon updates need no sudo.

## Commands

Run `aguard` without arguments to print the full usage, flags, and subcommands.

- `aguard run` starts the daemon; systemd normally runs this command.
- `aguard quiet`, `aguard quiet on --until <time> [--why <text>] [--by <name>]` (missing `--why`/`--by` or a term beyond 7 days print a finding, not an error), and `aguard quiet off` inspect, enable, or disable quiet mode.
- `aguard orphans tick` checks for processes left by ended Claude Code sessions. Run with `-dry-run` to inspect a pass.
- `aguard tmp tick`, `report`, and `send-test` check `/tmp`, summarize recorded usage, or verify message delivery.
- `aguard rm [--batch N] [--dirty BYTES] [--psi PERCENT] [--wait DURATION] PATH...` removes only the named paths in batches and waits for IO pressure; it refuses `/`, `$HOME` and its ancestors, paths outside `$HOME`, `/tmp`, and `/var/tmp`, and requires every entry to belong to the current uid. Defaults come from `[remove]` (2000 files, 64 MiB Dirty+Writeback, PSI io full avg10 below 1%, at most 30 s per wait).
- `aguard memory tick` samples session memory; `report` reviews the recorded peaks; `evictors [-since 24h] [-top 15] [-json]` ranks anon-growth candidates during intervals when other cgroups in the user's slice gained swap.
- `aguard restart ask -pid N` asks whether `cl` may restart a session; useful for inspecting one decision.
- `aguard restart wave` shows how the first restart on the installed Claude Code version went; after a failed one all restarts stop until `aguard restart wave -clear [-why TEXT]`.
- `aguard waits tick` processes transcript wait and failure events; `report` summarizes them.
- `aguard transcript-rotate -dry-run` compares closed transcripts with their copies in ClickHouse and, in the mode `act` or with `-act`, shows what would move to the trash; `-restore ID` takes a session out of the trash.
- `aguard compact tick` evaluates idle sessions for compaction or reset; `report` reviews decisions and outcomes.
- `aguard disk tick`, `retro`, `traces`, and `report` inspect disk growth and retained work traces, including historical estimates.
- `aguard said tick` classifies configured session messages; `report` summarizes classifications and usage.
- `aguard bgtask tick` checks for forgotten background commands.
- `aguard agentwaits tick` processes agent-created waits; `report` summarizes them.
- `aguard cpu tick` samples CPU pressure and runnable work on configured hosts.
- `aguard io report`, `now`, `series`, and `profiles` inspect I/O stall cases and service data; `record`, `dump`, and `at` capture or inspect manual samples; `import` imports older observer data.
- `aguard gui watch` samples GUI responsiveness for a bounded period; `report` reviews saved samples.
- `aguard remote tick` processes remote graft failure events.
- `aguard night tick` checks the configured overnight run and digest markers.
- `aguard report` summarizes daemon activity and observer errors.

Observer commands support `-dry-run` where shown by `aguard` usage. Reports accept observer-specific time-window and output flags.

The repository also includes [`cl`](cmd/cl/README.md), a Claude Code session launcher that asks aguard for restart and compaction decisions.

`cl --cl-ls [--under <папка>] [--json] [--timers]` lists live sessions. Add `--timers` to show each session's recovered CronCreate timers; JSON output includes them in each session's `timers` field; if the session transcript cannot be read, the text output prints `<session>	ошибка: <text>` and JSON has `timers_error` instead of `timers`.

## Configuration

The daemon reads `~/.config/aguard/config.toml` and reloads it on each observer pass. The [example configuration](deploy/config.example.toml) documents all available fields and defaults. The main sections are:

- `[admins]`: maps working-directory prefixes to session names that receive notices.
- `[orphans]`: policy for processes left by ended sessions; defaults to `observe`.
- `[tmp]`: `/tmp` ownership summaries and shared-cache cleanup; defaults to `observe`.
- `[memory]`: records session memory peaks without enforcing a limit.
- `[restart]`: restart decision settings used by `cl`; defaults to `log`.
- `[agentwaits]`: collection and retention for waits agents create themselves.
- `[waits]`: transcript-derived wait, API failure, hook timeout, and compaction statistics.
- `[transcript_rotate]`: check of closed transcripts against ClickHouse; defaults to `log`, `act` moves the sessions that match to a trash and deletes them after `trash_age`.
- `[compact]`: idle-session compaction and reset decisions; defaults to `log`.
- `[disk]`: disk growth, free-space, and trace observation; record walks run after a notable free-space change, with a maximum interval; decisions are logged by default.
- `[bgtask]`: detection thresholds for forgotten background commands; alerts are enabled by default.
- `[cpu]`: CPU pressure sampling and alert routing; alerts are enabled by default.
- `[io]`: I/O and memory pressure stall sampling; freezes are routed to the culprit's owner (letter when harm is ongoing, otherwise a `tk` ticket in its project); `aguard io route` replays the routing over saved cases.
- `[remove]`: shared batch size and Dirty+Writeback, PSI io full avg10, and wait limits used by automated and manual bulk deletion.
- `[gui]`: KDE Plasma and Chrome responsiveness sampling; defaults to logging.
- `[remote]`: detection of remote graft failures; alerts are enabled by default.
- `[codex]`: Codex weekly limit forecast; notices the lead before an early 100% and at 100%; alerts are enabled by default.
- `[night]`: overnight run and digest checks; alerts are enabled by default.
- `[said]`: transcript message classification; defaults to logging without writing the index.

Nested tables configure observer details: `[orphans.mute_until]` and `[[orphans.exclude]]` control orphan notices and exclusions; `[tmp.policy]`, `[tmp.pressure]`, `[tmp.escalation]`, and `[tmp.cache]` tune `/tmp` thresholds and cleanup; `[disk.owners]` maps paths to sessions, and `[[disk.traces]]` describes retained work traces. Unknown keys are errors. Most observers keep their state under `~/.local/state/aguard/`.

## Limitations

- Linux only; the daemon requires a systemd user manager and cgroup v2.
- Session discovery, transcript parsing, and session messages target Claude Code. `agentwaits` also reads Codex transcripts.
- `/tmp` ownership tracking depends on the root helper `aguard-track-helper`: without it the daemon logs the idle state once and retries. The daemon cannot read the working directory of root processes or measure directories closed to its user.
- I/O attribution accounts for filesystem writeback, including btrfs metadata and transaction work; disk usage uses FIEMAP where available.
- GUI sampling targets KDE Plasma (`kwin`, `plasmashell`) and Chrome processes, and collects matching user journal entries. Restart checks can read terminal content from tmux or KDE Konsole.
- Shared process and session support depends on [`github.com/aiseeq/akit`](go.mod).

## License

[MIT](LICENSE).
