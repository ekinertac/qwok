# qwok — agent guide

A CLI that registers local dev projects and runs/lists/stops them by name in the
background, wrapping **portless** for named `https://<name>.localhost` URLs.
"pm2 for local dev apps." Full design + rationale: `docs/superpowers/specs/2026-06-26-qwok-design.md` — read it first.

## Non-negotiable architecture (decided, do not re-litigate)

- **Wrap portless, never fork/reimplement it.** Launch by shelling out to
  `portless <name> <cmd>`. Read live status from `~/.portless/routes.json`
  (structured JSON, honor `PORTLESS_STATE_DIR`). Get an app's URL from
  `portless get <name>` (a documented single-value command — the URL reflects the
  live proxy scheme/port/TLD, which is NOT knowable by construction: e.g. a
  `--no-tls` proxy serves http on :80, not https on :443). **Never** parse
  portless's human-readable *table* output (`portless list`); `routes.json` and
  the single-value `get` are the only machine contracts we depend on.
- **Daemonless.** qwok has no long-running process. `run` detaches a process into
  its own session/process-group and returns. No supervisor, no auto-restart
  (frameworks hot-reload themselves; a supervisor would mask real crashes).
  The one extension (decided 2026-12-03): `qwok enable <name>` installs a LaunchAgent
  so **launchd**, the OS's own supervisor, restarts that app after a reboot or crash.
  It is opt-in per app and qwok still runs nothing itself. Do not add a supervisor
  to qwok; if an app needs one, it goes through `internal/launchd`.
- **Status is derived, never stored.** Persist only identity/intent + a PID
  *hint*. "Is it running?" is always answered live via `kill -0` + the route
  table. No `status:` field is ever written to disk.
- **Single static Go binary.** Keep dependencies minimal.

## Layout

- `cmd/qwok` — CLI entry + subcommand dispatch.
- `internal/registry` — global registry (`~/.config/qwok/registry.toml`, `name → path`).
- `internal/convention` — per-project `.qwok.toml` (`name`, `cmd`, optional `app_port`, `env`).
- `internal/portless` — locate state dir, parse `routes.json`, build URL, report liveness.
- `internal/process` — detached launch, signal the process group, PID-hint I/O, liveness.
- `internal/launchd` — plist rendering and `launchctl` calls for `enable`/`disable`; status of an enabled app comes from `launchctl print`.
- `internal/state` — XDG runtime paths (logs, pid hints) under `~/.local/state/qwok`.
- `internal/app` — orchestration composing the above per command.

## Commands

`add` · `run` · `list`/`ls` · `stop` (SIGTERM group) · `kill` (SIGKILL group) ·
`restart` · `logs [-f]` · `open` · `rm [--keep-file]` · `enable` · `disable`
(`list -l` adds a MANAGED column; the default `list` columns are a stable contract).

`run` with no name infers the app from the nearest `.qwok.toml` (walks up from
cwd, self-registers if needed).

Apps have a `type` (`.qwok.toml`, default `web`): `web` wraps the command in
portless (free port + proxy + `.localhost` URL) and `run` ensures the proxy is up
first — starting it in the foreground so portless can sudo-prompt once, since the
detached launch has no TTY for that prompt. `app` (`qwok add --app`) is for
desktop/non-web projects: the command runs directly, no portless, no URL unless
`.qwok.toml` names one (`url`, http/https only, app-type only), `app_port` ignored. The whole process/registry/lifecycle core is type-agnostic;
only the portless wrap, URL, and proxy-ensure are gated on `type == web`.

## Conventions

- Every file starts with a file-level comment block (what it does, where it fits,
  what it depends on, non-obvious constraints). Comment the *why*, not the *what*.
- Commit messages explain *why*. No Claude/Anthropic attribution anywhere.
- Work on `master` directly.
