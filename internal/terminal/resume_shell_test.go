package terminal

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

const childArg = "-test.run=^TestShellResumeChild$"

// The program under test. System programs hide their environment on macOS.
func TestShellResumeChild(t *testing.T) {
	if !slices.Equal(os.Args[1:], []string{childArg}) {
		t.Skip("child helper")
	}
	_, _ = io.Copy(io.Discard, os.Stdin)
}

// foregroundChild waits until exe is the pane's foreground process.
func foregroundChild(t *testing.T, term *Terminal, exe string) int {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		pid := term.foregroundPID()
		if p, _ := processInfo(pid); p != nil && p["path"] == exe {
			return pid
		}
		if time.Now().After(deadline) {
			t.Fatalf("program did not start: %q", call(t, term, "format", object{"trim": true})["content"])
		}
	}
}

func typeKeys(t *testing.T, term *Terminal, text string) {
	t.Helper()
	term.mu.Lock()
	defer term.mu.Unlock()
	if err := term.queue([]byte(text)); err != nil {
		t.Fatal(err)
	}
}

// A program started from a shell comes back under one, so suspending or
// quitting it leaves a prompt. One started directly stays direct.
func TestResumeUnderShell(t *testing.T) {
	nonElevated(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if exe, err = filepath.EvalSymlinks(exe); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"bash", "zsh", "fish"} {
		t.Run(name, func(t *testing.T) {
			shell, err := exec.LookPath(name)
			if err != nil {
				t.Skip("shell not installed")
			}
			home, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			dir := filepath.Join(home, `it's a "dir" $HOME`)
			if err := os.Mkdir(dir, 0700); err != nil {
				t.Fatal(err)
			}
			pane := object{"shell": shell, "cwd": dir, "env": object{"HISTFILE": "/dev/null", "HOME": home, "ZDOTDIR": home, "XDG_CONFIG_HOME": home}}
			term, err := Start(Options{Args: pane})
			if err != nil {
				t.Fatal(err)
			}
			defer term.Close()
			typeKeys(t, term, "env NOTES_PROFILE=work "+exe+" '"+childArg+"'\r")
			pid := foregroundChild(t, term, exe)
			enc := func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }
			feed(term, signedReport(term, pid, time.Now().Unix(), fmt.Sprintf("argv=%s,%s:cwd=%s", enc(exe), enc(childArg), enc(dir))))
			rules := []object{{"name": "cat", "path": exe, "cwd": dir, "args": []any{childArg}, "env": object{"NOTES_PROFILE": []any{"work"}}}}
			term.SetTrust(rules)
			saved, err := json.Marshal(term.ResumeOptions())
			var launch object
			if err != nil || json.Unmarshal(saved, &launch) != nil || launch == nil {
				t.Fatalf("no launch: %v", call(t, term, "program_resume_records", nil))
			}
			if launch["under_shell"] != true {
				t.Fatalf("launch forgot its shell: %s", saved)
			}

			back, err := Start(Options{Resume: true, Trust: rules, Args: launch, PaneOptions: pane})
			if err != nil {
				t.Fatal(err)
			}
			defer back.Close()
			pid = foregroundChild(t, back, exe)
			if pid == back.cmd.Process.Pid || back.cmd.Path != shell {
				t.Fatalf("resumed directly as %s", back.cmd.Path)
			}
			if argv := processArgv(pid); !slices.Equal(argv, []string{exe, childArg}) {
				t.Fatalf("wrong arguments: %q", argv)
			}
			if env := processSettings(pid, map[string][]string{"NOTES_PROFILE": {"work"}}); env["NOTES_PROFILE"] != "work" {
				t.Fatalf("setting not restored: %v", env)
			}
			if p, _ := processInfo(pid); p["cwd"] != dir {
				t.Fatalf("wrong directory: %v", p["cwd"])
			}
			// Ctrl-Z, then a command, then fg and Ctrl-D.
			typeKeys(t, back, "\x1a")
			time.Sleep(300 * time.Millisecond)
			typeKeys(t, back, "echo suspended-$((40+2))x\r")
			if name == "fish" {
				await(t, back, "suspended-")
			} else {
				await(t, back, "suspended-42x")
			}
			typeKeys(t, back, "fg\r")
			if again := foregroundChild(t, back, exe); again != pid {
				t.Fatalf("fg started %d instead of continuing %d", again, pid)
			}
			typeKeys(t, back, "\x04")
			time.Sleep(300 * time.Millisecond)
			typeKeys(t, back, "echo after-'quit'\r")
			await(t, back, "after-quit")
		})
	}
}

func TestResumeUnderShellMissingDirectory(t *testing.T) {
	nonElevated(t)
	dir := t.TempDir()
	dir, _ = filepath.EvalSymlinks(dir)
	launch := object{"shell": "none", "command": []string{"/bin/cat"}, "cwd": dir, "under_shell": true}
	rules := []object{{"name": "cat", "path": "/bin/cat", "cwd": dir}}
	if err := ValidateResume(launch, rules); err != nil {
		t.Fatal(err)
	}
	launch["under_shell"] = "yes"
	if ValidateResume(launch, rules) == nil {
		t.Fatal("accepted a malformed option")
	}
	launch["under_shell"] = true
	os.Remove(dir)
	if term, err := Start(Options{Resume: true, Trust: rules, Args: launch}); err == nil {
		term.Close()
		t.Fatal("resumed in another directory")
	}
}

func TestShellLine(t *testing.T) {
	env := object{"B": "it's", "A": false}
	argv := []string{"/bin/cat", "--x=y", "a b"}
	want := `/usr/bin/env -u A 'B=it'\''s' /bin/cat '--x=y' 'a b'`
	if got := shellLine("/bin/zsh", argv, env); got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
	for _, c := range []struct {
		shell string
		argv  []string
	}{
		{"/usr/local/bin/nu", argv},
		{"/bin/tcsh", argv},
		{"/usr/local/bin/fish", []string{"/bin/cat", `a\b`}},
		{"/bin/zsh", []string{"/bin/cat", string(make([]byte, 1100))}},
	} {
		if got := shellLine(c.shell, c.argv, nil); got != "" {
			t.Errorf("%s: expected direct launch, got %s", c.shell, got)
		}
	}
}
