package terminal

import (
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type recorded struct {
	kind          byte
	elapsed, unix uint64
	data          string
}

// useRecorder installs a shell script as the pane recorder.
func useRecorder(t *testing.T, script string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "recorder")
	if err := os.WriteFile(path, []byte("#!/bin/sh\ncd '"+dir+"'\n"+script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ROOTPLEX_RECORDER", path)
	return dir
}

func shell(t *testing.T, script string) *Terminal {
	t.Helper()
	term, err := Start(Options{Args: object{"shell": "none", "command": []string{"/bin/sh", "-c", script}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(term.Close)
	return term
}

// recording waits for the End record, then decodes the whole stream.
func recording(t *testing.T, dir string) []recorded {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		b, _ := os.ReadFile(filepath.Join(dir, "stream"))
		var out []recorded
		for len(b) >= 21 {
			n := int(binary.LittleEndian.Uint32(b[1:]))
			if len(b) < 21+n {
				break
			}
			out = append(out, recorded{b[0], binary.LittleEndian.Uint64(b[5:]), binary.LittleEndian.Uint64(b[13:]), string(b[21 : 21+n])})
			b = b[21+n:]
		}
		if len(out) > 0 && out[len(out)-1].kind == 'E' {
			return out
		}
		if time.Now().After(deadline) {
			t.Fatalf("no end record after %d records", len(out))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func awaitFile(t *testing.T, path string) {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the pane is blocked, waiting for %s", path)
		}
	}
}

func joined(records []recorded, kind byte) string {
	var s strings.Builder
	for _, r := range records {
		if r.kind == kind {
			s.WriteString(r.data)
		}
	}
	return s.String()
}

func TestRecorder(t *testing.T) {
	dir := useRecorder(t, `echo $$ >pid; printf 'RECORDED_AS=me\n\n'; exec cat >stream`)
	term := shell(t, `echo "$RECORDED_AS $ROOTPLEX_RECORDING $(tty)"; read line; echo "got $line"`)
	await(t, term, "me ")
	call(t, term, "resize", object{"columns": 100, "rows": 30, "cell_width_px": 8, "cell_height_px": 16})
	call(t, term, "write", object{"data": "typed\r"})
	records := recording(t, dir)

	start := records[0]
	if start.kind != 'S' || start.elapsed != 0 || binary.LittleEndian.Uint32([]byte(start.data)) != uint32(term.cmd.Process.Pid) || start.data[4:] != term.cmd.Dir {
		t.Errorf("start record: %+v", start)
	}
	pid, _ := os.ReadFile(filepath.Join(dir, "pid"))
	out := joined(records, 'O')
	first, _, _ := strings.Cut(out, "\r\n")
	fields := strings.Fields(first)
	if len(fields) != 3 || fields[1] != strings.TrimSpace(string(pid))+":"+fields[2] {
		t.Errorf("pane environment: %q", first)
	}
	if !strings.Contains(out, "got typed\r\n") {
		t.Errorf("output: %q", out)
	}
	if in := joined(records, 'I'); in != "typed\r" {
		t.Errorf("input: %q", in)
	}
	sizes := joined(records, 'R')
	want := ""
	for _, n := range []uint16{80, 24, 640, 384, 100, 30, 800, 480} {
		want += string(binary.LittleEndian.AppendUint16(nil, n))
	}
	if sizes != want {
		t.Errorf("sizes: %x, want %x", sizes, want)
	}
	var last uint64
	for _, r := range records {
		if r.elapsed < last || r.unix == 0 {
			t.Errorf("timestamps go backwards at %+v", r)
		}
		last = r.elapsed
	}
}

// A pane whose recorder cannot start must not claim to be recorded, so the
// shell can fall back to recording itself.
func TestRecorderUnavailable(t *testing.T) {
	useRecorder(t, "exit 1\n")
	term := shell(t, `echo "recording=[$ROOTPLEX_RECORDING]"; cat`)
	await(t, term, "recording=[]")
	t.Setenv("ROOTPLEX_RECORDER", "/nonexistent")
	await(t, shell(t, `echo "recording=[$ROOTPLEX_RECORDING]"; cat`), "recording=[]")
}

func TestRecorderStall(t *testing.T) {
	dir := useRecorder(t, `printf '\n'; while [ ! -e go ]; do sleep 0.05; done; exec cat >stream`)
	const total = 12 << 20
	term := shell(t, fmt.Sprintf(`head -c %d /dev/zero | tr '\0' x; echo; : >'%s/flooded'; read a; echo resumed; : >'%s/resumed'; read a`, total, dir, dir))
	awaitFile(t, filepath.Join(dir, "flooded"))
	if err := os.WriteFile(filepath.Join(dir, "go"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	call(t, term, "write", object{"data": "\r"})
	awaitFile(t, filepath.Join(dir, "resumed"))
	call(t, term, "write", object{"data": "\r"})
	records := recording(t, dir)
	var dropped uint64
	for i, r := range records {
		if r.kind == 'G' {
			dropped += binary.LittleEndian.Uint64([]byte(r.data))
			if records[i+1].kind != 'R' {
				t.Error("gap is not followed by the current size")
			}
		}
	}
	out := joined(records, 'O')
	if dropped == 0 || !strings.HasSuffix(out, "resumed\r\n\r\n") {
		t.Errorf("dropped %d, output ends %q", dropped, out[max(0, len(out)-40):])
	}
	if got := strings.Count(out, "x") + int(dropped); got < total || got > total+64 {
		t.Errorf("recorded and dropped bytes add up to %d, want about %d", got, total)
	}
}
