package pair

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/xuy/agent-mesh/internal/config"
	"golang.org/x/crypto/nacl/secretbox"
	"golang.org/x/net/ipv4"
)

const (
	maxPendingKnocks = 5
	knockTTL         = 2 * time.Minute
)

// PendingKnock is a LAN machine waiting for approval to join the mesh.
type PendingKnock struct {
	Code    string    `json:"code"` // 4-digit SAS verification code
	Name    string    `json:"name"` // proposed node name
	Host    string    `json:"host"` // LAN IP
	Created time.Time `json:"created"`
}

type knockEntry struct {
	info     PendingKnock
	decision chan bool
}

// KnockListener runs passively inside a coordinator daemon so new machines on
// the same LAN can run bare `mesh join` and wait for `mesh approve <code>`
// without copying any invite string or pre-running `mesh invite --lan`.
type KnockListener struct {
	mesh    config.Mesh
	logf    func(string, ...any)
	onKnock func(PendingKnock)

	tcp    net.Listener
	pc     net.PacketConn
	sem    chan struct{}
	closed chan struct{}
	once   sync.Once

	mu      sync.Mutex
	pending map[string]*knockEntry // code -> entry
}

// ListenKnock starts a passive knock listener on an ephemeral TCP port and
// joins the LAN multicast discovery group.
func ListenKnock(m config.Mesh, logf func(string, ...any), onKnock func(PendingKnock)) (*KnockListener, error) {
	return ListenKnockOn(m, ":0", true, logf, onKnock)
}

// ListenKnockOn starts a knock listener on addr with optional multicast discovery.
func ListenKnockOn(m config.Mesh, addr string, announce bool, logf func(string, ...any), onKnock func(PendingKnock)) (*KnockListener, error) {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	tcp, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	k := &KnockListener{
		mesh:    m,
		logf:    logf,
		onKnock: onKnock,
		tcp:     tcp,
		sem:     make(chan struct{}, maxPendingKnocks),
		closed:  make(chan struct{}),
		pending: map[string]*knockEntry{},
	}
	if announce {
		if err := k.listenForProbes(); err != nil {
			logf("lan knock discovery unavailable: %v", err)
		}
	}
	go k.serve()
	return k, nil
}

// Addr returns the listener's TCP address.
func (k *KnockListener) Addr() string { return k.tcp.Addr().String() }

// Close stops listening and rejects any pending knocks.
func (k *KnockListener) Close() {
	k.once.Do(func() {
		close(k.closed)
		_ = k.tcp.Close()
		if k.pc != nil {
			_ = k.pc.Close()
		}
		k.mu.Lock()
		for code, e := range k.pending {
			select {
			case e.decision <- false:
			default:
			}
			delete(k.pending, code)
		}
		k.mu.Unlock()
	})
}

// Pending returns all active join requests, oldest first.
func (k *KnockListener) Pending() []PendingKnock {
	k.mu.Lock()
	defer k.mu.Unlock()
	out := make([]PendingKnock, 0, len(k.pending))
	for _, e := range k.pending {
		out = append(out, e.info)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Created.Before(out[j].Created) })
	return out
}

// Approve releases the encrypted invite to the pending joiner matching code.
func (k *KnockListener) Approve(code string) (PendingKnock, error) {
	return k.decide(code, true)
}

// Deny rejects the pending joiner matching code.
func (k *KnockListener) Deny(code string) (PendingKnock, error) {
	return k.decide(code, false)
}

func (k *KnockListener) decide(code string, allow bool) (PendingKnock, error) {
	code = strings.TrimSpace(code)
	k.mu.Lock()
	e, ok := k.pending[code]
	if ok {
		delete(k.pending, code)
	}
	k.mu.Unlock()
	if !ok {
		return PendingKnock{}, fmt.Errorf("no pending join request with code %q (`mesh approve --list` shows waiting requests)", code)
	}
	select {
	case e.decision <- allow:
	default:
	}
	return e.info, nil
}

func (k *KnockListener) listenForProbes() error {
	group, err := net.ResolveUDPAddr("udp4", DiscoveryAddr)
	if err != nil {
		return err
	}
	c, err := listenReuseUDP(fmt.Sprintf("0.0.0.0:%d", group.Port))
	if err != nil {
		return err
	}
	p := ipv4.NewPacketConn(c)
	joined := 0
	for _, ifi := range multicastInterfaces() {
		if err := p.JoinGroup(&ifi, group); err == nil {
			joined++
		}
	}
	if joined == 0 {
		c.Close()
		return fmt.Errorf("no interface accepted a multicast join")
	}
	k.pc = c
	go k.announce()
	return nil
}

func (k *KnockListener) port() int {
	if ta, ok := k.tcp.Addr().(*net.TCPAddr); ok {
		return ta.Port
	}
	return 0
}

func (k *KnockListener) announce() {
	buf := make([]byte, 1024)
	port := k.port()
	for {
		n, from, err := k.pc.ReadFrom(buf)
		if err != nil {
			return
		}
		var p probe
		if json.Unmarshal(buf[:n], &p) != nil || p.Kind != probeKind {
			continue
		}
		reply, _ := json.Marshal(offer{Kind: offerKind, Mesh: k.mesh.Name, Port: port, Mode: ModeKnock})
		_, _ = k.pc.WriteTo(reply, from)
	}
}

func (k *KnockListener) serve() {
	for {
		c, err := k.tcp.Accept()
		if err != nil {
			return
		}
		select {
		case k.sem <- struct{}{}:
			go func(conn net.Conn) {
				defer func() { <-k.sem }()
				k.handleKnock(conn)
			}(c)
		default:
			c.Close()
		}
	}
}

func deriveKnockKeys(shared, sPub, cPub []byte) (sas string, sessionKey [32]byte) {
	sh := sha256.New()
	sh.Write([]byte("agent-mesh/knock-sas/v1"))
	sh.Write(shared)
	sh.Write(sPub)
	sh.Write(cPub)
	sSum := sh.Sum(nil)
	sas = fmt.Sprintf("%04d", binary.BigEndian.Uint32(sSum[:4])%10000)

	kh := sha256.New()
	kh.Write([]byte("agent-mesh/knock-key/v1"))
	kh.Write(shared)
	kh.Write(sPub)
	kh.Write(cPub)
	copy(sessionKey[:], kh.Sum(nil))
	return sas, sessionKey
}

func sanitizeKnockName(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 64 {
		s = s[:64]
	}
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "unknown"
	}
	return b.String()
}

func (k *KnockListener) handleKnock(c net.Conn) {
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(knockTTL + 15*time.Second))

	// Read client ephemeral pubkey (32B) + uint16 nameLen + name.
	hdr := make([]byte, 34)
	if _, err := io.ReadFull(c, hdr); err != nil {
		return
	}
	cPubBytes := hdr[:32]
	nameLen := int(binary.BigEndian.Uint16(hdr[32:34]))
	if nameLen > 64 {
		return
	}
	nameBytes := make([]byte, nameLen)
	if nameLen > 0 {
		if _, err := io.ReadFull(c, nameBytes); err != nil {
			return
		}
	}
	cPub, err := ecdh.X25519().NewPublicKey(cPubBytes)
	if err != nil {
		return
	}
	sPriv, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return
	}
	sPubBytes := sPriv.PublicKey().Bytes()
	shared, err := sPriv.ECDH(cPub)
	if err != nil {
		return
	}

	sas, sk := deriveKnockKeys(shared, sPubBytes, cPubBytes)
	host, _, _ := net.SplitHostPort(c.RemoteAddr().String())
	entry := &knockEntry{
		info: PendingKnock{
			Code:    sas,
			Name:    sanitizeKnockName(string(nameBytes)),
			Host:    host,
			Created: time.Now().UTC(),
		},
		decision: make(chan bool, 1),
	}

	k.mu.Lock()
	if len(k.pending) >= maxPendingKnocks {
		k.mu.Unlock()
		return
	}
	if _, dup := k.pending[sas]; dup {
		k.mu.Unlock()
		return
	}
	k.pending[sas] = entry
	k.mu.Unlock()

	defer func() {
		k.mu.Lock()
		if k.pending[sas] == entry {
			delete(k.pending, sas)
		}
		k.mu.Unlock()
	}()

	// Send server ephemeral pubkey (32B) so the joiner derives the same 4-digit SAS.
	if _, err := c.Write(sPubBytes); err != nil {
		return
	}
	if k.onKnock != nil {
		k.onKnock(entry.info)
	}

	timer := time.NewTimer(knockTTL)
	defer timer.Stop()

	var approved bool
	select {
	case approved = <-entry.decision:
	case <-timer.C:
		approved = false
	case <-k.closed:
		approved = false
	}

	if !approved {
		_, _ = c.Write([]byte{0})
		return
	}

	invite := []byte(k.mesh.Invite())
	var nonce [24]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return
	}
	sealed := secretbox.Seal(nonce[:], invite, &nonce, &sk)
	out := make([]byte, 1+len(sealed))
	out[0] = 1
	copy(out[1:], sealed)
	_, _ = c.Write(out)
	k.logf("approved join request from %s (%s)", entry.info.Name, entry.info.Host)
}

// Knock asks a coordinator's KnockListener to admit this machine.
// onCode is called as soon as the 4-digit SAS verification code is computed,
// before waiting for approval.
func Knock(ctx context.Context, addr, name string, onCode func(code string)) (config.Mesh, error) {
	var m config.Mesh
	d := net.Dialer{Timeout: 10 * time.Second}
	c, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return m, fmt.Errorf("cannot reach %s: %w", addr, err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(knockTTL + 15*time.Second))
	stopCancel := context.AfterFunc(ctx, func() { _ = c.SetDeadline(time.Now()) })
	defer stopCancel()

	cPriv, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return m, err
	}
	cPubBytes := cPriv.PublicKey().Bytes()
	cleanName := sanitizeKnockName(name)
	pkt := make([]byte, 34+len(cleanName))
	copy(pkt[:32], cPubBytes)
	binary.BigEndian.PutUint16(pkt[32:34], uint16(len(cleanName)))
	copy(pkt[34:], cleanName)
	if _, err := c.Write(pkt); err != nil {
		return m, err
	}

	sPubBytes := make([]byte, 32)
	if _, err := io.ReadFull(c, sPubBytes); err != nil {
		return m, fmt.Errorf("mesh at %s closed before handshake completed", addr)
	}
	sPub, err := ecdh.X25519().NewPublicKey(sPubBytes)
	if err != nil {
		return m, fmt.Errorf("invalid key from %s", addr)
	}
	shared, err := cPriv.ECDH(sPub)
	if err != nil {
		return m, err
	}
	sas, sk := deriveKnockKeys(shared, sPubBytes, cPubBytes)
	if onCode != nil {
		onCode(sas)
	}

	resp, err := io.ReadAll(io.LimitReader(c, 64*1024))
	if err != nil {
		if ctx.Err() != nil {
			return m, ctx.Err()
		}
		return m, fmt.Errorf("waiting for approval: %w", err)
	}
	if len(resp) == 0 || resp[0] != 1 {
		return m, fmt.Errorf("join request was denied or timed out")
	}
	sealed := resp[1:]
	if len(sealed) < 25 {
		return m, fmt.Errorf("received malformed invite from %s", addr)
	}
	var nonce [24]byte
	copy(nonce[:], sealed[:24])
	plain, ok := secretbox.Open(nil, sealed[24:], &nonce, &sk)
	if !ok {
		return m, fmt.Errorf("failed to decrypt invite from %s", addr)
	}
	return config.ParseInvite(string(plain))
}
