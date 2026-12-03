# qwok

Run your local projects by name. A tiny, daemonless CLI that registers your
projects and starts/stops them in the background. Web apps are wrapped in
[portless](https://github.com/portless/portless) so each gets a named
`*.localhost` URL instead of a port you have to remember; desktop / non-web
projects (Swift, Flutter, Electron…) run directly with `--app`.

Think `pm2`, but for everything you spin up all week.

```console
$ qwok add myapp --cmd "npm run dev"
registered "myapp" -> /Users/you/Code/myapp

$ qwok run myapp
started "myapp" -> http://myapp.localhost

$ qwok list
NAME    STATUS   URL                     PORT
myapp   running  http://myapp.localhost  4317
api     stopped  http://api.localhost

$ qwok stop myapp
stopped "myapp"
```

## Why

AI coding agents turned "3–4 new projects a month" into "5–6 a week." You can't
hold that many in your head, and the friction was never *running* an app — it
was the ceremony around it: open a terminal, `cd` to the right place, recall the
stack, find the dev command, remember the port, open the browser.

qwok makes that one named command. It keeps a registry of what exists and how
each app runs, and lets portless handle ports, the proxy, and `.localhost` URLs.

## Install

```sh
brew install ekinertac/tap/qwok
```

Builds from source (Go), so there's no notarization step.

qwok needs **portless** at runtime:

```sh
npm install -g portless     # or: brew install portless
```

You don't need to start the proxy yourself — `qwok run` starts it for you if it's
down (portless binds a privileged port, so the first run after a reboot may ask
for your password once). To pick http vs https, start it once in the mode you
want and qwok will reuse it:

```sh
sudo portless proxy start              # https on :443 (default)
sudo portless proxy start --no-tls     # http on :80
```

## Usage

```sh
qwok add <name> --cmd "<command>" [--app] [--cwd <dir>] [--app-port N] [--env K=V ...]
qwok run [<name>] [--force]     # no name: infer from the .qwok.toml in the current dir
qwok list                       # alias: ls
qwok stop <name>                # graceful SIGTERM
qwok kill <name>                # forceful SIGKILL
qwok restart <name>
qwok logs <name> [-f]
qwok open <name>                # open the app's URL in your browser
qwok rm <name> [--keep-file]
qwok enable <name>              # launchd keeps it running; see "Surviving a reboot" below
qwok disable <name>
```

`qwok list -l` adds a `MANAGED` column (`launchd` for enabled apps). The default columns do not change.

`qwok list --json` prints a JSON array for other programs, one object per app: `name`, `path`, `type` (`web` or
`app`), `running` (bool), `url` (empty when there is none), `port` (0 when unknown) and `managed` (bool, launchd).
Fields are only ever added, never renamed or removed.

`add` writes a `.qwok.toml` in the project and an entry in the global registry:

```toml
# .qwok.toml — how this project runs (read by `qwok run`).
name = "myapp"
cmd  = "npm run dev"
# app_port = 3000   # optional: pin a fixed port (default: portless auto-assigns)

# [env]
# DEBUG = "1"
```

### Desktop / non-web apps

Projects without a port — a Swift binary, a Flutter desktop target, an Electron
build — register with `--app`:

```sh
qwok add my-mac-app --cmd "swift run" --app
qwok add my-flutter --cmd "flutter run -d macos" --app
```

`--app` skips portless entirely: the command runs directly, there's no `.localhost`
URL, and `qwok list` shows it as `type=app`. Everything else — background launch,
`list`/`logs`/`stop`/`kill`/`restart`, status — works the same. It's for
*launch-and-leave-running* programs (servers, GUI apps, watchers); interactive
terminal programs that need a foreground TTY aren't a fit.

If the app is a server with its own address (launchd, Docker, another host), add a
`url` line to its `.qwok.toml`. `qwok list` then shows it and `qwok open` opens it:

```toml
type = "app"
url  = "https://my-server.example:8443"
```

### Surviving a reboot: `qwok enable`

A plain `qwok run` is detached and gone after a reboot or a crash; qwok does not restart anything. For an app
that must stay up, `qwok enable <name>` writes a LaunchAgent (`~/Library/LaunchAgents/dev.qwok.<name>.plist`)
and loads it, so launchd starts the app at login and restarts it after a crash (at most once every 30 s).
qwok still runs no process of its own: launchd is the supervisor, and only for apps you enable.

```sh
qwok enable myapp      # write the job and load it; run again after changing cmd, env or PATH
qwok stop myapp        # unload it (a KeepAlive job cannot be stopped any other way); `qwok run` loads it again
qwok disable myapp     # unload and delete the job
```

Everything else keeps working on an enabled app: `run`, `stop`, `restart`, `kill`, `logs`, `list` (status comes
from `launchctl print`, never from a file) and `rm` (which also removes the job).

Limits to know:

- **A web app needs `app_port`** in `.qwok.toml`. An enabled app runs outside portless, because portless's proxy
  needs `sudo` to start and a launchd job cannot type a password. It is reached on `http://127.0.0.1:<app_port>`,
  not on a `.localhost` name, and `PORT` is set for it.
- **At login, not at boot.** A user LaunchAgent loads when you log in. Tailscale or other services may not be
  up yet; an app that exits because of that is started again 30 s later.
- **PATH is captured at enable time**, and the command is resolved to an absolute path, because launchd has no
  shell and a minimal `PATH`.
- `enable` stops a copy that `qwok run` started, so the two do not fight for the port.
- The log is appended to, not truncated at each start (`qwok logs` reads the same file).

### A note on ports (web apps)

portless assigns each app a free port and routes its `.localhost` URL to it.
Frameworks that read `PORT` (Next, Express, Nuxt…) or that portless knows about
(Vite, Astro, Angular, Expo…) work with no extra config. For a bare command that
ignores `PORT`, either pin one with `--app-port` or reference `$PORT` yourself:

```sh
qwok add docs --cmd "sh -c 'python3 -m http.server \$PORT'"
```

## How it works

qwok is a thin registry + lifecycle layer; portless does the hard part.

- **Daemonless.** `run` detaches the dev server into its own process group and
  exits. Nothing of qwok's stays resident.
- **No stored status.** "Is it running?" is always derived live from the OS
  (`kill -0`) plus portless's route table — never written to a file that could
  go stale. `stop` SIGTERMs the group (portless deregisters the route); `kill`
  SIGKILLs it.
- **Wraps portless, doesn't reinvent it.** Launches via `portless <name> <cmd>`,
  reads live status from `~/.portless/routes.json`, and gets each URL from
  `portless get <name>` so the scheme/port match however you started the proxy.

Two config layers: a global registry at `~/.config/qwok/registry.toml` (just
`name → path`), and the per-project `.qwok.toml` (how that one app runs).

## License

MIT
