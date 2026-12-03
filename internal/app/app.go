// Package app is the orchestration layer: it composes registry + convention +
// portless + process + state into the operations the CLI exposes. Each exported
// function is one user command (internal/cmd dispatches to these), keeping the
// CLI thin and the policy testable here.
//
// The whole package embodies the daemonless, derive-don't-store design: it reads
// intent from the registry, reads "how to run" from the project's .qwok.toml,
// launches through portless detached, and answers "is it running?" live from the
// OS + portless route store. See docs/superpowers/specs/2026-06-26-qwok-design.md.
package app

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"

	"github.com/ekinertac/qwok/internal/convention"
	"github.com/ekinertac/qwok/internal/launchd"
	"github.com/ekinertac/qwok/internal/portless"
	"github.com/ekinertac/qwok/internal/process"
	"github.com/ekinertac/qwok/internal/registry"
	"github.com/ekinertac/qwok/internal/state"
)

// Status is a derived snapshot for `list` — never persisted, always computed.
//
// The json tags are the contract of `qwok list --json` (other tools read it): add fields, never rename or remove.
type Status struct {
	Name    string `json:"name"`
	Path    string `json:"path"`
	Type    string `json:"type"`    // "web" or "app"
	Running bool   `json:"running"`
	URL     string `json:"url"`     // from portless for web, from .qwok.toml for app (may be empty)
	Port    int    `json:"port"`    // from portless route store, 0 if unknown/not routed
	Managed bool   `json:"managed"` // supervised by launchd (`qwok enable`); status then comes from launchctl
}

// AddOptions carries the explicit registration inputs (no auto-detection).
type AddOptions struct {
	Name    string
	Cwd     string
	Cmd     string
	Type    string // "web" (default) or "app"
	AppPort int
	Env     map[string]string
	Force   bool
}

// Add registers an app: writes its .qwok.toml and a registry entry pointing at
// the project directory. Explicit by design — qwok never guesses the command.
func Add(o AddOptions) error {
	abs, err := filepath.Abs(o.Cwd)
	if err != nil {
		return err
	}
	if fi, err := os.Stat(abs); err != nil || !fi.IsDir() {
		return fmt.Errorf("not a directory: %s", abs)
	}
	reg, err := registry.Load()
	if err != nil {
		return err
	}
	if _, exists := reg.Get(o.Name); exists && !o.Force {
		return fmt.Errorf("app %q already registered (use --force to overwrite)", o.Name)
	}
	if err := convention.Save(abs, &convention.Convention{
		Name: o.Name, Cmd: o.Cmd, Type: o.Type, AppPort: o.AppPort, Env: o.Env,
	}); err != nil {
		return err
	}
	reg.Set(o.Name, registry.Entry{Path: abs})
	return registry.Save(reg)
}

// resolve looks up an app and loads its convention file in one step.
func resolve(name string) (registry.Entry, *convention.Convention, error) {
	reg, err := registry.Load()
	if err != nil {
		return registry.Entry{}, nil, err
	}
	entry, ok := reg.Get(name)
	if !ok {
		return registry.Entry{}, nil, fmt.Errorf("unknown app %q (try: qwok add %s ...)", name, name)
	}
	conv, err := convention.Load(entry.Path)
	if err != nil {
		return registry.Entry{}, nil, err
	}
	return entry, conv, nil
}

// Running reports whether the app is alive: asked of launchd for an enabled app,
// otherwise whether the hint PID is currently alive.
func Running(name string) bool {
	if launchd.Enabled(name) {
		return launchd.StatusOf(name).Running
	}
	return legacyRunning(name)
}

// legacyRunning is the detached-launch check (`qwok run` without `enable`).
func legacyRunning(name string) bool {
	return process.IsAlive(process.ReadPID(state.PIDPath(name)))
}

// LocalName resolves the app name for an argument-less command (e.g. `qwok run`
// with no name) by finding the nearest .qwok.toml from the current directory. If
// that project isn't registered yet (e.g. the .qwok.toml was committed and
// cloned elsewhere), it self-registers from the file's location so `qwok run`
// just works wherever the project lives.
func LocalName() (string, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	dir, conv, err := convention.Find(cwd)
	if err != nil {
		return "", fmt.Errorf("not in a qwok project (no .qwok.toml here or above) — run 'qwok add' or name an app: 'qwok run <name>'")
	}
	reg, err := registry.Load()
	if err != nil {
		return "", err
	}
	if _, ok := reg.Get(conv.Name); !ok {
		reg.Set(conv.Name, registry.Entry{Path: dir})
		if err := registry.Save(reg); err != nil {
			return "", err
		}
	}
	return conv.Name, nil
}

// Run launches the app detached through portless. Refuses a double-start unless
// force is set (in which case it stops the old one first).
func Run(name string, force bool) (string, error) {
	entry, conv, err := resolve(name)
	if err != nil {
		return "", err
	}
	isApp := conv.Type == convention.TypeApp
	if launchd.Enabled(name) {
		return runManaged(name, conv, force)
	}
	if Running(name) {
		if !force {
			if isApp {
				return "", fmt.Errorf("app %q is already running", name)
			}
			return "", fmt.Errorf("app %q is already running at %s", name, portless.URL(name, entry.Path))
		}
		if err := Stop(name); err != nil {
			return "", err
		}
	}

	cmdTokens, err := splitCommand(conv.Cmd)
	if err != nil {
		return "", fmt.Errorf("invalid cmd in %s: %w", convention.Path(entry.Path), err)
	}

	// The argv we launch detached differs by type: app-type runs the command
	// directly (no portless, no URL); web-type wraps it in portless after ensuring
	// the proxy is up.
	var argv []string
	if isApp {
		argv = cmdTokens
	} else {
		if _, err := exec.LookPath("portless"); err != nil {
			return "", fmt.Errorf("portless not found on PATH — install it: npm i -g portless (or brew install portless)")
		}
		// Ensure the proxy is up before detaching. portless can auto-start it, but
		// only with a TTY for the sudo prompt — which the detached launch lacks. So
		// we start it here in the foreground (prompting once per boot), then launch.
		if !portless.ProxyRunning() {
			fmt.Fprintln(os.Stderr, "portless proxy isn't running — starting it (may ask for your password)…")
			if err := portless.StartProxy(); err != nil {
				return "", fmt.Errorf("starting portless proxy: %w", err)
			}
		}
		argv = []string{"portless", name} // portless <name> [--app-port N] <cmd...>
		if conv.AppPort > 0 {
			argv = append(argv, "--app-port", strconv.Itoa(conv.AppPort))
		}
		argv = append(argv, cmdTokens...)
	}

	pid, err := process.Launch(entry.Path, argv, conv.Env, state.LogPath(name))
	if err != nil {
		return "", err
	}
	if err := process.WritePID(state.PIDPath(name), pid); err != nil {
		return "", err
	}
	if isApp {
		return conv.URL, nil // empty for desktop apps
	}
	return portless.URL(name, entry.Path), nil
}

// List returns a derived status snapshot for every registered app.
func List() ([]Status, error) {
	reg, err := registry.Load()
	if err != nil {
		return nil, err
	}
	var out []Status
	for _, name := range reg.Names() {
		path := reg.Apps[name].Path
		s := Status{Name: name, Path: path, Type: convention.TypeWeb}
		s.Managed = launchd.Enabled(name)
		s.Running = Running(name)
		// app-type apps have no portless route; their URL is the one they name, if any.
		if conv, err := convention.Load(path); err == nil && conv.Type == convention.TypeApp {
			s.Type = convention.TypeApp
			s.URL = conv.URL
		} else if s.Managed {
			// An enabled web app runs on its pinned port, outside portless: no route to read.
			if conv != nil && conv.AppPort > 0 {
				s.URL = managedURL(conv.AppPort)
				if s.Running {
					s.Port = conv.AppPort
				}
			}
		} else {
			s.URL = portless.URL(name, path)
			if s.Running {
				if r, ok := portless.RouteFor(name); ok {
					s.Port = r.Port
				}
			}
		}
		out = append(out, s)
	}
	return out, nil
}

// Stop sends SIGTERM to the app's process group so portless can deregister its
// route and the dev server can exit cleanly.
//
// For an enabled app this is `launchctl bootout`: unloading is the only way to
// stop a KeepAlive job (a plain stop would just be restarted). It stays stopped
// until `qwok run` or the next login.
func Stop(name string) error {
	if launchd.Enabled(name) {
		return stopManaged(name)
	}
	return signal(name, syscall.SIGTERM)
}

// Kill sends SIGKILL to the process group for a wedged process. portless's
// dead-PID filter reclaims the route on its next read. An enabled app gets the
// signal from launchd first, then is unloaded so it is not restarted.
func Kill(name string) error {
	if launchd.Enabled(name) {
		if !launchd.StatusOf(name).Running {
			return fmt.Errorf("app %q is not running", name)
		}
		_ = launchd.Signal(name, "SIGKILL")
		return launchd.Bootout(name)
	}
	return signal(name, syscall.SIGKILL)
}

func signal(name string, sig syscall.Signal) error {
	pid := process.ReadPID(state.PIDPath(name))
	if !process.IsAlive(pid) {
		process.RemovePID(state.PIDPath(name))
		return fmt.Errorf("app %q is not running", name)
	}
	if err := process.SignalGroup(pid, sig); err != nil {
		return err
	}
	process.RemovePID(state.PIDPath(name))
	return nil
}

// Restart stops (if running) then runs.
func Restart(name string) (string, error) {
	if launchd.Enabled(name) {
		_, conv, err := resolve(name)
		if err != nil {
			return "", err
		}
		return runManaged(name, conv, true)
	}
	if Running(name) {
		if err := Stop(name); err != nil {
			return "", err
		}
	}
	return Run(name, false)
}

// LogPath exposes the log file location for the `logs` command.
func LogPath(name string) (string, error) {
	if _, _, err := resolve(name); err != nil {
		return "", err
	}
	return state.LogPath(name), nil
}

// URL exposes the canonical URL for the `open` command. App-type projects have
// one only if their .qwok.toml names it, so this reports that rather than
// inventing one.
func URL(name string) (string, error) {
	entry, conv, err := resolve(name)
	if err != nil {
		return "", err
	}
	if conv.Type == convention.TypeApp {
		if conv.URL != "" {
			return conv.URL, nil
		}
		return "", fmt.Errorf("%q is a desktop app (type=app) — it has no URL to open", name)
	}
	if launchd.Enabled(name) && conv.AppPort > 0 {
		return managedURL(conv.AppPort), nil
	}
	return portless.URL(name, entry.Path), nil
}

// Remove stops the app if running, drops its registry entry, and (unless
// keepFile) deletes the project's .qwok.toml.
func Remove(name string, keepFile bool) error {
	reg, err := registry.Load()
	if err != nil {
		return err
	}
	entry, ok := reg.Get(name)
	if !ok {
		return fmt.Errorf("unknown app %q", name)
	}
	if launchd.Enabled(name) {
		_ = Disable(name) // a removed app must not come back at the next login
	} else if Running(name) {
		_ = Stop(name)
	}
	if !keepFile {
		_ = os.Remove(convention.Path(entry.Path))
	}
	process.RemovePID(state.PIDPath(name))
	reg.Remove(name)
	return registry.Save(reg)
}
