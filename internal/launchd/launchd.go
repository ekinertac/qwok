// Package launchd is qwok's bridge to macOS launchd for apps that must survive a
// reboot or a crash: it renders a LaunchAgent plist from an app's definition and
// drives it with `launchctl`.
//
// Where it fits: qwok itself stays daemonless (see AGENTS.md: no supervisor of
// our own). `qwok enable <name>` hands the supervising to launchd, the one
// supervisor the OS already runs, per app and only when asked. internal/app calls
// this package; everything else in qwok is unaware of it.
//
// What is derived, what is stored: the only thing written is the plist (intent:
// "this app is supervised"). Whether it runs is always asked of launchd
// (`launchctl print`), never recorded, same rule as the rest of qwok.
//
// Non-obvious constraints:
//   - A user LaunchAgent in ~/Library/LaunchAgents loads at LOGIN, not at boot.
//   - `launchctl stop` on a KeepAlive job just restarts it, so qwok's `stop` is
//     `bootout` (unload) and `run` is `bootstrap` (load).
//   - launchd has no shell and a minimal PATH, so internal/app passes an absolute
//     executable path and the PATH captured at `enable` time.
//   - Run is a variable so tests can fake launchctl without touching the real one.
package launchd

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Prefix namespaces qwok's jobs, so they never clash with a hand-written plist.
const Prefix = "dev.qwok."

// Run executes `launchctl <args>` and returns its combined output. Tests replace it.
var Run = func(args ...string) (string, error) {
	out, err := exec.Command("launchctl", args...).CombinedOutput()
	return string(out), err
}

// Label is the launchd label of an app's job.
func Label(name string) string { return Prefix + name }

// PlistPath is where the app's LaunchAgent plist lives.
func PlistPath(name string) string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "Library", "LaunchAgents", Label(name)+".plist")
}

func domain() string {
	return "gui/" + strconv.Itoa(os.Getuid())
}

func target(name string) string {
	return domain() + "/" + Label(name)
}

// Enabled reports whether qwok has installed a job for the app. It looks at the
// plist, not at launchd: a stopped (booted out) job is still "enabled".
func Enabled(name string) bool {
	_, err := os.Stat(PlistPath(name))
	return err == nil
}

// Spec is everything a job needs. Argv[0] must be an absolute path.
type Spec struct {
	Name    string
	Argv    []string
	Dir     string
	Env     map[string]string
	LogPath string
}

func esc(s string) string {
	var b bytes.Buffer
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

// Plist renders the LaunchAgent XML: start at load, restart on exit (throttled to
// one try per 30 s, so a crash loop or a not-yet-up Tailscale does not spin), and
// stdout+stderr into the same log file `qwok logs` reads.
func Plist(s Spec) string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<!-- Written by `)
	b.WriteString("`qwok enable " + esc(s.Name) + "`")
	b.WriteString(`. Remove with: qwok disable ` + esc(s.Name) + ` -->
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>` + esc(Label(s.Name)) + `</string>
	<key>ProgramArguments</key>
	<array>
`)
	for _, a := range s.Argv {
		b.WriteString("\t\t<string>" + esc(a) + "</string>\n")
	}
	b.WriteString("\t</array>\n\t<key>WorkingDirectory</key>\n\t<string>" + esc(s.Dir) + "</string>\n")
	if len(s.Env) > 0 {
		b.WriteString("\t<key>EnvironmentVariables</key>\n\t<dict>\n")
		keys := make([]string, 0, len(s.Env))
		for k := range s.Env {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			b.WriteString("\t\t<key>" + esc(k) + "</key>\n\t\t<string>" + esc(s.Env[k]) + "</string>\n")
		}
		b.WriteString("\t</dict>\n")
	}
	b.WriteString(`	<key>RunAtLoad</key>
	<true/>
	<key>KeepAlive</key>
	<true/>
	<key>ThrottleInterval</key>
	<integer>30</integer>
	<key>StandardOutPath</key>
	<string>` + esc(s.LogPath) + `</string>
	<key>StandardErrorPath</key>
	<string>` + esc(s.LogPath) + `</string>
</dict>
</plist>
`)
	return b.String()
}

// Write installs the plist (and the log directory it points at).
func Write(s Spec) error {
	p := PlistPath(s.Name)
	for _, d := range []string{filepath.Dir(p), filepath.Dir(s.LogPath)} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return err
		}
	}
	return os.WriteFile(p, []byte(Plist(s)), 0o644)
}

// RemovePlist deletes the plist. A missing file is fine.
func RemovePlist(name string) error {
	if err := os.Remove(PlistPath(name)); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// Status is launchd's answer for one job.
type Status struct {
	Loaded  bool // launchd knows the job (bootstrapped)
	Running bool // it has a live process right now
	PID     int
}

var (
	stateRe = regexp.MustCompile(`(?m)^\s*state = (\S+)`)
	pidRe   = regexp.MustCompile(`(?m)^\s*pid = (\d+)`)
)

// ParsePrint reads the output of `launchctl print <target>` for a loaded job.
func ParsePrint(out string) Status {
	st := Status{Loaded: true}
	if m := stateRe.FindStringSubmatch(out); m != nil {
		st.Running = m[1] == "running"
	}
	if m := pidRe.FindStringSubmatch(out); m != nil {
		st.PID, _ = strconv.Atoi(m[1])
		st.Running = st.Running && st.PID > 0
	}
	return st
}

// StatusOf asks launchd. A job launchd does not know is {Loaded: false}.
func StatusOf(name string) Status {
	out, err := Run("print", target(name))
	if err != nil {
		return Status{}
	}
	return ParsePrint(out)
}

// Bootstrap loads the job; launchd then starts it (RunAtLoad).
func Bootstrap(name string) error {
	if out, err := Run("bootstrap", domain(), PlistPath(name)); err != nil {
		return fmt.Errorf("launchctl bootstrap: %s", strings.TrimSpace(out))
	}
	return nil
}

// Bootout unloads the job and stops its process. Not loaded is not an error here;
// callers that care check StatusOf first.
func Bootout(name string) error {
	if !StatusOf(name).Loaded {
		return nil
	}
	if out, err := Run("bootout", target(name)); err != nil {
		return fmt.Errorf("launchctl bootout: %s", strings.TrimSpace(out))
	}
	return nil
}

// Kickstart starts a loaded job, or with restart true kills and restarts it.
func Kickstart(name string, restart bool) error {
	args := []string{"kickstart"}
	if restart {
		args = append(args, "-k")
	}
	if out, err := Run(append(args, target(name))...); err != nil {
		return fmt.Errorf("launchctl kickstart: %s", strings.TrimSpace(out))
	}
	return nil
}

// Signal sends a signal (e.g. "SIGKILL") to the job's process.
func Signal(name, sig string) error {
	if out, err := Run("kill", sig, target(name)); err != nil {
		return fmt.Errorf("launchctl kill: %s", strings.TrimSpace(out))
	}
	return nil
}
