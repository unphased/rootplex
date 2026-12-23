package terminal

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"log"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"
)

// A recorder is an external program that receives everything a pane reads,
// writes and resizes. Recording this way leaves the shell directly on the
// pane's own PTY. See docs/recording.md for the stream format.
type recorder struct {
	env     []string
	started time.Time
	queue   chan []byte
	flushed chan struct{}

	mu         sync.Mutex
	queued     int // Bytes accepted but not yet written to the recorder.
	size       []byte
	lostOutput uint64
	lostInput  uint64
	gap        bool
	closed     bool
}

const recorderQueue = 8 << 20

// startRecorder runs ROOTPLEX_RECORDER for a pane. It returns nil when none is
// configured or it does not become ready; the pane then runs unrecorded.
func startRecorder(tty string) *recorder {
	program := os.Getenv("ROOTPLEX_RECORDER")
	if program == "" {
		return nil
	}
	r, err := newRecorder(program, tty)
	if err != nil {
		log.Printf("Pane on %s is not recorded: %v", tty, err)
		return nil
	}
	return r
}

func newRecorder(program, tty string) (*recorder, error) {
	cmd := exec.Command(program)
	cmd.Stderr = os.Stderr
	// A signal typed at the server's own terminal must not end recordings.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	reply, stdout, err := os.Pipe()
	if err != nil {
		stdin.Close()
		return nil, err
	}
	defer reply.Close()
	cmd.Stdout = stdout
	err = cmd.Start()
	stdout.Close()
	if err != nil {
		stdin.Close()
		return nil, err
	}

	// It answers with environment entries for the pane, then an empty line.
	_ = reply.SetReadDeadline(time.Now().Add(2 * time.Second))
	r := &recorder{queue: make(chan []byte, 4096), flushed: make(chan struct{})}
	r.env = []string{fmt.Sprintf("ROOTPLEX_RECORDING=%d:%s", cmd.Process.Pid, tty)}
	for lines := bufio.NewReader(reply); ; {
		line, err := lines.ReadString('\n')
		if err != nil {
			stdin.Close()
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			return nil, fmt.Errorf("recorder did not become ready: %w", err)
		}
		if line = strings.TrimSuffix(line, "\n"); line == "" {
			break
		}
		r.env = append(r.env, line)
	}

	go func() {
		defer close(r.flushed)
		failed := false
		for p := range r.queue {
			if !failed {
				if _, err := stdin.Write(p); err != nil {
					failed = true
					log.Printf("Recording of %s stopped: %v", tty, err)
				}
			}
			r.mu.Lock()
			r.queued -= len(p)
			r.mu.Unlock()
		}
		stdin.Close()
	}()
	go func() { _ = cmd.Wait() }()
	return r, nil
}

func (r *recorder) start(pid int, cwd string, size geometry) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.started = time.Now()
	r.put('S', append(binary.LittleEndian.AppendUint32(nil, uint32(pid)), cwd...))
	r.size = sizeRecord(size)
	r.put('R', r.size)
}

func sizeRecord(s geometry) []byte {
	var p []byte
	for _, n := range []int{int(s.cols), int(s.rows), int(s.cols) * int(s.width), int(s.rows) * int(s.height)} {
		p = binary.LittleEndian.AppendUint16(p, uint16(min(n, 0xffff)))
	}
	return p
}

func (r *recorder) output(p []byte) { r.record('O', p) }
func (r *recorder) input(p []byte)  { r.record('I', p) }

func (r *recorder) resize(s geometry) {
	if r != nil {
		r.record('R', sizeRecord(s))
	}
}

// record never blocks. When the recorder falls behind it counts what it drops,
// and reports the gap and the current size once there is room again.
func (r *recorder) record(kind byte, p []byte) {
	if r == nil || len(p) == 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return
	}
	if kind == 'R' {
		r.size = p
	}
	if r.gap && r.queued < recorderQueue/2 && len(r.queue) < cap(r.queue)/2 {
		r.putGap()
	}
	if !r.gap && r.queued+len(p) <= recorderQueue && len(r.queue) < cap(r.queue)-4 {
		r.put(kind, p)
		return
	}
	r.gap = true
	switch kind {
	case 'O':
		r.lostOutput += uint64(len(p))
	case 'I':
		r.lostInput += uint64(len(p))
	}
}

func (r *recorder) putGap() {
	p := binary.LittleEndian.AppendUint64(nil, r.lostOutput)
	r.put('G', binary.LittleEndian.AppendUint64(p, r.lostInput))
	r.put('R', r.size)
	r.gap, r.lostOutput, r.lostInput = false, 0, 0
}

// put queues one record. The caller holds mu and has checked for room.
func (r *recorder) put(kind byte, p []byte) {
	now := time.Now()
	b := make([]byte, 0, 21+len(p))
	b = append(b, kind)
	b = binary.LittleEndian.AppendUint32(b, uint32(len(p)))
	elapsed := now.Sub(r.started)
	if kind == 'S' {
		elapsed = 0
	}
	b = binary.LittleEndian.AppendUint64(b, uint64(elapsed))
	b = binary.LittleEndian.AppendUint64(b, uint64(now.UnixNano()))
	b = append(b, p...)
	r.queued += len(b)
	r.queue <- b
}

// close ends the recording. It waits briefly so that the final output survives
// a server exit, without letting a stalled recorder hold the pane open.
func (r *recorder) close() {
	if r == nil {
		return
	}
	r.mu.Lock()
	if !r.closed {
		r.closed = true
		if !r.started.IsZero() {
			// record keeps four slots free for these.
			if r.gap {
				r.putGap()
			}
			r.put('E', nil)
		}
		close(r.queue)
	}
	r.mu.Unlock()
	select {
	case <-r.flushed:
	case <-time.After(200 * time.Millisecond):
	}
}
