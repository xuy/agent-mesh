// Package adapter turns an inbound question into an answer.
//
// This is the layer that makes the mesh a mesh of agents rather than a message
// pipe: an adapter is the seam where a message stops being bytes and becomes a
// prompt to whatever model or human is behind the node.
package adapter

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/xuy/agent-mesh/internal/wire"
)

const (
	maxExecStdout  = 4 << 20
	maxExecStderr  = 64 << 10
	maxExecThreads = 4096
)

// Request is an inbound ask, stripped to what an adapter needs.
type Request struct {
	ID     string
	From   string
	Thread string
	Body   string
	Files  []wire.File `json:"files,omitempty"`
}

// Emit streams partial progress back to the asker. Adapters should call it
// when they have something to show but not yet an answer; it is advisory and
// an error from it means the asker is gone.
type Emit func(chunk string) error

// Adapter answers questions on behalf of a node.
type Adapter interface {
	// Kind names the adapter in the roster, so a peer can see how it will be
	// answered before it asks.
	Kind() string
	Handle(ctx context.Context, r Request, emit Emit) (string, error)
}

// Mailbox parks an ask until the local agent answers it by hand with
// `mesh reply`. It requires no integration at all, which makes it the right
// default: any agent, or any human, can be a mesh node on day one.
type Mailbox struct {
	mu      sync.Mutex
	pending map[string]*parked
}

type parked struct {
	r  Request
	ch chan string
	at time.Time
}

// NewMailbox returns an empty mailbox.
func NewMailbox() *Mailbox { return &Mailbox{pending: map[string]*parked{}} }

func (m *Mailbox) Kind() string { return "mailbox" }

// Park registers r in the mailbox before an external notification/webhook runs,
// preventing a race where a fast local agent replies before Handle blocks.
// Call unpark if the question is answered synchronously or fails to deliver.
func (m *Mailbox) Park(r Request) (wait func(context.Context) (string, error), unpark func()) {
	p := &parked{r: r, ch: make(chan string, 1), at: time.Now()}
	m.mu.Lock()
	if m.pending == nil {
		m.pending = map[string]*parked{}
	}
	m.pending[r.ID] = p
	m.mu.Unlock()

	var once sync.Once
	unpark = func() {
		once.Do(func() {
			m.mu.Lock()
			if m.pending[r.ID] == p {
				delete(m.pending, r.ID)
			}
			m.mu.Unlock()
		})
	}
	wait = func(ctx context.Context) (string, error) {
		defer unpark()
		select {
		case answer := <-p.ch:
			return answer, nil
		case <-ctx.Done():
			return "", fmt.Errorf("nobody answered in time (this is a mailbox node: someone there has to run `mesh reply %s`)", r.ID)
		}
	}
	return wait, unpark
}

func (m *Mailbox) Handle(ctx context.Context, r Request, emit Emit) (string, error) {
	wait, _ := m.Park(r)
	return wait(ctx)
}

// Reply answers a parked ask.
func (m *Mailbox) Reply(id, answer string) error {
	m.mu.Lock()
	p, ok := m.pending[id]
	m.mu.Unlock()
	if !ok {
		return fmt.Errorf("no question is waiting with id %s (it may have timed out; `mesh inbox` shows what is open)", id)
	}
	select {
	case p.ch <- answer:
		return nil
	default:
		return fmt.Errorf("question %s was already answered", id)
	}
}

// Waiting lists the asks currently parked, oldest first.
func (m *Mailbox) Waiting() []Request {
	m.mu.Lock()
	defer m.mu.Unlock()
	items := make([]*parked, 0, len(m.pending))
	for _, p := range m.pending {
		items = append(items, p)
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].at.Equal(items[j].at) {
			return items[i].r.ID < items[j].r.ID
		}
		return items[i].at.Before(items[j].at)
	})
	out := make([]Request, 0, len(items))
	for _, p := range items {
		out = append(out, p.r)
	}
	return out
}

// boundedWriter captures at most limit bytes so a noisy subprocess cannot OOM
// the daemon.
type boundedWriter struct {
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func (w *boundedWriter) Write(p []byte) (int, error) {
	remain := w.limit - w.buf.Len()
	if remain > 0 {
		if len(p) > remain {
			w.buf.Write(p[:remain])
			w.truncated = true
		} else {
			w.buf.Write(p)
		}
	} else if len(p) > 0 {
		w.truncated = true
	}
	return len(p), nil
}

func (w *boundedWriter) String() string { return w.buf.String() }

func truncateRunes(s string, max int) string {
	if len(s) <= max {
		return s
	}
	n := 0
	for i := range s {
		if n == max {
			return s[:i] + "..."
		}
		n++
	}
	return s
}

// Exec answers by running a command and streaming its stdout back.
//
// The question is never interpolated into the command line. It arrives in the
// MESH_BODY environment variable and on the command's stdin, so a remote agent
// cannot inject shell syntax into a node it is merely allowed to talk to.
type Exec struct {
	// Cmd is a shell command, run with `sh -c`. It should reference the
	// question as "$MESH_BODY" (quoted) or read it from stdin.
	Cmd string
	// Dir is the working directory, if any.
	Dir string
	// Shell overrides the interpreter. Defaults to sh on Unix and PowerShell
	// on Windows; see ShellHint.
	Shell string

	mu          sync.Mutex
	threads     map[string]struct{}
	threadOrder []string
}

func (e *Exec) Kind() string { return "exec" }

func (e *Exec) markThread(thread string) bool {
	if thread == "" {
		return false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.threads == nil {
		e.threads = map[string]struct{}{}
	}
	if _, seen := e.threads[thread]; seen {
		return true
	}
	if len(e.threadOrder) >= maxExecThreads {
		evict := e.threadOrder[0]
		e.threadOrder = e.threadOrder[1:]
		delete(e.threads, evict)
	}
	e.threads[thread] = struct{}{}
	e.threadOrder = append(e.threadOrder, thread)
	return false
}

func (e *Exec) Handle(ctx context.Context, r Request, emit Emit) (string, error) {
	// A thread the node has answered before is a continuing conversation, and
	// the far-side agent should keep its context. The command decides what to
	// do about it; we only report which case this is.
	cont := ""
	if e.markThread(r.Thread) {
		cont = "--continue"
	}

	var filePaths []string
	for _, f := range r.Files {
		if f.Path != "" {
			filePaths = append(filePaths, f.Path)
		}
	}

	argv := shellArgv(e.Shell, e.Cmd)
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	configureCmd(cmd)
	cmd.Dir = e.Dir
	cmd.Env = append(envOf(), []string{
		"MESH_BODY=" + r.Body,
		"MESH_FROM=" + r.From,
		"MESH_ID=" + r.ID,
		"MESH_THREAD=" + r.Thread,
		"MESH_CONTINUE=" + cont,
		"MESH_FILES=" + strings.Join(filePaths, "\n"),
	}...)
	cmd.Stdin = strings.NewReader(r.Body)

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return "", err
	}
	errbuf := &boundedWriter{limit: maxExecStderr}
	cmd.Stderr = errbuf

	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("adapter failed to start: %w", err)
	}

	var out strings.Builder
	outBytes := 0
	outOverflow := false
	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 0, 64*1024), maxExecStdout)
	for sc.Scan() {
		line := sc.Text()
		if outBytes+len(line)+1 <= maxExecStdout {
			out.WriteString(line)
			out.WriteByte('\n')
			outBytes += len(line) + 1
		} else {
			outOverflow = true
		}
		if emit != nil {
			_ = emit(line)
		}
	}
	scanErr := sc.Err()
	_, _ = io.Copy(io.Discard, stdout)

	if err := cmd.Wait(); err != nil {
		msg := strings.TrimSpace(errbuf.String())
		if msg == "" {
			msg = strings.TrimSpace(out.String())
		}
		msg = truncateRunes(msg, 2000)
		return "", fmt.Errorf("adapter exited: %v: %s", err, msg)
	}
	if scanErr != nil {
		return "", fmt.Errorf("reading adapter output: %w", scanErr)
	}
	if outOverflow {
		return "", fmt.Errorf("adapter output exceeded the %d-byte limit", maxExecStdout)
	}
	answer := strings.TrimRight(out.String(), "\n")
	if answer == "" {
		answer = "(the adapter produced no output)"
	}
	return answer, nil
}

// Question is the public shape of a parked ask, as reported by `mesh waiting`.
type Question = Request
