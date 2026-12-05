package node

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/xuy/agent-mesh/internal/adapter"
	"github.com/xuy/agent-mesh/internal/config"
	"github.com/xuy/agent-mesh/internal/wire"
)

// maxLogBytes caps the append-only files a long-running node writes. A daemon
// that runs for months should not quietly fill a disk, and the interesting
// window is always recent; one previous file is kept so a restart does not lose
// the minutes before it.
const maxLogBytes = 16 << 20

// rollIfLarge renames a file out of the way once it is too big. Called with the
// inbox lock held.
func rollIfLarge(path string) {
	st, err := os.Stat(path)
	if err != nil || st.Size() < maxLogBytes {
		return
	}
	_ = os.Rename(path, path+".1")
}

// forEachLine streams lines of arbitrary length from r without aborting the
// entire file if a single line is oversized.
func forEachLine(r io.Reader, maxLine int, fn func([]byte)) {
	br := bufio.NewReaderSize(r, 64*1024)
	for {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 && len(line) <= maxLine {
			line = bytes.TrimSpace(line)
			if len(line) > 0 {
				fn(line)
			}
		}
		if err != nil {
			return
		}
	}
}

func (n *Node) appendInbox(e wire.Envelope) {
	n.inboxMu.Lock()
	defer n.inboxMu.Unlock()
	path := config.InboxPath(n.cfg.Name)
	rollIfLarge(path)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		n.logf("inbox: %v", err)
		return
	}
	defer f.Close()
	b, err := json.Marshal(e)
	if err != nil {
		return
	}
	if _, err := f.Write(append(b, '\n')); err != nil {
		n.logf("inbox write: %v", err)
	}
}

// Inbox returns the last n envelopes, oldest first. A limit of 0 means all.
func (n *Node) Inbox(limit int, incoming bool) []wire.Envelope {
	n.inboxMu.Lock()
	defer n.inboxMu.Unlock()
	f, err := os.Open(config.InboxPath(n.cfg.Name))
	if err != nil {
		return nil
	}
	defer f.Close()

	var out []wire.Envelope
	forEachLine(f, 8<<20, func(line []byte) {
		var e wire.Envelope
		if json.Unmarshal(line, &e) != nil {
			return
		}
		if incoming && e.From == n.cfg.Name {
			return
		}
		out = append(out, e)
	})
	if limit > 0 && len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out
}

// readCursor is the id of the last inbound message this node has been shown.
//
// Without it, waiting is a race: a message that arrived while the agent was
// working is missed, because the wait only ever hears what comes next. An
// agent that has to remember an id between turns to avoid losing messages is
// an agent that will lose messages.
func (n *Node) readCursor() string {
	n.inboxMu.Lock()
	defer n.inboxMu.Unlock()
	return n.readCursorLocked()
}

func (n *Node) readCursorLocked() string {
	b, err := os.ReadFile(config.CursorPath(n.cfg.Name))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func (n *Node) setReadCursor(id string) {
	if id == "" {
		return
	}
	n.inboxMu.Lock()
	defer n.inboxMu.Unlock()
	if cur := n.readCursorLocked(); cur != "" && id <= cur {
		return
	}
	_ = config.WriteAtomic(config.CursorPath(n.cfg.Name), []byte(id+"\n"), 0o600)
}

// Unread returns inbound messages the agent has not been shown yet.
func (n *Node) Unread() []wire.Envelope { return n.since(n.readCursor()) }

// since returns inbound messages newer than the given id. Message ids lead with
// a millisecond timestamp, so they sort chronologically and a plain comparison
// is enough.
func (n *Node) since(id string) []wire.Envelope {
	var out []wire.Envelope
	for _, e := range n.Inbox(0, true) {
		if e.ID > id {
			out = append(out, e)
		}
	}
	return out
}

// recent turns parked questions back into envelopes, so `mesh wait` reports
// them the same way it reports a message that just arrived.
func (n *Node) recent(qs []adapter.Question) []wire.Envelope {
	out := make([]wire.Envelope, 0, len(qs))
	for _, q := range qs {
		out = append(out, wire.Envelope{
			ID: q.ID, From: q.From, To: n.cfg.Name,
			Kind: wire.KindAsk, Thread: q.Thread, Body: q.Body,
		})
	}
	return out
}

// auditEntry is one line of the record of what peers asked of this node.
//
// It is separate from the inbox because it answers a different question. The
// inbox is what was said; the audit log is what was allowed, and it keeps
// refused attempts, which never reach the inbox at all.
type auditEntry struct {
	TS      time.Time `json:"ts"`
	From    string    `json:"from"`
	Kind    string    `json:"kind"`
	ID      string    `json:"id"`
	Outcome string    `json:"outcome"`
	Reason  string    `json:"reason,omitempty"`
	Body    string    `json:"body,omitempty"`
}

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

func (n *Node) audit(e wire.Envelope, outcome, reason string) {
	body := truncateRunes(e.Body, 400)
	rec := auditEntry{
		TS: time.Now().UTC(), From: e.From, Kind: string(e.Kind),
		ID: e.ID, Outcome: outcome, Reason: reason, Body: body,
	}
	n.inboxMu.Lock()
	defer n.inboxMu.Unlock()
	path := config.AuditPath(n.cfg.Name)
	rollIfLarge(path)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	if b, err := json.Marshal(rec); err == nil {
		if _, err := f.Write(append(b, '\n')); err != nil {
			n.logf("audit write: %v", err)
		}
	}
}

// Audit returns the last n entries of the record, oldest first.
func (n *Node) Audit(limit int) []auditEntry {
	n.inboxMu.Lock()
	defer n.inboxMu.Unlock()
	f, err := os.Open(config.AuditPath(n.cfg.Name))
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []auditEntry
	forEachLine(f, 8<<20, func(line []byte) {
		var e auditEntry
		if json.Unmarshal(line, &e) == nil {
			out = append(out, e)
		}
	})
	if limit > 0 && len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out
}
