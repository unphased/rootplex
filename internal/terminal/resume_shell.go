package terminal

import (
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

// underShell turns a validated relaunch into the pane's ordinary shell with
// the command typed at it, for a program that was running under a shell.
// Ctrl-Z and quitting then return to a prompt. A direct launch is kept when
// the shell's quoting is unknown or the directory is gone.
func (opts Options) underShell() Options {
	if opts.Args["under_shell"] != true {
		return opts
	}
	pane := maps.Clone(opts.PaneOptions)
	if pane == nil {
		pane = object{}
	}
	if pane["shell"] == "none" {
		delete(pane, "shell")
	}
	shell, _ := pane["shell"].(string)
	if shell == "" {
		shell = os.Getenv("SHELL")
	}
	cwd, _ := opts.Args["cwd"].(string)
	if info, err := os.Stat(cwd); err != nil || !info.IsDir() {
		return opts
	}
	argv, err := stringsOf(opts.Args["command"])
	if err != nil || len(argv) == 0 {
		return opts
	}
	// Name the approved executable. The shell could resolve a bare name to
	// an alias, a function or another directory on its own PATH.
	argv = slices.Clone(argv)
	if path, ok := opts.Args["program_path"].(string); ok {
		argv[0] = path
	} else if argv[0], err = exec.LookPath(argv[0]); err != nil {
		return opts
	}
	env, _ := opts.Args["env"].(object)
	line := shellLine(shell, argv, env)
	if line == "" {
		return opts
	}
	for _, key := range []string{"command", "args", "interactive"} {
		delete(pane, key)
	}
	pane["cwd"] = cwd
	pane["initial_input"] = line + "\r"
	opts.Args, opts.PaneOptions = pane, nil
	opts.Resume, opts.Restore = false, true
	return opts
}

// shellLine quotes a command for an interactive shell, or returns "" when it
// cannot do so exactly.
func shellLine(shell string, argv []string, env object) string {
	name := filepath.Base(shell)
	if !slices.Contains([]string{"sh", "bash", "dash", "ksh", "zsh", "fish"}, name) {
		return ""
	}
	var words, set []string
	for _, key := range slices.Sorted(maps.Keys(env)) {
		if value, ok := env[key].(string); ok {
			set = append(set, key+"="+value)
		} else {
			words = append(words, "-u", key)
		}
	}
	if len(env) > 0 {
		words = slices.Concat([]string{"/usr/bin/env"}, words, set)
	}
	words = append(words, argv...)
	for i, word := range words {
		// Inside single quotes only fish treats a backslash specially.
		if !safeText(word) || name == "fish" && strings.Contains(word, `\`) {
			return ""
		}
		if word == "" || strings.Trim(word, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789/._-") != "" {
			words[i] = "'" + strings.ReplaceAll(word, "'", `'\''`) + "'"
		}
	}
	line := strings.Join(words, " ")
	// The line is typed before the shell takes over line editing. macOS
	// drops canonical input beyond 1024 bytes.
	if len(line) > 1000 {
		return ""
	}
	return line
}
