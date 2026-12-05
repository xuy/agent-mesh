// Package pair hands a mesh invite from one machine to another over the local
// network, so a person carries a short code instead of a long string.
//
// Two machines on the same network can find each other via multicast, and then
// prove they share a short pairing code using an ephemeral X25519 exchange
// combined with argon2id. A passive observer on the LAN cannot brute-force the
// code offline (X25519 hides the session key), an active attacker is capped to
// a handful of online guesses, and the invite is never sent until the joiner
// proves knowledge of the code.
package pair

import (
	"context"
	"crypto/ecdh"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/xuy/agent-mesh/internal/config"
	"golang.org/x/crypto/argon2"
	"golang.org/x/crypto/nacl/secretbox"
	"golang.org/x/net/ipv4"
)

const (
	// DiscoveryAddr is the multicast group offers are announced on. Multicast
	// rather than broadcast because it needs no socket options and behaves the
	// same on macOS, Linux and Windows.
	DiscoveryAddr = "239.255.90.98:7098"

	// HandoffPort is where an offering machine serves the encrypted invite.
	HandoffPort = 7099

	probeKind = "agent-mesh/probe/1"
	offerKind = "agent-mesh/offer/1"

	ModeCode  = "code"
	ModeKnock = "knock"

	maxConcurrentHandoffs = 2
	maxFailedAttempts     = 10
)

// codeAlphabet never contains both halves of a pair people misread when copying
// between two screens: 0/O, 1/I/L, 8/B, 5/S, 2/Z, 6/G and U/V. Keeping one of
// each is what matters, not avoiding the characters themselves.
const codeAlphabet = "23456789ACDEFHJKMNPQRTUWXY"

// CodeLength is 8 characters over a 26-symbol alphabet, about 37.6 bits.
const CodeLength = 8

// NewCode returns a fresh unbiased pairing code.
func NewCode() string {
	// Largest multiple of len(codeAlphabet) (26) below 256 is 234 (9*26).
	const limit = 256 - (256 % len(codeAlphabet))
	out := make([]byte, CodeLength)
	buf := make([]byte, 32)
	for i := 0; i < CodeLength; {
		_, _ = rand.Read(buf)
		for _, v := range buf {
			if int(v) >= limit {
				continue
			}
			out[i] = codeAlphabet[int(v)%len(codeAlphabet)]
			i++
			if i == CodeLength {
				break
			}
		}
	}
	return string(out)
}

// NormalizeCode makes a typed code comparable: case and separators do not
// matter, so "k7m2-9qpx" and "K7M29QPX" are the same code.
func NormalizeCode(s string) string {
	var b strings.Builder
	for _, r := range strings.ToUpper(strings.TrimSpace(s)) {
		if strings.ContainsRune(codeAlphabet, r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// deriveSessionKey mixes the ephemeral X25519 shared secret with the
// argon2id-stretched pairing code.
func deriveSessionKey(code string, salt, shared []byte) [32]byte {
	codeKey := argon2.IDKey([]byte(NormalizeCode(code)), salt, 1, 64*1024, 4, 32)
	h := sha256.New()
	h.Write([]byte("agent-mesh/pair/v2"))
	h.Write(salt)
	h.Write(shared)
	h.Write(codeKey)
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

func clientProof(sessionKey *[32]byte, salt, serverPub, clientPub []byte) []byte {
	mac := hmac.New(sha256.New, sessionKey[:])
	mac.Write([]byte("client-proof"))
	mac.Write(salt)
	mac.Write(serverPub)
	mac.Write(clientPub)
	return mac.Sum(nil)
}

type probe struct {
	Kind string `json:"kind"`
}

type offer struct {
	Kind string `json:"kind"`
	Mesh string `json:"mesh"`
	Port int    `json:"port"`
	Mode string `json:"mode,omitempty"`
}

// Offering is an open invitation on the local network.
type Offering struct {
	Code string

	mesh   config.Mesh
	logf   func(string, ...any)
	pc     net.PacketConn
	tcp    net.Listener
	taken  chan string
	sem    chan struct{}
	fails  atomic.Int32
	closed sync.Once
}

// Offer starts announcing this mesh on the local network and serving its
// invite to whoever proves they know the code.
func Offer(m config.Mesh, code string, logf func(string, ...any)) (*Offering, error) {
	return OfferOn(m, code, fmt.Sprintf(":%d", HandoffPort), true, logf)
}

// OfferOn is Offer with an explicit listen address, and discovery optional.
func OfferOn(m config.Mesh, code, addr string, announce bool, logf func(string, ...any)) (*Offering, error) {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	tcp, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("cannot listen for a joining machine on %s: %w", addr, err)
	}
	o := &Offering{
		Code: code, mesh: m, logf: logf, tcp: tcp,
		taken: make(chan string, 1),
		sem:   make(chan struct{}, maxConcurrentHandoffs),
	}

	if !announce {
		go o.serve()
		return o, nil
	}
	if err := o.listenForProbes(); err != nil {
		// Discovery is a convenience; the handoff still works if the joining
		// side is told an address with --from.
		logf("local discovery unavailable (%v); the other machine will need --from <this machine's IP>", err)
	}
	go o.serve()
	return o, nil
}

// listenForProbes joins the discovery group on every interface that can carry
// multicast.
func (o *Offering) listenForProbes() error {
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
	o.pc = c
	go o.announce()
	return nil
}

// multicastInterfaces lists the interfaces worth trying, loopback included so
// that two nodes on one machine can find each other.
func multicastInterfaces() []net.Interface {
	all, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var out []net.Interface
	for _, ifi := range all {
		if ifi.Flags&net.FlagUp == 0 || ifi.Flags&net.FlagMulticast == 0 {
			continue
		}
		out = append(out, ifi)
	}
	return out
}

func (o *Offering) port() int {
	if ta, ok := o.tcp.Addr().(*net.TCPAddr); ok && ta.Port > 0 {
		return ta.Port
	}
	return HandoffPort
}

// announce answers discovery probes with this mesh's name and handoff port.
func (o *Offering) announce() {
	buf := make([]byte, 1024)
	port := o.port()
	for {
		n, from, err := o.pc.ReadFrom(buf)
		if err != nil {
			return
		}
		var p probe
		if json.Unmarshal(buf[:n], &p) != nil || p.Kind != probeKind {
			continue
		}
		reply, _ := json.Marshal(offer{Kind: offerKind, Mesh: o.mesh.Name, Port: port, Mode: ModeCode})
		_, _ = o.pc.WriteTo(reply, from)
	}
}

// serve hands the encrypted invite to a caller that proves it knows the code.
func (o *Offering) serve() {
	for {
		c, err := o.tcp.Accept()
		if err != nil {
			return
		}
		select {
		case o.sem <- struct{}{}:
			go func(conn net.Conn) {
				defer func() { <-o.sem }()
				o.handoff(conn)
			}(c)
		default:
			c.Close()
		}
	}
}

func (o *Offering) handoff(c net.Conn) {
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(30 * time.Second))

	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return
	}
	sPriv, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return
	}
	sPub := sPriv.PublicKey().Bytes()

	// Step 1: send server salt (16B) + server ephemeral X25519 pubkey (32B).
	hello := make([]byte, 0, len(salt)+len(sPub))
	hello = append(hello, salt...)
	hello = append(hello, sPub...)
	if _, err := c.Write(hello); err != nil {
		return
	}

	// Step 2: read client ephemeral X25519 pubkey (32B) + key-confirmation HMAC (32B).
	reply := make([]byte, 64)
	if _, err := io.ReadFull(c, reply); err != nil {
		return
	}
	cPubBytes, gotProof := reply[:32], reply[32:]
	cPub, err := ecdh.X25519().NewPublicKey(cPubBytes)
	if err != nil {
		o.recordFailure()
		return
	}
	shared, err := sPriv.ECDH(cPub)
	if err != nil {
		o.recordFailure()
		return
	}

	sk := deriveSessionKey(o.Code, salt, shared)
	wantProof := clientProof(&sk, salt, sPub, cPubBytes)
	if !hmac.Equal(gotProof, wantProof) {
		o.recordFailure()
		return
	}

	// Step 3: caller proved knowledge of the code; seal and send the invite.
	invite := []byte(o.mesh.Invite())
	var nonce [24]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return
	}
	sealed := secretbox.Seal(nonce[:], invite, &nonce, &sk)
	if _, err := c.Write(sealed); err != nil {
		return
	}
	host, _, _ := net.SplitHostPort(c.RemoteAddr().String())
	o.logf("handed the invite to %s", host)
	select {
	case o.taken <- host:
	default:
	}
}

func (o *Offering) recordFailure() {
	if o.fails.Add(1) >= maxFailedAttempts {
		o.logf("closing pairing offer after %d failed code attempts", maxFailedAttempts)
		o.Close()
	}
}

// Addr is where this offering is serving its invite.
func (o *Offering) Addr() string { return o.tcp.Addr().String() }

// Taken reports the address of a machine that collected the invite.
func (o *Offering) Taken() <-chan string { return o.taken }

// Close stops offering.
func (o *Offering) Close() {
	o.closed.Do(func() {
		o.tcp.Close()
		if o.pc != nil {
			o.pc.Close()
		}
	})
}

// Found is a mesh discovered on the local network.
type Found struct {
	Mesh string
	Addr string
	Mode string // ModeCode ("code") or ModeKnock ("knock")
}

// Discover looks for meshes offering an invite on this network.
func Discover(ctx context.Context, wait time.Duration) ([]Found, error) {
	group, err := net.ResolveUDPAddr("udp4", DiscoveryAddr)
	if err != nil {
		return nil, err
	}
	c, err := net.ListenPacket("udp4", "0.0.0.0:0")
	if err != nil {
		return nil, err
	}
	defer c.Close()

	msg, _ := json.Marshal(probe{Kind: probeKind})
	p := ipv4.NewPacketConn(c)
	sent := 0
	var lastErr error
	for _, ifi := range multicastInterfaces() {
		if err := p.SetMulticastInterface(&ifi); err != nil {
			continue
		}
		if _, err := c.WriteTo(msg, group); err != nil {
			lastErr = err
			continue
		}
		sent++
	}
	if sent == 0 {
		if lastErr == nil {
			lastErr = fmt.Errorf("no interface could send on this network")
		}
		return nil, fmt.Errorf("cannot search the local network: %w", lastErr)
	}

	deadline := time.Now().Add(wait)
	_ = c.SetReadDeadline(deadline)
	stopCancel := context.AfterFunc(ctx, func() { _ = c.SetReadDeadline(time.Now()) })
	defer stopCancel()

	seen := map[string]bool{}
	var out []Found
	buf := make([]byte, 1024)
	for {
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		n, from, err := c.ReadFrom(buf)
		if err != nil {
			if ctx.Err() != nil {
				return out, ctx.Err()
			}
			break
		}
		var o offer
		if json.Unmarshal(buf[:n], &o) != nil || o.Kind != offerKind {
			continue
		}
		host, _, err := net.SplitHostPort(from.String())
		if err != nil {
			continue
		}
		addr := net.JoinHostPort(host, fmt.Sprint(o.Port))
		mode := o.Mode
		if mode == "" {
			mode = ModeCode
		}
		key := addr + "|" + mode
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, Found{Mesh: o.Mesh, Addr: addr, Mode: mode})
	}
	return out, nil
}

// Fetch collects the invite from an offering machine, proving knowledge of the
// code before the invite is released.
func Fetch(ctx context.Context, addr, code string) (config.Mesh, error) {
	var m config.Mesh
	if _, _, err := net.SplitHostPort(addr); err != nil {
		host := strings.Trim(addr, "[]")
		addr = net.JoinHostPort(host, fmt.Sprint(HandoffPort))
	}
	d := net.Dialer{Timeout: 10 * time.Second}
	c, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return m, fmt.Errorf("cannot reach %s: %w", addr, err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(30 * time.Second))
	stopCancel := context.AfterFunc(ctx, func() { _ = c.SetDeadline(time.Now()) })
	defer stopCancel()

	// Step 1: read server salt (16B) + server ephemeral pubkey (32B).
	hello := make([]byte, 48)
	if _, err := io.ReadFull(c, hello); err != nil {
		return m, fmt.Errorf("%s did not offer an invite", addr)
	}
	salt, sPubBytes := hello[:16], hello[16:]
	sPub, err := ecdh.X25519().NewPublicKey(sPubBytes)
	if err != nil {
		return m, fmt.Errorf("%s sent an invalid pairing handshake", addr)
	}

	// Step 2: compute ephemeral shared secret + proof and send client pubkey + proof.
	cPriv, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return m, err
	}
	cPubBytes := cPriv.PublicKey().Bytes()
	shared, err := cPriv.ECDH(sPub)
	if err != nil {
		return m, err
	}
	sk := deriveSessionKey(code, salt, shared)
	proof := clientProof(&sk, salt, sPubBytes, cPubBytes)

	resp := make([]byte, 0, len(cPubBytes)+len(proof))
	resp = append(resp, cPubBytes...)
	resp = append(resp, proof...)
	if _, err := c.Write(resp); err != nil {
		return m, err
	}

	// Step 3: receive sealed invite (empty/EOF means the server rejected our proof).
	sealed, err := io.ReadAll(io.LimitReader(c, 64*1024))
	if err != nil {
		return m, fmt.Errorf("reading invite from %s: %w", addr, err)
	}
	if len(sealed) < 25 {
		return m, fmt.Errorf("that code does not match the machine at %s", addr)
	}
	var nonce [24]byte
	copy(nonce[:], sealed[:24])
	plain, ok := secretbox.Open(nil, sealed[24:], &nonce, &sk)
	if !ok {
		return m, fmt.Errorf("that code does not match the machine at %s", addr)
	}
	return config.ParseInvite(string(plain))
}
