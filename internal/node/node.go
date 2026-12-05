// Package node implements the per-agent daemon: tailcat tunnel, roster cache,
// inbox/audit logs, offline spool, and Unix control socket.
package node

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"sort"
	"sync"
	"time"

	"github.com/tailscale/tailcat"
	"github.com/xuy/agent-mesh/internal/adapter"
	"github.com/xuy/agent-mesh/internal/config"
	"github.com/xuy/agent-mesh/internal/hub"
	"github.com/xuy/agent-mesh/internal/ident"
	"github.com/xuy/agent-mesh/internal/pair"
	"github.com/xuy/agent-mesh/internal/policy"
	"github.com/xuy/agent-mesh/internal/spool"
	"github.com/xuy/agent-mesh/internal/wire"
	"tailscale.com/tailcfg"
)

// firstMessageTimeout is how long an accepted connection may stay silent
// before it is dropped.
const firstMessageTimeout = 30 * time.Second

// maxAskDuration caps how long a peer's deadline can keep an ask alive.
const maxAskDuration = time.Hour

// maxSeenIDs bounds the duplicate-tell deduplication cache.
const maxSeenIDs = 4096

const (
	hubKeepalive      = 15 * time.Second
	hubSilenceTimeout = 45 * time.Second // 2 missed pings
)

// Node is a running agent on the mesh.
type Node struct {
	cfg     config.Node
	mesh    config.Mesh
	id      *ident.Identity
	logf    func(string, ...any)
	version string

	srv     *tailcat.Server
	ad      adapter.Adapter
	mailbox *adapter.Mailbox // set when the adapter parks questions for `mesh reply`

	// coord is set when this node also runs the mesh's control plane inside
	// its own daemon, which is the default for the first node in a mesh.
	coord        *hub.Hub
	releaseLocal func()
	knocks       *pair.KnockListener

	// policy decides which peers this node deals with and what they may make
	// it do. Consulted per message, so blocking takes effect immediately
	// rather than at the next restart.
	policy    *policy.Store
	policyErr error

	mu        sync.Mutex
	roster    map[string]ident.Info  // by name, excluding self
	byAddr    map[netip.Addr]string  // caller tunnel address -> name
	clients   map[string]*peerClient // dialed peers, kept warm
	hubUp     bool
	hubConn   net.Conn        // the live control-plane connection, closed on shutdown
	hubClient *tailcat.Client // reused when dialing the coordinator on wire.Port
	started   time.Time

	rosterSaveMu sync.Mutex

	// spool holds tells for peers that are not reachable, so a message survives
	// the restart that is the usual reason a peer is missing.
	spool    *spool.Spool
	flushMu  sync.Mutex
	flushing map[string]bool

	seenMu    sync.Mutex
	seen      map[string]struct{}
	seenOrder []string

	inboxMu   sync.Mutex
	ctx       context.Context
	cancel    context.CancelFunc
	closed    chan struct{}
	closeOnce sync.Once
	exitCh    chan int
	exitOnce  sync.Once

	// waiters are blocked `mesh wait` calls. An agent that is not polling has
	// no other way to learn a message arrived, and polling is exactly what
	// this whole project exists to stop people doing.
	waitersMu sync.Mutex
	waiters   map[chan wire.Envelope]struct{}
}

// SetVersion records the build version reported by `mesh status` and `mesh doctor`.
func (n *Node) SetVersion(v string) { n.version = v }

// Exit returns a channel that receives an exit code when the node requests a
// clean daemon shutdown (via `mesh down` or relay loss).
func (n *Node) Exit() <-chan int { return n.exitCh }

func (n *Node) requestExit(code int) {
	n.exitOnce.Do(func() {
		n.exitCh <- code
	})
	_ = n.Close()
}

// Subscribe returns a channel that receives inbound messages until release is
// called. The channel is buffered and dropped on overflow: a slow watcher must
// not be able to block the node from answering its peers.
func (n *Node) Subscribe() (<-chan wire.Envelope, func()) {
	ch := make(chan wire.Envelope, 16)
	n.waitersMu.Lock()
	if n.waiters == nil {
		n.waiters = map[chan wire.Envelope]struct{}{}
	}
	n.waiters[ch] = struct{}{}
	n.waitersMu.Unlock()
	return ch, func() {
		n.waitersMu.Lock()
		delete(n.waiters, ch)
		n.waitersMu.Unlock()
	}
}

func (n *Node) notifyWaiters(e wire.Envelope) {
	n.waitersMu.Lock()
	defer n.waitersMu.Unlock()
	for ch := range n.waiters {
		select {
		case ch <- e:
		default:
		}
	}
}

type peerClient struct {
	blob    string
	started time.Time
	cl      *tailcat.Client
}

// New builds a node from its settings and identity.
func New(cfg config.Node, m config.Mesh, id *ident.Identity, logf func(string, ...any)) *Node {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	ctx, cancel := context.WithCancel(context.Background())
	n := &Node{
		cfg: cfg, mesh: m, id: id, logf: logf,
		roster: map[string]ident.Info{}, byAddr: map[netip.Addr]string{},
		clients: map[string]*peerClient{}, seen: map[string]struct{}{},
		ctx: ctx, cancel: cancel, closed: make(chan struct{}),
		exitCh: make(chan int, 1),
	}
	switch {
	case cfg.Adapter == "exec" && cfg.Exec != "":
		n.ad = &adapter.Exec{Cmd: cfg.Exec}
	case cfg.Adapter == "webhook" && cfg.WebhookURL != "":
		n.ad = &adapter.Webhook{
			URL: cfg.WebhookURL, Header: cfg.WebhookHeader,
			Async: cfg.WebhookAsync, Box: adapter.NewMailbox(),
		}
	case cfg.Adapter == "notify":
		n.ad = &adapter.Notify{Cmd: cfg.Exec, Box: adapter.NewMailbox()}
	default:
		n.mailbox = adapter.NewMailbox()
		n.ad = n.mailbox
	}
	// Several modes deliver the question somewhere and still expect a human or
	// an agent to answer with `mesh reply`, so find the parking area wherever
	// it lives rather than special-casing each one.
	if p, ok := n.ad.(interface{ Mailbox() *adapter.Mailbox }); ok && n.mailbox == nil {
		n.mailbox = p.Mailbox()
	}

	// A node whose "work" is running a command or waking a live agent starts
	// closed: a peer that has never been vouched for should have to be let in
	// before it can execute anything. A node whose work is showing a human a
	// question starts open, because the human is the check.
	openByDefault := n.ad.Kind() == "mailbox" || n.ad.Kind() == "notify"
	pol, err := policy.Load(config.PeersPath(cfg.Name), openByDefault, cfg.RatePerMinute)
	if err != nil {
		// Fail closed in Start() rather than silently dropping blocks and
		// pinned keys when an existing peers.json is corrupt or unreadable.
		n.policyErr = fmt.Errorf("reading peer policy: %w", err)
		pol, _ = policy.Load("", false, cfg.RatePerMinute)
	}
	n.policy = pol

	// A node with nowhere to spool still works; it just fails a tell to an
	// absent peer the way it always did, which is a worse outcome than
	// queueing but a better one than refusing to start.
	if cfg.Name != "" {
		sp, err := spool.Open(config.SpoolDir(cfg.Name), 0)
		if err != nil {
			logf("opening the outbox: %v (messages to absent peers will fail rather than queue)", err)
		} else {
			n.spool = sp
		}
	}
	return n
}

// Outbox reports what is waiting for each peer, so `mesh outbox` can show it.
func (n *Node) Outbox() (map[string][]spool.Entry, error) {
	if n.spool == nil {
		return nil, nil
	}
	peers, err := n.spool.Peers()
	if err != nil {
		return nil, err
	}
	out := map[string][]spool.Entry{}
	for _, p := range peers {
		q, err := n.spool.Pending(p)
		if err != nil {
			return nil, err
		}
		if len(q) > 0 {
			out[p] = q
		}
	}
	return out, nil
}

// DropQueued removes queued messages for a peer: one of them if id is given,
// all of them otherwise.
func (n *Node) DropQueued(peer, id string) (int, error) {
	if n.spool == nil {
		return 0, nil
	}
	return n.spool.Drop(peer, id)
}

// retryQueued drains the outbox for peers that are up, on a slow timer.
//
// The roster is the fast path and covers a peer coming back. This covers the
// case it cannot: a message queued because the tunnel failed while the peer was
// already online has no transition coming, so without a timer it would wait for
// a roster change that may never happen.
func (n *Node) retryQueued() {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-n.closed:
			return
		case <-t.C:
			if n.spool == nil {
				continue
			}
			peers, err := n.spool.Peers()
			if err != nil {
				continue
			}
			for _, p := range peers {
				if i, ok := n.peer(p); ok && i.Online {
					n.flushSpool(p)
				}
			}
		}
	}
}

// flushSpool delivers what is queued for a peer that has just come back.
func (n *Node) flushSpool(peer string) {
	if n.spool == nil {
		return
	}
	// One flush per peer at a time. Roster updates and the retry loop both
	// trigger this, and two of them interleaving would deliver out of order.
	n.flushMu.Lock()
	if n.flushing == nil {
		n.flushing = map[string]bool{}
	}
	if n.flushing[peer] {
		n.flushMu.Unlock()
		return
	}
	n.flushing[peer] = true
	n.flushMu.Unlock()
	defer func() {
		n.flushMu.Lock()
		delete(n.flushing, peer)
		n.flushMu.Unlock()
	}()

	q, err := n.spool.Pending(peer)
	if err != nil || len(q) == 0 {
		return
	}
	// Do not dial a peer the roster says is down. Startup restores the cached
	// roster before the coordinator has said who is actually up, so without
	// this every offline peer with a queue costs a full dial timeout for
	// nothing.
	if i, ok := n.peer(peer); !ok || !i.Online {
		return
	}
	ctx, cancel := context.WithTimeout(n.ctx, 2*time.Minute)
	defer cancel()
	sent, err := n.spool.Flush(peer, func(env wire.Envelope) error {
		// The envelope is delivered as it was written -- same ID, so a
		// redelivery after a crash is a duplicate the receiver can drop, and
		// same TS, so the receiver can see it was delayed rather than late.
		derr := n.deliverTell(ctx, peer, env, nil, false)
		var refused refusedError
		if errors.As(derr, &refused) {
			// A deliberate refusal will not become an acceptance on retry;
			// drop it so newer queued messages behind it are not blocked forever.
			n.logf("dropping queued message %s for %s: %v", env.ID, peer, refused)
			return spool.ErrDrop
		}
		return derr
	})
	if sent > 0 {
		n.logf("delivered %d queued message(s) to %s", sent, peer)
	}
	if err != nil {
		rem, _ := n.spool.Pending(peer)
		n.logf("%d message(s) still waiting for %s: %v", len(rem), peer, err)
	}
}

// Adapter reports how this node answers questions.
func (n *Node) Adapter() adapter.Adapter { return n.ad }

// Mailbox returns the mailbox adapter, or nil if this node answers by exec.
func (n *Node) Mailbox() *adapter.Mailbox { return n.mailbox }

// Start brings up the node's tunnel and begins serving peers.
func (n *Node) Start() error {
	if n.policyErr != nil {
		return n.policyErr
	}
	n.started = time.Now()
	if n.mesh.Coordinator == n.cfg.Name && n.cfg.Name != "" {
		n.coord = hub.New(n.mesh, n.logf)
		if err := n.coord.LoadClaims(); err != nil {
			return fmt.Errorf("loading hub claims: %w", err)
		}
	}
	n.seedSeenFromInbox()
	n.pinRegion()
	n.srv = &tailcat.Server{
		Key:      n.id.Server,
		RegionID: tailcfg.DERPRegionID(n.cfg.Region),
		Logf:     func(string, ...any) {},
		OnTCP: func(port uint16) func(net.Conn) {
			switch port {
			case wire.Port:
				return n.serveTunnel
			case wire.HubPort:
				if n.coord != nil {
					return n.coord.Handle
				}
			}
			return nil
		},
	}
	// Populate cached peers and the tunnel allowlist before accepting tunnels
	// so plain nodes never start with an empty (allow-everything) allowlist.
	n.loadRoster()
	if err := n.srv.Start(); err != nil {
		return fmt.Errorf("starting tunnel: %w", err)
	}

	if n.coord != nil {
		// The coordinator's own address is the mesh's bootstrap address, so
		// publish it before anyone tries to join.
		blob := config.PublicAddr(string(n.srv.ConnBlob()), n.cfg.Region)
		if n.mesh.Hub != blob {
			n.mesh.Hub = blob
			if err := n.mesh.Save(); err != nil {
				_ = n.srv.Close()
				return fmt.Errorf("publishing the mesh address: %w", err)
			}
		}
		release, err := n.coord.RegisterLocal(n.Info(), n.applyRoster)
		if err != nil {
			_ = n.srv.Close()
			return fmt.Errorf("registering with our own control plane: %w", err)
		}
		n.releaseLocal = release
		n.mu.Lock()
		n.hubUp = true
		n.mu.Unlock()
		n.logf("%s is the coordinator for mesh %q", n.cfg.Name, n.mesh.Name)
		if kl, kerr := pair.ListenKnock(n.mesh, n.logf, func(pk pair.PendingKnock) {
			msg := fmt.Sprintf("%s (%s) wants to join mesh %q -- check code %s; run: mesh approve %s",
				pk.Name, pk.Host, n.mesh.Name, pk.Code, pk.Code)
			n.logf("%s", msg)
			n.notifyWaiters(wire.Envelope{
				ID: wire.NewID(), From: "mesh", To: n.cfg.Name,
				Kind: wire.KindTell, Body: msg, TS: time.Now().UTC(),
			})
		}); kerr != nil {
			n.logf("lan knock listener unavailable: %v", kerr)
		} else {
			n.knocks = kl
		}
	} else {
		go n.registrar()
	}
	go n.watchRelay()
	go n.retryQueued()
	return nil
}

// RelayHome reports which relay this node is reachable through, or "" if it
// currently has none -- meaning nothing on the mesh can open a connection to
// it, however healthy it looks from the machine it runs on.
func (n *Node) RelayHome() string {
	if n.srv == nil {
		return ""
	}
	st := n.srv.Status()
	if st == nil || st.Self == nil {
		return ""
	}
	return st.Self.Relay
}

// watchRelay notices when this node has fallen off the mesh.
//
// There is no supported way to re-home the server in place, so the honest
// recovery is to exit and let the service manager start a fresh one.
func (n *Node) watchRelay() {
	const (
		checkEvery = 30 * time.Second
		giveUp     = 2 * time.Minute
	)
	lost := time.Time{}
	t := time.NewTicker(checkEvery)
	defer t.Stop()
	for {
		select {
		case <-n.closed:
			return
		case <-t.C:
		}
		if n.RelayHome() != "" {
			if !lost.IsZero() {
				n.logf("relay home is back")
				lost = time.Time{}
			}
			continue
		}
		if lost.IsZero() {
			lost = time.Now()
			n.logf("this node has no relay home: no peer can reach it right now")
			continue
		}
		if time.Since(lost) >= giveUp {
			n.logf("still no relay home after %s -- exiting so the service manager can start a fresh tunnel", giveUp)
			n.requestExit(1)
			return
		}
	}
}

// pinRegion chooses this node's relay once and remembers it, so the node's
// address is the same every time it starts.
func (n *Node) pinRegion() {
	if n.cfg.Region != 0 {
		return
	}
	ctx, cancel := context.WithTimeout(n.ctx, 30*time.Second)
	defer cancel()
	region, err := config.PickRegion(ctx)
	if err != nil || region == 0 {
		n.logf("could not choose a relay to pin (%v); this node's address may change when it restarts", err)
		return
	}
	n.cfg.Region = region
	if err := n.cfg.Save(); err != nil {
		n.logf("pinning relay region: %v", err)
	}
}

// Close shuts the node down cleanly. Safe to call multiple times concurrently.
func (n *Node) Close() error {
	var closeErr error
	n.closeOnce.Do(func() {
		n.cancel()
		close(n.closed)

		if n.releaseLocal != nil {
			n.releaseLocal()
		}
		if n.knocks != nil {
			n.knocks.Close()
		}
		if n.coord != nil {
			_ = n.coord.Close()
		}
		n.mu.Lock()
		clients := n.clients
		n.clients = map[string]*peerClient{}
		hubConn := n.hubConn
		n.hubConn = nil
		hubClient := n.hubClient
		n.hubClient = nil
		n.mu.Unlock()

		for _, pc := range clients {
			if pc.cl != hubClient {
				pc.cl.Close()
			}
		}
		if hubConn != nil {
			// Let the hub free our name immediately instead of waiting out its
			// liveness timeout.
			hubConn.Close()
		}
		if n.srv != nil {
			// The whole TCP stack lives in this process, so tearing it down
			// with segments still in flight loses them.
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			n.srv.DrainTCP(ctx)
			cancel()
			closeErr = n.srv.Close()
		}
	})
	return closeErr
}

// Info is this node's roster entry.
func (n *Node) Info() ident.Info {
	blob := ""
	if n.srv != nil {
		blob = string(n.srv.ConnBlob())
	}
	kinds := n.cfg.Kinds
	if len(kinds) == 0 {
		kinds = []string{"ask", "tell"}
	}
	return ident.Info{
		Name:      n.cfg.Name,
		Mesh:      n.mesh.Name,
		Blob:      blob,
		ServerPub: ident.PubText(n.id.Server.Public()),
		ClientPub: ident.PubText(n.id.Client.Public()),
		Agent:     n.cfg.Agent,
		Kinds:     append(append([]string{}, kinds...), n.ad.Kind()),
		Note:      n.cfg.Note,
		Started:   n.started.UTC(),
		Seen:      time.Now().UTC(),
		Online:    true,
	}
}

// Peers returns the current roster, self excluded.
func (n *Node) Peers() []ident.Info {
	n.mu.Lock()
	defer n.mu.Unlock()
	out := make([]ident.Info, 0, len(n.roster))
	for _, i := range n.roster {
		out = append(out, i)
	}
	return out
}

// PendingKnocks returns LAN machines currently waiting for approval to join.
func (n *Node) PendingKnocks() []pair.PendingKnock {
	if n.knocks == nil {
		return nil
	}
	return n.knocks.Pending()
}

// ApproveKnock admits a pending LAN joiner matching the 4-digit check code.
func (n *Node) ApproveKnock(code string) (pair.PendingKnock, error) {
	if n.knocks == nil {
		return pair.PendingKnock{}, fmt.Errorf("this node is not the mesh coordinator")
	}
	return n.knocks.Approve(code)
}

// DenyKnock rejects a pending LAN joiner matching the 4-digit check code.
func (n *Node) DenyKnock(code string) (pair.PendingKnock, error) {
	if n.knocks == nil {
		return pair.PendingKnock{}, fmt.Errorf("this node is not the mesh coordinator")
	}
	return n.knocks.Deny(code)
}

// HubUp reports whether the control-plane connection is currently up. The mesh
// keeps working while it is down; only discovery stalls.
func (n *Node) HubUp() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.hubUp
}

// ---------- deduplication ----------

func (n *Node) seedSeenFromInbox() {
	for _, e := range n.Inbox(maxSeenIDs, true) {
		if e.Kind == wire.KindTell && e.From != "" && e.ID != "" {
			n.markSeenTell(e.From, e.ID)
		}
	}
}

func (n *Node) isSeenTell(from, id string) bool {
	key := from + "\x00" + id
	n.seenMu.Lock()
	_, ok := n.seen[key]
	n.seenMu.Unlock()
	return ok
}

func (n *Node) markSeenTell(from, id string) {
	key := from + "\x00" + id
	n.seenMu.Lock()
	defer n.seenMu.Unlock()
	if _, ok := n.seen[key]; ok {
		return
	}
	if len(n.seenOrder) >= maxSeenIDs {
		evict := n.seenOrder[0]
		n.seenOrder = n.seenOrder[1:]
		delete(n.seen, evict)
	}
	n.seen[key] = struct{}{}
	n.seenOrder = append(n.seenOrder, key)
}

// ---------- serving ----------

// serveTunnel handles one inbound connection from a peer.
func (n *Node) serveTunnel(c net.Conn) {
	defer c.Close()
	wc := wire.NewConn(c)

	// A caller that connects and then says nothing must not hold a goroutine
	// open indefinitely. The deadline is extended once a real message arrives.
	_ = wc.SetDeadline(time.Now().Add(firstMessageTimeout))

	// Attribution: the connection's remote address is derived from the
	// caller's node key, so it names the caller. WireGuard already refused
	// anyone not on the allowlist, so this only picks which allowed peer it is.
	caller, ok := n.peerAt(remoteAddr(c))
	if !ok {
		_ = wc.Send(wire.Envelope{Kind: wire.KindError, Body: n.cfg.Name + " does not know you. If you are on this mesh, its coordinator may have just restarted; try again in a minute."})
		return
	}

	e, err := wc.Recv()
	if err != nil {
		return
	}
	if e.From != "" && e.From != caller {
		n.logf("rejecting message claiming to be from %q on %s's connection", e.From, caller)
		_ = wc.Send(wire.Envelope{Corr: e.ID, Kind: wire.KindError, Body: "sender name does not match your key"})
		return
	}
	e.From = caller

	if !wire.ValidID(e.ID) {
		_ = wc.Send(wire.Envelope{Kind: wire.KindError, Body: "invalid or missing message id"})
		return
	}
	if e.Kind != wire.KindTell && e.Kind != wire.KindAsk {
		_ = wc.Send(wire.Envelope{Corr: e.ID, Kind: wire.KindError, Body: "unsupported kind " + string(e.Kind)})
		return
	}

	// Authority is decided before anything is spent on the message, and per
	// message rather than per connection: a peer blocked a moment ago must not
	// get one more request in on a tunnel it already had -- and must not be
	// able to make this node write a hundred megabytes to disk on the way to
	// being refused.
	serverKey, clientKey := n.peerKeys(caller)
	d := n.policy.CheckKeys(caller, serverKey, clientKey, e.Kind == wire.KindAsk)
	if !d.Allowed {
		if !d.RateLimited {
			n.audit(e, "refused", d.Reason)
		}
		n.logf("refused %s from %s: %s", e.Kind, caller, d.Reason)
		_ = wc.Send(wire.Envelope{Corr: e.ID, From: n.cfg.Name, To: caller, Kind: wire.KindError, Body: d.Reason})
		return
	}

	// Duplicate tell redelivered after a crash or lost ACK: acknowledge without
	// re-recording or re-waking listeners.
	if e.Kind == wire.KindTell && len(e.Files) == 0 && n.isSeenTell(caller, e.ID) {
		_ = wc.Send(wire.Envelope{Corr: e.ID, From: n.cfg.Name, To: caller, Kind: wire.KindAck})
		return
	}

	if len(e.Files) > 0 {
		got, err := n.receiveFiles(wc, e.ID, e.Files)
		if err != nil {
			n.logf("attachment from %s failed: %v", caller, err)
			_ = wc.Send(wire.Envelope{Corr: e.ID, From: n.cfg.Name, To: caller, Kind: wire.KindError, Body: err.Error()})
			return
		}
		e.Files = got
	}

	// Clear the receive deadline now that all request frames have arrived.
	_ = wc.SetDeadline(time.Time{})

	n.audit(e, "accepted", "")
	if e.Kind == wire.KindTell {
		n.markSeenTell(caller, e.ID)
	}
	n.appendInbox(e)
	n.notifyWaiters(e)

	switch e.Kind {
	case wire.KindTell:
		_ = wc.Send(wire.Envelope{Corr: e.ID, From: n.cfg.Name, To: caller, Kind: wire.KindAck})
	case wire.KindAsk:
		n.answer(wc, e)
	}
}

func (n *Node) answer(wc *wire.Conn, e wire.Envelope) {
	now := time.Now()
	deadline := e.Deadline
	if deadline.IsZero() {
		deadline = now.Add(10 * time.Minute)
	}
	if maxDL := now.Add(maxAskDuration); deadline.After(maxDL) {
		deadline = maxDL
	}
	ctx, cancel := context.WithDeadline(n.ctx, deadline)
	defer cancel()

	emit := func(chunk string) error {
		return wc.Send(wire.Envelope{Corr: e.ID, From: n.cfg.Name, To: e.From, Kind: wire.KindChunk, Body: chunk})
	}
	answer, err := n.ad.Handle(ctx, adapter.Request{
		ID: e.ID, From: e.From, Thread: e.Thread, Body: e.Body, Files: e.Files,
	}, emit)
	out := wire.Envelope{Corr: e.ID, From: n.cfg.Name, To: e.From, Kind: wire.KindDone, Body: answer, TS: time.Now().UTC()}
	if err != nil {
		out.Kind = wire.KindError
		out.Body = err.Error()
	}
	_ = wc.Send(out)
	n.appendInbox(out)
}

// ---------- dialing ----------

// client returns a warm tunnel to a peer, dialing one if needed. Only the
// first message to a peer pays the DERP handshake.
func (n *Node) client(name string) (*tailcat.Client, ident.Info, error) {
	n.mu.Lock()
	info, ok := n.roster[name]
	if !ok {
		n.mu.Unlock()
		return nil, info, fmt.Errorf("no peer named %q on mesh %s (run `mesh peers` to see who is here)", name, n.mesh.Name)
	}
	// Reuse the live hub tailcat.Client when dialing the coordinator so two
	// clients sharing n.id.Client never evict each other on the same DERP relay.
	if n.hubClient != nil && n.hubUp && n.isCoordinator(info) {
		cl := n.hubClient
		n.mu.Unlock()
		return cl, info, nil
	}
	pc := n.clients[name]
	if pc != nil && pc.blob == info.Blob && pc.started.Equal(info.Started) {
		n.mu.Unlock()
		return pc.cl, info, nil
	}
	var stale *tailcat.Client
	if pc != nil {
		// Either the peer moved, or it restarted behind the same address.
		stale = pc.cl
	}
	cl := &tailcat.Client{
		Server: tailcat.ConnBlob(info.Blob),
		Key:    n.id.Client,
		Logf:   func(string, ...any) {},
	}
	n.clients[name] = &peerClient{blob: info.Blob, started: info.Started, cl: cl}
	n.mu.Unlock()

	if stale != nil {
		stale.Close()
	}
	return cl, info, nil
}

// dial opens a connection to a peer, retrying once with a fresh client.
func (n *Node) dial(ctx context.Context, to string, cl *tailcat.Client) (net.Conn, error) {
	c, err := cl.DialTCPPort(ctx, wire.Port)
	if err == nil {
		return c, nil
	}
	n.dropClientIf(to, cl)
	if ctx.Err() != nil {
		return nil, fmt.Errorf("cannot reach %s before the deadline: %w", to, err)
	}
	fresh, _, ferr := n.client(to)
	if ferr != nil {
		return nil, ferr
	}
	c, err = fresh.DialTCPPort(ctx, wire.Port)
	if err != nil {
		n.dropClientIf(to, fresh)
		return nil, fmt.Errorf("cannot reach %s (it may be offline or still starting; `mesh peers` shows who is up): %w", to, err)
	}
	return c, nil
}

// dropClientIf discards a cached tunnel only if it is still the failed client,
// so one goroutine's stale failure never closes another goroutine's healthy one.
func (n *Node) dropClientIf(name string, cl *tailcat.Client) {
	n.mu.Lock()
	if cl == n.hubClient {
		n.mu.Unlock()
		return
	}
	pc := n.clients[name]
	if pc == nil || pc.cl != cl {
		n.mu.Unlock()
		return
	}
	delete(n.clients, name)
	n.mu.Unlock()
	pc.cl.Close()
}

// Ask sends a question and waits for the answer, streaming progress to onChunk.
func (n *Node) Ask(ctx context.Context, to, body, thread string, onChunk func(string)) (string, error) {
	return n.AskWithFiles(ctx, to, body, thread, nil, onChunk)
}

// AskWithFiles is Ask with attachments.
func (n *Node) AskWithFiles(ctx context.Context, to, body, thread string, files []string, onChunk func(string)) (string, error) {
	attached, err := describeFiles(files)
	if err != nil {
		return "", err
	}
	cl, _, err := n.client(to)
	if err != nil {
		return "", err
	}
	c, err := n.dial(ctx, to, cl)
	if err != nil {
		return "", err
	}
	defer c.Close()
	wc := wire.NewConn(c)

	deadline, hasDeadline := ctx.Deadline()
	if !hasDeadline {
		deadline = time.Now().Add(10 * time.Minute)
	}
	_ = wc.SetDeadline(deadline)
	stopCancel := context.AfterFunc(ctx, func() { _ = wc.SetDeadline(time.Now()) })
	defer stopCancel()

	id := wire.NewID()
	req := wire.Envelope{ID: id, From: n.cfg.Name, To: to, Kind: wire.KindAsk, Thread: thread, Body: body, Deadline: deadline, TS: time.Now().UTC(), Files: stripPaths(attached)}
	if err := wc.Send(req); err != nil {
		return "", err
	}
	if err := sendFiles(wc, n.cfg.Name, to, id, attached); err != nil {
		return "", fmt.Errorf("sending attachments to %s: %w", to, err)
	}
	n.appendInbox(req)

	for {
		e, err := wc.Recv()
		if err != nil {
			if ctx.Err() != nil {
				return "", fmt.Errorf("%s did not answer before the deadline", to)
			}
			return "", fmt.Errorf("connection to %s ended without an answer: %w", to, err)
		}
		switch e.Kind {
		case wire.KindChunk:
			if onChunk != nil {
				onChunk(e.Body)
			}
		case wire.KindDone:
			n.appendInbox(e)
			return e.Body, nil
		case wire.KindError:
			n.appendInbox(e)
			return "", fmt.Errorf("%s: %s", to, e.Body)
		default:
			return "", fmt.Errorf("unexpected %q frame from %s", e.Kind, to)
		}
	}
}

// Tell delivers a message without waiting for an answer.
func (n *Node) Tell(ctx context.Context, to, body, thread string) (bool, error) {
	return n.TellWithFiles(ctx, to, body, thread, nil)
}

// refusedError is a refusal the peer produced deliberately -- blocked, not
// permitted, malformed. It is never queued: retrying it would mean waiting for
// a peer to change its mind, which is not what an outbox is for.
type refusedError struct{ err error }

func (e refusedError) Error() string { return e.err.Error() }
func (e refusedError) Unwrap() error { return e.err }

// TellWithFiles is Tell with attachments. It reports whether the message was
// queued rather than delivered.
func (n *Node) TellWithFiles(ctx context.Context, to, body, thread string, files []string) (bool, error) {
	attached, err := describeFiles(files)
	if err != nil {
		return false, err
	}
	req := wire.Envelope{ID: wire.NewID(), From: n.cfg.Name, To: to, Kind: wire.KindTell, Thread: thread, Body: body, TS: time.Now().UTC(), Files: stripPaths(attached)}

	info, known := n.peer(to)
	offline := known && !info.Online

	// A peer the roster shows as down is queued without dialling it: the dial
	// would spend the caller's whole deadline discovering what we already know.
	if offline && n.canQueue(to, attached) {
		return true, n.queue(to, req, spool.ReasonOffline)
	}

	if err := n.deliverTell(ctx, to, req, attached, true); err != nil {
		var refused refusedError
		if errors.As(err, &refused) || !known || !n.canQueue(to, attached) {
			return false, err
		}
		reason := spool.ReasonUnreachable
		if offline {
			reason = spool.ReasonOffline
		}
		if qerr := n.queue(to, req, reason); qerr != nil {
			return false, fmt.Errorf("%w (and it could not be queued: %v)", err, qerr)
		}
		return true, nil
	}
	return false, nil
}

// canQueue reports whether a message for this peer may be spooled at all.
func (n *Node) canQueue(to string, attached []wire.File) bool {
	return n.spool != nil && len(attached) == 0 && to != n.cfg.Name
}

func (n *Node) queue(to string, req wire.Envelope, reason string) error {
	if err := n.spool.Add(to, req, reason); err != nil {
		return err
	}
	n.appendInbox(req)
	n.logf("queued a message for %s (%s); it goes when the peer is back", to, reason)
	return nil
}

// peer returns what the roster currently says about a name.
func (n *Node) peer(name string) (ident.Info, bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	i, ok := n.roster[name]
	return i, ok
}

// deliverTell is the wire half of a tell, with no queueing in it.
func (n *Node) deliverTell(ctx context.Context, to string, req wire.Envelope, attached []wire.File, recordInbox bool) error {
	cl, _, err := n.client(to)
	if err != nil {
		return err
	}
	c, err := n.dial(ctx, to, cl)
	if err != nil {
		return err
	}
	defer c.Close()
	wc := wire.NewConn(c)
	if d, ok := ctx.Deadline(); ok {
		_ = wc.SetDeadline(d)
	} else {
		_ = wc.SetDeadline(time.Now().Add(2 * time.Minute))
	}
	stopCancel := context.AfterFunc(ctx, func() { _ = wc.SetDeadline(time.Now()) })
	defer stopCancel()

	if err := wc.Send(req); err != nil {
		return err
	}
	if err := sendFiles(wc, n.cfg.Name, to, req.ID, attached); err != nil {
		return fmt.Errorf("sending attachments to %s: %w", to, err)
	}
	e, err := wc.Recv()
	if err != nil {
		return fmt.Errorf("%s did not acknowledge: %w", to, err)
	}
	if e.Kind == wire.KindError {
		return refusedError{fmt.Errorf("%s: %s", to, e.Body)}
	}
	if e.Kind != wire.KindAck {
		return fmt.Errorf("%s answered with unexpected %q frame instead of ack", to, e.Kind)
	}
	if recordInbox {
		n.appendInbox(req)
	}
	return nil
}

// PingResult describes how a peer is currently reachable.
type PingResult struct {
	Peer    string        `json:"peer"`
	Latency time.Duration `json:"latency"`
	Path    string        `json:"path"` // "direct" or a DERP region
}

// Ping measures the path to a peer and reports whether it is direct or relayed.
func (n *Node) Ping(ctx context.Context, to string) (PingResult, error) {
	res := PingResult{Peer: to}
	cl, _, err := n.client(to)
	if err != nil {
		return res, err
	}
	start := time.Now()
	pr, err := cl.DiscoPing(ctx)
	if err != nil {
		n.dropClientIf(to, cl)
		return res, fmt.Errorf("cannot reach %s: %w", to, err)
	}
	res.Latency = time.Since(start)
	if pr.Endpoint != "" {
		res.Path = "direct " + pr.Endpoint
	} else if code := pr.DERPRegionCode; code != "" && !isAllDigits(code) {
		res.Path = "relayed via " + code
	} else {
		res.Path = "relayed"
	}
	return res, nil
}

func isAllDigits(s string) bool {
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return s != ""
}

// ---------- roster ----------

// isCoordinator reports whether a roster entry is the node whose address this
// mesh is joined through.
func (n *Node) isCoordinator(i ident.Info) bool {
	if n.mesh.Hub == "" || i.ServerPub == "" {
		return false
	}
	ci, err := tailcat.ParseConnBlob(tailcat.ConnBlob(n.mesh.Hub))
	if err != nil {
		return false
	}
	return ident.PubText(ci.ServerPublic.NodePublic) == i.ServerPub
}

// peerKey returns the server key the roster currently advertises for a peer.
func (n *Node) peerKey(name string) string {
	s, _ := n.peerKeys(name)
	return s
}

func (n *Node) peerKeys(name string) (serverPub, clientPub string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	i := n.roster[name]
	return i.ServerPub, i.ClientPub
}

// Policy exposes this node's peer decisions to the control socket.
func (n *Node) Policy() *policy.Store { return n.policy }

// rebuildByAddrLocked deterministically maps each peer's tunnel address to its
// name, preferring online entries if two entries ever share a ClientPub.
func (n *Node) rebuildByAddrLocked() {
	n.byAddr = map[netip.Addr]string{}
	names := make([]string, 0, len(n.roster))
	for name := range n.roster {
		names = append(names, name)
	}
	sort.Strings(names)
	// Offline first, then online overwrites any stale offline entry.
	for _, wantOnline := range []bool{false, true} {
		for _, name := range names {
			i := n.roster[name]
			if i.Online != wantOnline {
				continue
			}
			if a, err := i.ClientAddr(); err == nil {
				n.byAddr[a] = i.Name
			}
		}
	}
}

// ForgetPeer drops a peer from the roster as well as from the policy store.
func (n *Node) ForgetPeer(name string) {
	n.mu.Lock()
	delete(n.roster, name)
	n.rebuildByAddrLocked()
	remaining := make([]ident.Info, 0, len(n.roster))
	for _, i := range n.roster {
		remaining = append(remaining, i)
	}
	pc := n.clients[name]
	delete(n.clients, name)
	n.mu.Unlock()

	if pc != nil {
		pc.cl.Close()
	}
	n.persistRoster(remaining, true)
}

func (n *Node) peerAt(a netip.Addr) (string, bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	name, ok := n.byAddr[a]
	return name, ok
}

// allowlisting reports whether this node restricts tunnels to known peers.
func (n *Node) allowlisting() bool { return n.coord == nil }

// applyRoster merges a live roster push from the coordinator, widens the
// tunnel allowlist, persists the cache, and triggers spool drains.
func (n *Node) applyRoster(rs []ident.Info) {
	n.mergeRoster(rs, true)
}

// applyCachedRoster restores offline peers from disk at startup without
// marking them online, saving back to disk, or dialing them for spool drains.
func (n *Node) applyCachedRoster(rs []ident.Info) {
	n.mergeRoster(rs, false)
}

func (n *Node) mergeRoster(rs []ident.Info, live bool) {
	n.mu.Lock()
	next := map[string]ident.Info{}
	liveClientPubs := map[string]string{}
	var returned []string
	for _, i := range rs {
		if i.Name == n.cfg.Name || i.Name == "" {
			continue
		}
		i.Online = live
		if live {
			returned = append(returned, i.Name)
			if i.ClientPub != "" {
				liveClientPubs[i.ClientPub] = i.Name
			}
		}
		next[i.Name] = i
	}
	// Keep previously known peers marked offline across coordinator restarts,
	// unless a live peer has taken over that ClientPub.
	for name, prev := range n.roster {
		if _, present := next[name]; !present {
			if prev.ClientPub != "" {
				if owner, taken := liveClientPubs[prev.ClientPub]; taken && owner != name {
					continue
				}
			}
			prev.Online = false
			next[name] = prev
		}
	}
	n.roster = next
	n.rebuildByAddrLocked()
	names := make([]ident.Info, 0, len(n.roster))
	for _, i := range n.roster {
		names = append(names, i)
	}
	n.mu.Unlock()

	// Seed coordinator trust only when a single unambiguous entry matches the
	// mesh's Hub address.
	var coords []ident.Info
	for _, i := range names {
		if n.isCoordinator(i) {
			coords = append(coords, i)
		}
	}
	if len(coords) == 1 {
		_ = n.policy.SeedKeys(coords[0].Name, coords[0].ServerPub, coords[0].ClientPub, true)
	}

	if n.allowlisting() && n.srv != nil {
		for _, i := range names {
			if k, err := ident.ParsePub(i.ClientPub); err == nil {
				n.srv.AddAllowedClient(k)
			}
		}
	}
	if !live {
		return
	}
	n.saveRoster(names)

	// Off the caller's goroutine: this is the coordinator's roster update, and
	// a slow peer must not hold up applying the rest of the mesh.
	for _, name := range returned {
		go n.flushSpool(name)
	}
}

// saveRoster caches a non-empty roster so loadRoster can restore it on a start
// with no hub to ask.
func (n *Node) saveRoster(rs []ident.Info) {
	n.persistRoster(rs, false)
}

func (n *Node) persistRoster(rs []ident.Info, allowEmpty bool) {
	if len(rs) == 0 && !allowEmpty {
		return
	}
	n.rosterSaveMu.Lock()
	defer n.rosterSaveMu.Unlock()
	if len(rs) == 0 {
		_ = os.Remove(config.RosterPath(n.cfg.Name))
		return
	}
	if err := config.WriteJSON(config.RosterPath(n.cfg.Name), rs); err != nil {
		n.logf("caching roster: %v", err)
	}
}

// loadRoster restores the last known mesh from disk, so a node that starts
// while the hub is down can still reach the peers it already knew.
func (n *Node) loadRoster() {
	b, err := os.ReadFile(config.RosterPath(n.cfg.Name))
	if err != nil {
		return
	}
	var rs []ident.Info
	if json.Unmarshal(b, &rs) != nil {
		return
	}
	for i := range rs {
		rs[i].Online = false
	}
	n.applyCachedRoster(rs)
	n.logf("restored %d peers from cache", len(rs))
}

// registrar keeps one long-lived connection to the hub. Registration, liveness
// and roster delivery all ride on it, so presence is just whether it is open.
func (n *Node) registrar() {
	backoff := time.Second
	for {
		select {
		case <-n.closed:
			return
		default:
		}
		wasUp, err := n.registerOnce()
		if wasUp {
			backoff = time.Second
		}
		if err != nil {
			n.logf("hub: %v (retrying in %s)", err, backoff.Round(time.Second))
		}
		n.mu.Lock()
		n.hubUp = false
		n.mu.Unlock()

		select {
		case <-n.closed:
			return
		case <-time.After(backoff):
		}
		if backoff < 30*time.Second {
			backoff *= 2
		}
	}
}

func (n *Node) registerOnce() (bool, error) {
	if n.mesh.Hub == "" {
		return false, fmt.Errorf("this node has no hub configured")
	}
	cl := &tailcat.Client{
		Server: tailcat.ConnBlob(n.mesh.Hub),
		Key:    n.id.Client,
		Logf:   func(string, ...any) {},
	}
	defer cl.Close()

	ctx, cancel := context.WithTimeout(n.ctx, 45*time.Second)
	c, err := cl.DialTCPPort(ctx, wire.HubPort)
	cancel()
	if err != nil {
		return false, fmt.Errorf("cannot reach the hub: %w", err)
	}
	defer c.Close()

	n.mu.Lock()
	select {
	case <-n.closed:
		n.mu.Unlock()
		return false, nil
	default:
	}
	n.hubConn = c
	n.hubClient = cl
	n.mu.Unlock()
	defer func() {
		n.mu.Lock()
		if n.hubConn == c {
			n.hubConn = nil
		}
		if n.hubClient == cl {
			n.hubClient = nil
		}
		n.mu.Unlock()
	}()

	enc := json.NewEncoder(c)
	var writeMu sync.Mutex
	sendReq := func(req hub.Req) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		_ = c.SetWriteDeadline(time.Now().Add(10 * time.Second))
		return enc.Encode(req)
	}
	if err := sendReq(hub.Req{V: wire.Version, Op: "register", Join: n.mesh.Join, Node: n.Info()}); err != nil {
		return false, err
	}

	// Keepalive doubles as the hub's liveness signal for this node.
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		t := time.NewTicker(hubKeepalive)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-n.closed:
				return
			case <-t.C:
				_ = sendReq(hub.Req{V: wire.Version, Op: "ping", Join: n.mesh.Join})
			}
		}
	}()

	r := bufio.NewReaderSize(c, 32*1024)
	wasUp := false
	for {
		_ = c.SetReadDeadline(time.Now().Add(hubSilenceTimeout))
		var resp hub.Resp
		if err := wire.ReadJSONLine(r, wire.MaxFrameBytes, &resp); err != nil {
			return wasUp, fmt.Errorf("lost the hub connection: %w", err)
		}
		if resp.Error != "" {
			return wasUp, fmt.Errorf("%s", resp.Error)
		}
		if resp.Roster != nil {
			n.applyRoster(resp.Roster)
			n.mu.Lock()
			was := n.hubUp
			n.hubUp = true
			n.mu.Unlock()
			wasUp = true
			if !was {
				peersOnline := len(resp.Roster) - 1
				if peersOnline < 0 {
					peersOnline = 0
				}
				n.logf("registered with mesh %q; %d peer(s) online", resp.Mesh, peersOnline)
			}
		}
	}
}

func remoteAddr(c net.Conn) netip.Addr {
	if c.RemoteAddr() == nil {
		return netip.Addr{}
	}
	ap, err := netip.ParseAddrPort(c.RemoteAddr().String())
	if err != nil {
		return netip.Addr{}
	}
	return ap.Addr()
}
