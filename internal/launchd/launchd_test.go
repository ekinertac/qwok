package launchd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fake records the launchctl calls and answers `print` from a canned reply.
type fake struct {
	calls      []string
	printOut   string
	printFails bool
}

func (f *fake) run(args ...string) (string, error) {
	f.calls = append(f.calls, strings.Join(args, " "))
	if args[0] == "print" {
		if f.printFails {
			return "Could not find service", os.ErrNotExist
		}
		return f.printOut, nil
	}
	return "", nil
}

func useFake(t *testing.T, f *fake) {
	t.Helper()
	old := Run
	Run = f.run
	t.Cleanup(func() { Run = old })
	t.Setenv("HOME", t.TempDir())
}

func TestPlistHasLabelArgsEnvAndEscapesXML(t *testing.T) {
	p := Plist(Spec{
		Name: "my-app", Argv: []string{"/opt/homebrew/bin/uv", "run", "app.py", "--host", "a&b<c>"},
		Dir: "/Users/x/Code/my-app", Env: map[string]string{"PORT": "8794", "A_FIRST": "1"}, LogPath: "/tmp/log/my-app.log",
	})
	for _, want := range []string{
		"<string>dev.qwok.my-app</string>", "<string>/opt/homebrew/bin/uv</string>", "<string>a&amp;b&lt;c&gt;</string>",
		"<key>WorkingDirectory</key>", "<string>/Users/x/Code/my-app</string>",
		"<key>RunAtLoad</key>\n\t<true/>", "<key>KeepAlive</key>\n\t<true/>", "<key>ThrottleInterval</key>",
		"<key>StandardOutPath</key>\n\t<string>/tmp/log/my-app.log</string>",
	} {
		if !strings.Contains(p, want) {
			t.Errorf("plist lacks %q:\n%s", want, p)
		}
	}
	if strings.Index(p, "A_FIRST") > strings.Index(p, "PORT") {
		t.Error("environment keys are not sorted, so the plist would change on every enable")
	}
}

func TestParsePrintReadsStateAndPid(t *testing.T) {
	running := "dev.qwok.x = {\n\tactive count = 1\n\tstate = running\n\n\tpid = 4242\n\tlast exit code = (never exited)\n}"
	waiting := "dev.qwok.x = {\n\tstate = not running\n\tlast exit code = 1\n}"
	if st := ParsePrint(running); !st.Loaded || !st.Running || st.PID != 4242 {
		t.Errorf("running = %+v", st)
	}
	if st := ParsePrint(waiting); !st.Loaded || st.Running || st.PID != 0 {
		t.Errorf("not running = %+v", st)
	}
}

func TestStatusOfUnknownJobIsNotLoaded(t *testing.T) {
	useFake(t, &fake{printFails: true})
	if st := StatusOf("x"); st.Loaded || st.Running {
		t.Errorf("a job launchd does not know must be {false false}, got %+v", st)
	}
}

func TestWriteEnabledAndRemove(t *testing.T) {
	useFake(t, &fake{})
	if Enabled("x") {
		t.Fatal("enabled before any plist")
	}
	log := filepath.Join(t.TempDir(), "logs", "x.log")
	if err := Write(Spec{Name: "x", Argv: []string{"/bin/sleep", "1"}, Dir: "/", LogPath: log}); err != nil {
		t.Fatal(err)
	}
	if !Enabled("x") {
		t.Fatal("not enabled after Write")
	}
	if _, err := os.Stat(filepath.Dir(log)); err != nil {
		t.Errorf("log directory was not created: %v", err)
	}
	if err := RemovePlist("x"); err != nil || Enabled("x") {
		t.Fatalf("RemovePlist: %v, enabled %v", err, Enabled("x"))
	}
	if err := RemovePlist("x"); err != nil {
		t.Errorf("removing a missing plist must be fine: %v", err)
	}
}

func TestBootoutOnlyCallsLaunchctlWhenLoaded(t *testing.T) {
	f := &fake{printFails: true}
	useFake(t, f)
	if err := Bootout("x"); err != nil {
		t.Fatal(err)
	}
	for _, c := range f.calls {
		if strings.HasPrefix(c, "bootout") {
			t.Fatalf("bootout called for a job that is not loaded: %v", f.calls)
		}
	}
	f2 := &fake{printOut: "state = running\npid = 5"}
	useFake(t, f2)
	if err := Bootout("x"); err != nil {
		t.Fatal(err)
	}
	if last := f2.calls[len(f2.calls)-1]; !strings.HasPrefix(last, "bootout gui/") || !strings.HasSuffix(last, "/dev.qwok.x") {
		t.Errorf("last call = %q", last)
	}
}
