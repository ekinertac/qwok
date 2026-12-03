// enable.go: `qwok enable` / `qwok disable` and the launchd-backed versions of run and stop.
//
// Why it exists: a detached `qwok run` dies with a reboot and is not restarted after a crash (qwok is
// daemonless on purpose). For an app that must stay up, `enable` installs a LaunchAgent (internal/launchd)
// so launchd, not qwok, supervises it. qwok keeps no process of its own. An enabled app is still a normal
// qwok app: run, stop, restart, kill, logs, list and rm all work and ask launchd for the truth.
//
// Constraints:
//   - A web app must pin `app_port` in .qwok.toml. Without portless the app has no other way to learn its port,
//     and portless cannot be used here: its proxy needs sudo to start, and a launchd job cannot type a password.
//     So an enabled web app is reached on http://127.0.0.1:<app_port>, not on a .localhost name.
//   - launchd has no shell and a minimal PATH: the executable is resolved to an absolute path and PATH is
//     captured at enable time. Re-run `qwok enable` after changing the command or PATH.
//   - The command is split like `qwok run` splits it (no shell operators, see shlex.go).
//
// Read with internal/launchd (the launchctl side) and app.go (Running/Stop/Kill/Restart dispatch here).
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
	"github.com/ekinertac/qwok/internal/process"
	"github.com/ekinertac/qwok/internal/state"
)

func managedURL(port int) string { return "http://127.0.0.1:" + strconv.Itoa(port) }

// Enable installs and loads the app's LaunchAgent. Calling it again rewrites the plist and reloads the job,
// which is how a changed command, env or PATH takes effect.
func Enable(name string) error {
	entry, conv, err := resolve(name)
	if err != nil {
		return err
	}
	if conv.Type == convention.TypeWeb && conv.AppPort <= 0 {
		return fmt.Errorf("web app %q has no app_port: add `app_port = N` to %s (an enabled app runs outside portless, so it needs a fixed port)",
			name, convention.Path(entry.Path))
	}
	tokens, err := splitCommand(conv.Cmd)
	if err != nil {
		return fmt.Errorf("invalid cmd in %s: %w", convention.Path(entry.Path), err)
	}
	exe, err := exec.LookPath(tokens[0])
	if err != nil {
		return fmt.Errorf("command %q not found on PATH: %w", tokens[0], err)
	}
	if exe, err = filepath.Abs(exe); err != nil {
		return err
	}
	env := map[string]string{"PATH": os.Getenv("PATH")}
	for k, v := range conv.Env {
		env[k] = v
	}
	if conv.Type == convention.TypeWeb {
		env["PORT"] = strconv.Itoa(conv.AppPort)
	}
	// Free the port first: a copy started by `qwok run` would make the job crash-loop on "address in use".
	if legacyRunning(name) {
		if err := signal(name, syscall.SIGTERM); err != nil {
			return err
		}
	}
	if err := launchd.Write(launchd.Spec{
		Name: name, Argv: append([]string{exe}, tokens[1:]...), Dir: entry.Path, Env: env, LogPath: state.LogPath(name),
	}); err != nil {
		return err
	}
	if err := launchd.Bootout(name); err != nil { // reload: an old definition may be loaded
		return err
	}
	return launchd.Bootstrap(name)
}

// Disable unloads the job and deletes its plist. The app is left registered and stopped.
func Disable(name string) error {
	if !launchd.Enabled(name) {
		return fmt.Errorf("app %q is not enabled", name)
	}
	if err := launchd.Bootout(name); err != nil {
		return err
	}
	process.RemovePID(state.PIDPath(name))
	return launchd.RemovePlist(name)
}

// runManaged starts (or with force restarts) an enabled app and returns its URL.
func runManaged(name string, conv *convention.Convention, force bool) (string, error) {
	st := launchd.StatusOf(name)
	switch {
	case st.Running && !force:
		return "", fmt.Errorf("app %q is already running", name)
	case st.Loaded:
		if err := launchd.Kickstart(name, st.Running); err != nil {
			return "", err
		}
	default:
		if err := launchd.Bootstrap(name); err != nil {
			return "", err
		}
	}
	if conv.Type == convention.TypeApp {
		return conv.URL, nil
	}
	return managedURL(conv.AppPort), nil
}

// stopManaged unloads the job, which also stops its process.
func stopManaged(name string) error {
	if !launchd.StatusOf(name).Loaded {
		return fmt.Errorf("app %q is not running", name)
	}
	return launchd.Bootout(name)
}
