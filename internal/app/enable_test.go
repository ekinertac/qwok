package app

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/ekinertac/qwok/internal/convention"
	"github.com/ekinertac/qwok/internal/launchd"
	"github.com/ekinertac/qwok/internal/process"
	"github.com/ekinertac/qwok/internal/state"
)

// fakeLaunchd stands in for launchctl: bootstrap loads and starts a job, bootout unloads it, print reports it.
type fakeLaunchd struct {
	loaded, running bool
	calls           []string
}

func (f *fakeLaunchd) run(args ...string) (string, error) {
	f.calls = append(f.calls, strings.Join(args, " "))
	switch args[0] {
	case "bootstrap":
		f.loaded, f.running = true, true
	case "bootout":
		f.loaded, f.running = false, false
	case "print":
		if !f.loaded {
			return "Could not find service", os.ErrNotExist
		}
		if f.running {
			return "state = running\npid = 4242", nil
		}
		return "state = not running", nil
	}
	return "", nil
}

func (f *fakeLaunchd) called(prefix string) bool {
	for _, c := range f.calls {
		if strings.HasPrefix(c, prefix) {
			return true
		}
	}
	return false
}

// enableSetup isolates qwok's and launchd's on-disk locations and registers a web app with a pinned port.
func enableSetup(t *testing.T, port int) (*fakeLaunchd, string) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	f := &fakeLaunchd{}
	old := launchd.Run
	launchd.Run = f.run
	t.Cleanup(func() { launchd.Run = old })
	proj := t.TempDir()
	if err := Add(AddOptions{Name: "web1", Cwd: proj, Cmd: "sleep 30", AppPort: port, Env: map[string]string{"DEBUG": "1"}}); err != nil {
		t.Fatal(err)
	}
	return f, proj
}

func TestEnableWritesAJobWithAbsolutePathPortAndEnvAndLoadsIt(t *testing.T) {
	f, proj := enableSetup(t, 8123)
	if err := Enable("web1"); err != nil {
		t.Fatalf("Enable: %v", err)
	}
	data, err := os.ReadFile(launchd.PlistPath("web1"))
	if err != nil {
		t.Fatalf("no plist written: %v", err)
	}
	p := string(data)
	for _, want := range []string{"<string>dev.qwok.web1</string>", "<key>PORT</key>\n\t\t<string>8123</string>", "<key>DEBUG</key>", "<string>" + proj + "</string>", state.LogPath("web1")} {
		if !strings.Contains(p, want) {
			t.Errorf("plist lacks %q:\n%s", want, p)
		}
	}
	if !strings.Contains(p, "/sleep</string>") {
		t.Errorf("the command was not resolved to an absolute path:\n%s", p)
	}
	if !f.called("bootstrap gui/") {
		t.Errorf("job was not loaded: %v", f.calls)
	}
}

func TestEnableRefusesAWebAppWithoutAPortAndWritesNothing(t *testing.T) {
	_, _ = enableSetup(t, 0)
	err := Enable("web1")
	if err == nil || !strings.Contains(err.Error(), "app_port") {
		t.Fatalf("want an app_port error, got %v", err)
	}
	if launchd.Enabled("web1") {
		t.Error("a plist was written for an app that cannot run")
	}
}

func TestEnableAnAppTypeNeedsNoPort(t *testing.T) {
	_, _ = enableSetup(t, 0)
	proj := t.TempDir()
	if err := Add(AddOptions{Name: "tool", Cwd: proj, Cmd: "sleep 30", Type: convention.TypeApp}); err != nil {
		t.Fatal(err)
	}
	if err := Enable("tool"); err != nil {
		t.Fatalf("Enable app-type: %v", err)
	}
	data, _ := os.ReadFile(launchd.PlistPath("tool"))
	if strings.Contains(string(data), "<key>PORT</key>") {
		t.Error("an app-type job must not get a PORT")
	}
}

func TestStatusAndListComeFromLaunchd(t *testing.T) {
	f, _ := enableSetup(t, 8123)
	if err := Enable("web1"); err != nil {
		t.Fatal(err)
	}
	rows, err := List()
	if err != nil || len(rows) != 1 {
		t.Fatalf("List = %+v, %v", rows, err)
	}
	if r := rows[0]; !r.Managed || !r.Running || r.URL != "http://127.0.0.1:8123" || r.Port != 8123 {
		t.Errorf("row = %+v", r)
	}
	f.running = false // launchd says the process is gone
	if Running("web1") {
		t.Error("Running must follow launchd, not a PID file")
	}
	if rows, _ = List(); rows[0].Running || rows[0].Port != 0 {
		t.Errorf("stopped row = %+v", rows[0])
	}
}

// `qwok list --json` is read by other programs (the mini index page): its keys are a contract.
func TestStatusJSONKeysAreStable(t *testing.T) {
	b, err := json.Marshal(Status{Name: "a", Path: "/p", Type: "web", Running: true, URL: "http://x", Port: 8, Managed: true})
	if err != nil {
		t.Fatal(err)
	}
	want := `{"name":"a","path":"/p","type":"web","running":true,"url":"http://x","port":8,"managed":true}`
	if string(b) != want {
		t.Fatalf("json = %s\nwant   %s", b, want)
	}
}

func TestRunStopRestartKillOnAnEnabledApp(t *testing.T) {
	f, _ := enableSetup(t, 8123)
	if err := Enable("web1"); err != nil {
		t.Fatal(err)
	}
	if _, err := Run("web1", false); err == nil {
		t.Error("run on a running app must refuse without --force")
	}
	if err := Stop("web1"); err != nil || f.loaded {
		t.Fatalf("Stop: %v, still loaded %v (stop must unload, a KeepAlive job would come back)", err, f.loaded)
	}
	if err := Stop("web1"); err == nil {
		t.Error("stopping a stopped app must say so")
	}
	if _, err := Run("web1", false); err != nil || !f.loaded {
		t.Fatalf("Run: %v, loaded %v", err, f.loaded)
	}
	if _, err := Restart("web1"); err != nil || !f.called("kickstart -k gui/") {
		t.Fatalf("Restart: %v, calls %v", err, f.calls)
	}
	if err := Kill("web1"); err != nil || !f.called("kill SIGKILL gui/") || f.loaded {
		t.Fatalf("Kill: %v, calls %v, loaded %v", err, f.calls, f.loaded)
	}
}

func TestDisableAndRemoveUnloadAndDeleteTheJob(t *testing.T) {
	f, _ := enableSetup(t, 8123)
	if err := Enable("web1"); err != nil {
		t.Fatal(err)
	}
	if err := Disable("web1"); err != nil || launchd.Enabled("web1") || f.loaded {
		t.Fatalf("Disable: %v, enabled %v, loaded %v", err, launchd.Enabled("web1"), f.loaded)
	}
	if err := Disable("web1"); err == nil {
		t.Error("disabling an app that is not enabled must say so")
	}
	if err := Enable("web1"); err != nil {
		t.Fatal(err)
	}
	if err := Remove("web1", true); err != nil || launchd.Enabled("web1") || f.loaded {
		t.Fatalf("Remove: %v, enabled %v, loaded %v (a removed app must not return at next login)", err, launchd.Enabled("web1"), f.loaded)
	}
}

func TestEnableStopsACopyStartedByQwokRun(t *testing.T) {
	_, _ = enableSetup(t, 8123)
	pid, err := process.Launch(t.TempDir(), []string{"/bin/sleep", "30"}, nil, filepath.Join(t.TempDir(), "x.log"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = process.SignalGroup(pid, 9) })
	if err := process.WritePID(state.PIDPath("web1"), pid); err != nil {
		t.Fatal(err)
	}
	if err := Enable("web1"); err != nil {
		t.Fatal(err)
	}
	// A stopped child of this test process stays a zombie (nobody waits for it here; in real use qwok has exited
	// and launchd reaps it), and kill -0 still succeeds on a zombie. So ask ps: gone, or state Z, means stopped.
	stopped := func() bool {
		out, _ := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
		s := strings.TrimSpace(string(out))
		return s == "" || strings.HasPrefix(s, "Z")
	}
	if !waitFor(stopped) {
		t.Fatal("the detached copy still holds the port: the job would crash-loop")
	}
}
