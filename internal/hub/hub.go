// Package hub implements the mesh control plane.
//
// The hub is a phone book, not a switchboard: it resolves a name into a
// dialable address and tells every node who else exists, then gets out of the
// way. Agents talk to each other directly, peer to peer, and a mesh whose hub
// has died keeps working off each node's cached roster.
package hub

import (
	"bufio"
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"log"
	"maps"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/tailscale/tailcat"
	"github.com/xuy/agent-mesh/internal/config"
	"github.com/xuy/agent-mesh/internal/ident"
	"github.com/xuy/agent-mesh/internal/wire"
	"tailscale.com/tailcfg"
	"tailscale.com/types/key"
)

// Req is a control-plane request.
type Req struct {
	V    int        `json:"v"`
	Op   string     `json:"op"` // "register", "roster", "ping"
	Join string     `json:"join,omitempty"`
	Node ident.Info `json:"node,omitzero"`
}

// Resp is a control-plane response. The hub also pushes an unsolicited Resp
// carrying a fresh roster whenever membership changes.
type Resp struct {
	V      int          `json:"v"`
	OK     bool         `json:"ok"`
	Error  string       `json:"error,omitempty"`
	Mesh   string       `json:"mesh,omitempty"`
	Roster []ident.Info `json:"roster,omitempty"`
}

// sessionTimeout is how long the hub waits to hear from a node before treating
// it as gone. Nodes ping every 15s, so this tolerates two missed pings.
const sessionTimeout = 45 * time.Second

// writeTimeout bounds control-plane writes so a stalled peer cannot block the
// hub or pin a writer goroutine indefinitely.
const writeTimeout = 10 * time.Second

// claim binds a mesh name to both halves of a node's permanent identity.
//
// Binding both ServerPub and ClientPub is what prevents impersonation:
// WireGuard proves ClientPub on the inbound connection, while ServerPub is
// public in the roster. UnmarshalJSON accepts legacy plain-string ServerPub
// claims written by earlier versions and backfills ClientPub on reconnect.
type claim struct {
	ServerPub string `json:"server_pub"`
	ClientPub string `json:"client_pub,omitempty"`
}

func (c *claim) UnmarshalJSON(data []byte) error {
	var legacy string
	if err := json.Unmarshal(data, &legacy); err == nil {
		c.ServerPub = legacy
		c.ClientPub = ""
		return nil
	}
	type raw claim
	var r raw
	if err := json.Unmarshal(data, &r); err != nil {
		return err
	}
	*c = claim(r)
	return nil
}

// Hub is the running control plane.
type Hub struct {
	mesh config.Mesh
	logf func(string, ...any)

	mu       sync.Mutex
	claims   map[string]claim // name -> permanent identity, persisted
	sessions map[string]*session
	srv      *tailcat.Server
}

// session is one registered node. Remote sessions coalesce roster updates onto
// a 1-deep signal channel drained by a dedicated writer goroutine so a slow
// peer can never stall broadcasts or receive rosters out of order.
type session struct {
	info    ident.Info
	notify  func() // non-blocking signal for latest roster
	closeFn func() // closes underlying connection on eviction or shutdown
}

// New returns a hub for the given mesh.
func New(m config.Mesh, logf func(string, ...any)) *Hub {
	if logf == nil {
		logf = log.Printf
	}
	return &Hub{mesh: m, logf: logf, claims: map[string]claim{}, sessions: map[string]*session{}}
}

func claimsPath() string { return filepath.Join(config.HubDir(), "claims.json") }

// hubKey is the hub's persisted identity and relay choice.
//
// Both must survive a restart. A ConnBlob encodes the key *and* the DERP
// region, so a hub that regenerated either would invalidate every invite it
// had ever handed out -- the mesh's one bootstrap address would silently rot.
type hubKey struct {
	Key    string               `json:"key"`
	Region tailcfg.DERPRegionID `json:"region,omitempty"`
}

func keyPath() string { return filepath.Join(config.HubDir(), "hub.key") }

// StatePath is where a running hub records that it is up. A detached hub is
// otherwise silent, and its address is stable across restarts, so there is
// nothing else for a caller to poll.
func StatePath() string { return filepath.Join(config.HubDir(), "running.json") }

// State is what a running hub publishes about itself.
type State struct {
	Mesh    string    `json:"mesh"`
	PID     int       `json:"pid"`
	Started time.Time `json:"started"`
}

// Running reports the state of a hub running on this machine, if any.
func Running() (State, bool) {
	var st State
	b, err := os.ReadFile(StatePath())
	if err != nil || json.Unmarshal(b, &st) != nil || st.PID == 0 {
		return st, false
	}
	return st, processAlive(st.PID)
}

func loadHubKey() (key.NodePrivate, tailcfg.DERPRegionID, error) {
	var k key.NodePrivate
	b, err := os.ReadFile(keyPath())
	if err != nil {
		if os.IsNotExist(err) {
			return key.NewNode(), 0, nil
		}
		return k, 0, fmt.Errorf("reading %s: %w", keyPath(), err)
	}
	var hk hubKey
	if err := json.Unmarshal(b, &hk); err != nil {
		return k, 0, fmt.Errorf("parsing %s: %w", keyPath(), err)
	}
	if err := k.UnmarshalText([]byte(hk.Key)); err != nil || k.IsZero() {
		return k, 0, fmt.Errorf("invalid key in %s", keyPath())
	}
	return k, hk.Region, nil
}

func saveHubKey(k key.NodePrivate, region tailcfg.DERPRegionID) error {
	t, err := k.MarshalText()
	if err != nil {
		return err
	}
	return config.WriteJSON(keyPath(), hubKey{Key: string(t), Region: region})
}

// Start brings up the hub's tunnel and begins accepting nodes. It returns the
// hub's ConnBlob, which is the mesh's bootstrap address.
func (h *Hub) Start() (string, error) {
	if err := h.LoadClaims(); err != nil {
		return "", err
	}
	k, region, err := loadHubKey()
	if err != nil {
		return "", err
	}
	if region == 0 {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		if r, err := config.PickRegion(ctx); err == nil && r != 0 {
			region = tailcfg.DERPRegionID(r)
		} else {
			h.logf("hub: could not pin a relay (%v); this mesh's address may change when the hub restarts", err)
		}
		cancel()
	}
	h.srv = &tailcat.Server{
		Key:      k,
		RegionID: region,
		Logf:     func(string, ...any) {},
		OnTCP: func(port uint16) func(net.Conn) {
			if port != wire.HubPort {
				return nil
			}
			return h.serve
		},
	}
	if err := h.srv.Start(); err != nil {
		return "", err
	}
	blob := h.srv.ConnBlob()
	if err := saveHubKey(k, region); err != nil {
		h.logf("hub: saving key: %v", err)
	}
	if err := config.WriteJSON(StatePath(), State{Mesh: h.mesh.Name, PID: os.Getpid(), Started: time.Now()}); err != nil {
		h.logf("hub: publishing state: %v", err)
	}
	return string(blob), nil
}

// Close shuts the hub down, closing any active remote control sessions.
func (h *Hub) Close() error {
	h.mu.Lock()
	closers := make([]func(), 0, len(h.sessions))
	for _, s := range h.sessions {
		if s.closeFn != nil {
			closers = append(closers, s.closeFn)
		}
	}
	srv := h.srv
	h.mu.Unlock()

	for _, fn := range closers {
		fn()
	}
	if srv == nil {
		return nil
	}
	os.Remove(StatePath())
	return srv.Close()
}

func (h *Hub) loadClaims() error {
	b, err := os.ReadFile(claimsPath())
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("reading %s: %w", claimsPath(), err)
	}
	loaded := map[string]claim{}
	if err := json.Unmarshal(b, &loaded); err != nil {
		return fmt.Errorf("parsing %s: %w", claimsPath(), err)
	}
	h.mu.Lock()
	h.claims = loaded
	h.mu.Unlock()
	return nil
}

func (h *Hub) saveClaims(snapshot map[string]claim) {
	if err := config.WriteJSON(claimsPath(), snapshot); err != nil {
		h.logf("hub: saving claims: %v", err)
	}
}

// Handle serves one inbound control connection. A node that is also the
// coordinator wires this into its own tailcat server, so the mesh needs no
// separate process.
func (h *Hub) Handle(c net.Conn) { h.serve(c) }

// LoadClaims reads the persisted name claims. Start does this itself; a hub
// embedded in a node calls it directly.
func (h *Hub) LoadClaims() error { return h.loadClaims() }

// RegisterLocal registers the node that is running this hub, without a
// connection. onRoster receives the roster now and on every later change.
// The returned func unregisters.
func (h *Hub) RegisterLocal(info ident.Info, onRoster func([]ident.Info)) (func(), error) {
	var localMu sync.Mutex
	notify := func() {
		r := h.roster()
		localMu.Lock()
		onRoster(r)
		localMu.Unlock()
	}
	sess, err := h.register(info, netip.Addr{}, true, notify, nil)
	if err != nil {
		return nil, err
	}
	h.broadcast(nil)
	return func() {
		h.mu.Lock()
		if h.sessions[info.Name] == sess {
			delete(h.sessions, info.Name)
		}
		h.mu.Unlock()
		h.broadcast(nil)
	}, nil
}

// serve handles one node's long-lived control connection. Registration,
// liveness and roster delivery all ride on it, so presence is simply whether
// the connection is open.
func (h *Hub) serve(c net.Conn) {
	defer c.Close()
	remote := remoteAddr(c)
	if !remote.IsValid() {
		return
	}

	var registered string
	var mine *session

	r := bufio.NewReaderSize(c, 32*1024)
	enc := json.NewEncoder(c)
	var writeMu sync.Mutex
	writeResp := func(resp Resp) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		_ = c.SetWriteDeadline(time.Now().Add(writeTimeout))
		if err := enc.Encode(resp); err != nil {
			c.Close()
			return err
		}
		return nil
	}

	// Dedicated coalescing pusher so slow peers never block broadcast() and
	// always see the newest roster snapshot rather than stale queued ones.
	pushCh := make(chan struct{}, 1)
	stopPush := make(chan struct{})
	pushDone := make(chan struct{})
	go func() {
		defer close(pushDone)
		for {
			select {
			case <-stopPush:
				return
			case <-pushCh:
				if err := writeResp(Resp{V: wire.Version, OK: true, Mesh: h.mesh.Name, Roster: h.roster()}); err != nil {
					return
				}
			}
		}
	}()
	signalPush := func() {
		select {
		case pushCh <- struct{}{}:
		default:
		}
	}

	defer func() {
		close(stopPush)
		<-pushDone
		if registered == "" {
			return
		}
		h.mu.Lock()
		// Only clean up if this connection still owns the name. A node that
		// died and came back has already replaced us; deleting the entry here
		// would silently unregister the live node.
		still := h.sessions[registered] == mine
		if still {
			delete(h.sessions, registered)
		}
		h.mu.Unlock()
		if still {
			h.logf("hub: %s left", registered)
			h.broadcast(nil)
		}
	}()

	for {
		// A node that dies takes its tunnel with it, and netstack may never
		// deliver a FIN, so a blocked read would hold the name forever. The
		// deadline is the real liveness signal; nodes ping well inside it.
		_ = c.SetReadDeadline(time.Now().Add(sessionTimeout))
		var req Req
		if err := wire.ReadJSONLine(r, wire.MaxFrameBytes, &req); err != nil {
			return
		}
		if subtle.ConstantTimeCompare([]byte(req.Join), []byte(h.mesh.Join)) != 1 {
			_ = writeResp(Resp{V: wire.Version, Error: "bad join key for mesh " + h.mesh.Name})
			return
		}
		switch req.Op {
		case "roster":
			if err := writeResp(Resp{V: wire.Version, OK: true, Mesh: h.mesh.Name, Roster: h.roster()}); err != nil {
				return
			}
		case "ping":
			h.mu.Lock()
			if mine != nil {
				mine.info.Seen = time.Now().UTC()
			}
			h.mu.Unlock()
			if err := writeResp(Resp{V: wire.Version, OK: true}); err != nil {
				return
			}
		case "register":
			if mine != nil {
				_ = writeResp(Resp{V: wire.Version, Error: "this connection is already registered"})
				return
			}
			sess, err := h.register(req.Node, remote, false, signalPush, func() { c.Close() })
			if err != nil {
				_ = writeResp(Resp{V: wire.Version, Error: err.Error()})
				return
			}
			registered, mine = sess.info.Name, sess
			if err := writeResp(Resp{V: wire.Version, OK: true, Mesh: h.mesh.Name, Roster: h.roster()}); err != nil {
				return
			}
			h.broadcast(sess)
		default:
			_ = writeResp(Resp{V: wire.Version, Error: "unknown op " + req.Op})
			return
		}
	}
}

// register admits a node, enforcing the rules that make a name mean something:
// the caller must actually hold the client key it claims, keys are unique
// across names, and a name once claimed belongs to one identity forever.
func (h *Hub) register(info ident.Info, remote netip.Addr, local bool, notify func(), closeFn func()) (*session, error) {
	if err := config.ValidateNodeName(info.Name); err != nil {
		return nil, err
	}
	if info.Blob == "" || info.ServerPub == "" || info.ClientPub == "" {
		return nil, fmt.Errorf("incomplete registration for %q", info.Name)
	}
	sp, err := ident.ParsePub(info.ServerPub)
	if err != nil || sp.IsZero() {
		return nil, fmt.Errorf("unparseable server key: %w", err)
	}
	cp, err := ident.ParsePub(info.ClientPub)
	if err != nil || cp.IsZero() {
		return nil, fmt.Errorf("unparseable client key: %w", err)
	}
	if sp == cp {
		return nil, fmt.Errorf("server and client keys must differ for %q", info.Name)
	}
	if ci, err := tailcat.ParseConnBlob(tailcat.ConnBlob(info.Blob)); err == nil {
		if ident.PubText(ci.ServerPublic.NodePublic) != info.ServerPub {
			return nil, fmt.Errorf("server key does not match the advertised address for %q", info.Name)
		}
	}
	want := ident.Addr(cp)
	if !local {
		if !remote.IsValid() || want != remote {
			return nil, fmt.Errorf("client key does not match the connection it arrived on")
		}
	}

	h.mu.Lock()
	if prior, ok := h.claims[info.Name]; ok {
		if prior.ServerPub != info.ServerPub {
			h.mu.Unlock()
			return nil, fmt.Errorf("the name %q is already claimed by another node", info.Name)
		}
		if prior.ClientPub != "" && prior.ClientPub != info.ClientPub {
			h.mu.Unlock()
			return nil, fmt.Errorf("the name %q is already claimed by another node", info.Name)
		}
	}
	// Reject key reuse across distinct names so no peer can spoof another
	// node's ServerPub (e.g. the coordinator's) or hijack another peer's
	// ClientPub attribution.
	for other, cl := range h.claims {
		if other == info.Name {
			continue
		}
		if cl.ServerPub == info.ServerPub || (cl.ClientPub != "" && cl.ClientPub == info.ClientPub) {
			h.mu.Unlock()
			return nil, fmt.Errorf("this node's key is already registered under %q", other)
		}
	}
	var replaced *session
	if live, ok := h.sessions[info.Name]; ok {
		if live.info.ServerPub != info.ServerPub || live.info.ClientPub != info.ClientPub {
			h.mu.Unlock()
			return nil, fmt.Errorf("%q is already connected from another node", info.Name)
		}
		// Same node, restarted. Its old session is a ghost: take the name back
		// rather than locking the node out of its own identity.
		h.logf("hub: %s reconnected, replacing its previous session", info.Name)
		replaced = live
		delete(h.sessions, info.Name)
	}
	wantClaim := claim{ServerPub: info.ServerPub, ClientPub: info.ClientPub}
	var claimsSnap map[string]claim
	if h.claims[info.Name] != wantClaim {
		h.claims[info.Name] = wantClaim
		claimsSnap = maps.Clone(h.claims)
	}

	info.Mesh = h.mesh.Name
	info.Seen = time.Now().UTC()
	info.Online = true
	sess := &session{info: info, notify: notify, closeFn: closeFn}
	h.sessions[info.Name] = sess
	h.logf("hub: %s joined (%s)", info.Name, info.Agent)
	h.mu.Unlock()

	if replaced != nil && replaced.closeFn != nil {
		replaced.closeFn()
	}
	if claimsSnap != nil {
		h.saveClaims(claimsSnap)
	}
	return sess, nil
}

func (h *Hub) roster() []ident.Info {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]ident.Info, 0, len(h.sessions))
	for _, s := range h.sessions {
		out = append(out, s.info)
	}
	return out
}

// broadcast notifies every connected node (except skip, if non-nil) to push a
// fresh roster, so a new peer is dialable everywhere within milliseconds.
func (h *Hub) broadcast(skip *session) {
	h.mu.Lock()
	ss := make([]*session, 0, len(h.sessions))
	for _, s := range h.sessions {
		if s != skip {
			ss = append(ss, s)
		}
	}
	h.mu.Unlock()
	for _, s := range ss {
		if s.notify != nil {
			s.notify()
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
