package node

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"time"

	"github.com/xuy/agent-mesh/internal/adapter"
	"github.com/xuy/agent-mesh/internal/ident"
	"github.com/xuy/agent-mesh/internal/pair"
	"github.com/xuy/agent-mesh/internal/policy"
	"github.com/xuy/agent-mesh/internal/spool"
	"github.com/xuy/agent-mesh/internal/wire"
)

// ErrWaitTimeout is returned by Ctl.Do when `mesh wait` timed out with no
// message arriving (as distinct from a daemon crash or socket error).
var ErrWaitTimeout = errors.New("nothing arrived before the timeout")

// CtlReq is a command from the local CLI to the running daemon.
type CtlReq struct {
	Op         string   `json:"op"`
	To         string   `json:"to,omitempty"`
	Body       string   `json:"body,omitempty"`
	Thread     string   `json:"thread,omitempty"`
	ID         string   `json:"id,omitempty"`
	TimeoutSec int      `json:"timeout_sec,omitempty"`
	Limit      int      `json:"limit,omitempty"`
	Incoming   bool     `json:"incoming,omitempty"`
	Files      []string `json:"files,omitempty"`
}

// CtlResp is one frame of the daemon's answer. A streaming command sends any
// number of "chunk" frames and exactly one terminal "ok", "timeout", or "error"
// frame.
type CtlResp struct {
	Kind    string                   `json:"kind"`
	Error   string                   `json:"error,omitempty"`
	Body    string                   `json:"body,omitempty"`
	Peers   []ident.Info             `json:"peers,omitempty"`
	Msgs    []wire.Envelope          `json:"msgs,omitempty"`
	Status  *Status                  `json:"status,omitempty"`
	Ping    *PingResult              `json:"ping,omitempty"`
	Waiting []adapter.Question       `json:"waiting,omitempty"`
	Trust   []*policy.Peer           `json:"trust,omitempty"`
	Audit   []auditEntry             `json:"audit,omitempty"`
	Outbox  map[string][]spool.Entry `json:"outbox,omitempty"`
	Knocks  []pair.PendingKnock      `json:"knocks,omitempty"`
}

// Status is a snapshot of the daemon, for `mesh status` and `mesh doctor`.
type Status struct {
	Name    string `json:"name"`
	Mesh    string `json:"mesh"`
	Agent   string `json:"agent,omitempty"`
	Adapter string `json:"adapter"`
	Blob    string `json:"blob,omitempty"`
	HubUp   bool   `json:"hub_up"`
	Peers   int    `json:"peers"`
	Online  int    `json:"online"`
	Uptime  string `json:"uptime"`
	PID     int    `json:"pid"`
	Version string `json:"version,omitempty"`

	// Key is this node's own public key, so `mesh id` can show a fingerprint
	// for someone to read out to whoever is adding them.
	Key string `json:"key,omitempty"`

	// Relay is the relay this node is reachable through. Empty means no peer
	// can open a connection to it, whatever else looks healthy.
	Relay string `json:"relay,omitempty"`
}

// ServeCtl accepts local CLI connections until the node closes.
func (n *Node) ServeCtl(ln net.Listener) {
	for {
		c, err := ln.Accept()
		if err != nil {
			if n.ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			// Transient accept error (e.g. EMFILE): pause briefly and keep serving.
			select {
			case <-n.closed:
				return
			case <-time.After(50 * time.Millisecond):
			}
			continue
		}
		go n.serveCtlConn(c)
	}
}

func (n *Node) serveCtlConn(c net.Conn) {
	defer c.Close()
	r := bufio.NewReaderSize(c, 16*1024)
	enc := json.NewEncoder(c)

	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	var req CtlReq
	if err := wire.ReadJSONLine(r, wire.MaxFrameBytes, &req); err != nil {
		return
	}
	_ = c.SetReadDeadline(time.Time{})

	fail := func(err error) { _ = enc.Encode(CtlResp{Kind: "error", Error: err.Error()}) }

	ctx := n.ctx
	var cancel context.CancelFunc
	if req.TimeoutSec > 0 {
		ctx, cancel = context.WithTimeout(ctx, time.Duration(req.TimeoutSec)*time.Second)
	} else {
		ctx, cancel = context.WithCancel(ctx)
	}
	defer cancel()

	switch req.Op {
	case "status":
		_ = enc.Encode(CtlResp{Kind: "ok", Status: n.status()})
	case "trust":
		_ = enc.Encode(CtlResp{Kind: "ok", Trust: n.policy.All()})
	case "audit":
		_ = enc.Encode(CtlResp{Kind: "ok", Audit: n.Audit(req.Limit)})
	case "allow", "deny", "block", "unblock", "verify", "forget":
		if req.To == "" {
			fail(fmt.Errorf("which peer?"))
			return
		}
		var err error
		switch req.Op {
		case "allow":
			if req.To == "--all" {
				count := n.policy.AllowAllKnown()
				_ = enc.Encode(CtlResp{Kind: "ok",
					Body:  fmt.Sprintf("allowed %d peer(s) to ask this node to work", count),
					Trust: n.policy.All()})
				return
			}
			err = n.policy.SetMayAsk(req.To, true)
			if err == nil {
				_ = n.policy.PinKey(req.To, n.peerKey(req.To))
			}
		case "deny":
			err = n.policy.SetMayAsk(req.To, false)
			if err == nil {
				_ = n.policy.PinKey(req.To, n.peerKey(req.To))
			}
		case "block":
			err = n.policy.SetBlocked(req.To, true)
			if err == nil {
				_ = n.policy.PinKey(req.To, n.peerKey(req.To))
			}
		case "unblock":
			err = n.policy.SetBlocked(req.To, false)
		case "verify":
			err = n.policy.SetVerified(req.To, n.peerKey(req.To))
		case "forget":
			err = n.policy.Forget(req.To)
			n.ForgetPeer(req.To)
		}
		if err != nil {
			fail(err)
			return
		}
		_ = enc.Encode(CtlResp{Kind: "ok", Body: req.Op + " " + req.To, Trust: n.policy.All()})
	case "peers":
		_ = enc.Encode(CtlResp{Kind: "ok", Peers: n.Peers()})
	case "inbox":
		_ = enc.Encode(CtlResp{Kind: "ok", Msgs: n.Inbox(req.Limit, req.Incoming)})
	case "outbox":
		box, err := n.Outbox()
		if err != nil {
			fail(err)
			return
		}
		_ = enc.Encode(CtlResp{Kind: "ok", Outbox: box})
	case "outbox-drop":
		dropped, err := n.DropQueued(req.To, req.ID)
		if err != nil {
			fail(err)
			return
		}
		_ = enc.Encode(CtlResp{Kind: "ok", Body: strconv.Itoa(dropped)})
	case "wait":
		// Subscribe before checking parked/unread messages so nothing arriving
		// in the window between the check and the select can be missed.
		ch, release := n.Subscribe()
		defer release()

		// Detect client disconnect (e.g. Ctrl+C or a harness killing background
		// tasks at a turn boundary) so we never leak zombie waiters or advance
		// the read cursor for a dead connection.
		clientGone := make(chan struct{})
		go func() {
			var b [1]byte
			_, _ = r.Read(b[:])
			close(clientGone)
		}()

		// Anything already parked counts as having arrived: a peer blocked on
		// us right now is more urgent than the next message.
		if n.mailbox != nil {
			if q := n.mailbox.Waiting(); len(q) > 0 && req.ID == "" {
				_ = enc.Encode(CtlResp{Kind: "ok", Msgs: n.recent(q)})
				return
			}
		}
		missed := n.Unread()
		if req.ID != "" {
			missed = n.since(req.ID)
		}
		if len(missed) > 0 {
			if err := enc.Encode(CtlResp{Kind: "ok", Msgs: missed}); err == nil {
				n.setReadCursor(missed[len(missed)-1].ID)
			}
			return
		}
		select {
		case e := <-ch:
			if err := enc.Encode(CtlResp{Kind: "ok", Msgs: []wire.Envelope{e}}); err == nil {
				n.setReadCursor(e.ID)
			}
		case <-clientGone:
			return
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				_ = enc.Encode(CtlResp{Kind: "timeout", Error: ErrWaitTimeout.Error()})
			} else {
				_ = enc.Encode(CtlResp{Kind: "error", Error: "daemon shutting down"})
			}
		}
	case "waiting":
		if n.mailbox == nil {
			fail(fmt.Errorf("%s answers with an exec adapter, so nothing waits for a human", n.cfg.Name))
			return
		}
		_ = enc.Encode(CtlResp{Kind: "ok", Waiting: n.mailbox.Waiting()})
	case "reply":
		if n.mailbox == nil {
			fail(fmt.Errorf("%s answers with an exec adapter; there is nothing to reply to", n.cfg.Name))
			return
		}
		if err := n.mailbox.Reply(req.ID, req.Body); err != nil {
			fail(err)
			return
		}
		_ = enc.Encode(CtlResp{Kind: "ok", Body: "answered " + req.ID})
	case "tell":
		queued, err := n.TellWithFiles(ctx, req.To, req.Body, req.Thread, req.Files)
		if err != nil {
			fail(err)
			return
		}
		if queued {
			_ = enc.Encode(CtlResp{Kind: "ok", Body: "queued for " + req.To + " -- it is not reachable; `mesh outbox` shows what is waiting"})
			return
		}
		_ = enc.Encode(CtlResp{Kind: "ok", Body: "delivered to " + req.To})
	case "ask":
		answer, err := n.AskWithFiles(ctx, req.To, req.Body, req.Thread, req.Files, func(chunk string) {
			_ = enc.Encode(CtlResp{Kind: "chunk", Body: chunk})
		})
		if err != nil {
			fail(err)
			return
		}
		_ = enc.Encode(CtlResp{Kind: "ok", Body: answer})
	case "ping":
		pr, err := n.Ping(ctx, req.To)
		if err != nil {
			fail(err)
			return
		}
		_ = enc.Encode(CtlResp{Kind: "ok", Ping: &pr})
	case "knocks":
		_ = enc.Encode(CtlResp{Kind: "ok", Knocks: n.PendingKnocks()})
	case "approve":
		pk, err := n.ApproveKnock(req.ID)
		if err != nil {
			fail(err)
			return
		}
		_ = enc.Encode(CtlResp{Kind: "ok", Body: fmt.Sprintf("approved %s (%s, code %s)", pk.Name, pk.Host, pk.Code)})
	case "deny-knock":
		pk, err := n.DenyKnock(req.ID)
		if err != nil {
			fail(err)
			return
		}
		_ = enc.Encode(CtlResp{Kind: "ok", Body: fmt.Sprintf("denied %s (%s, code %s)", pk.Name, pk.Host, pk.Code)})
	case "stop":
		_ = enc.Encode(CtlResp{Kind: "ok", Body: "stopping " + n.cfg.Name})
		go func() { time.Sleep(100 * time.Millisecond); n.requestExit(0) }()
	default:
		fail(fmt.Errorf("this daemon does not know the command %q -- it is probably older than your `mesh` binary. Restart it with `mesh down --name %s && mesh up --name %s`", req.Op, n.cfg.Name, n.cfg.Name))
	}
}

func (n *Node) status() *Status {
	peers := n.Peers()
	online := 0
	for _, p := range peers {
		if p.Online {
			online++
		}
	}
	blob := ""
	if n.srv != nil {
		blob = string(n.srv.ConnBlob())
	}
	return &Status{
		Key:   ident.PubText(n.id.Server.Public()),
		Relay: n.RelayHome(),
		Name:  n.cfg.Name, Mesh: n.mesh.Name, Agent: n.cfg.Agent,
		Adapter: n.ad.Kind(), Blob: blob, HubUp: n.HubUp(),
		Peers: len(peers), Online: online,
		Uptime: time.Since(n.started).Round(time.Second).String(), PID: os.Getpid(),
		Version: n.version,
	}
}

// ---------- client side ----------

// Ctl is a connection from the CLI to a running daemon.
type Ctl struct{ name string }

// Dial checks that a daemon for name is listening.
func Dial(name string) (*Ctl, error) {
	c, err := dialControl(name, 2*time.Second)
	if err != nil {
		return nil, fmt.Errorf("no mesh daemon is running for %q -- start one with `mesh up --name %s`", name, name)
	}
	c.Close()
	return &Ctl{name: name}, nil
}

// Do sends one command and returns the terminal frame, passing any streamed
// progress to onChunk.
func (x *Ctl) Do(req CtlReq, onChunk func(string)) (CtlResp, error) {
	var zero CtlResp
	c, err := dialControl(x.name, 5*time.Second)
	if err != nil {
		return zero, fmt.Errorf("no mesh daemon is running for %q -- start one with `mesh up --name %s`", x.name, x.name)
	}
	defer c.Close()
	if err := json.NewEncoder(c).Encode(req); err != nil {
		return zero, err
	}
	dec := json.NewDecoder(c)
	for {
		var resp CtlResp
		if err := dec.Decode(&resp); err != nil {
			return zero, fmt.Errorf("the daemon closed the connection without answering")
		}
		if resp.Kind == "chunk" {
			if onChunk != nil {
				onChunk(resp.Body)
			}
			continue
		}
		if resp.Kind == "timeout" {
			return resp, ErrWaitTimeout
		}
		if resp.Kind == "error" {
			return resp, fmt.Errorf("%s", resp.Error)
		}
		return resp, nil
	}
}
