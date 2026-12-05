// Package ident manages dual-key node identities and tunnel address derivation.
package ident

import (
	"encoding/json"
	"fmt"
	"net/netip"
	"os"
	"time"

	"github.com/xuy/agent-mesh/internal/config"
	"tailscale.com/types/key"
)

// Identity holds two permanent WireGuard keys: Server (the node's ConnBlob
// address) and Client (its dialer identity). Separate keys are required because
// DERP relays admit only one connection per public key.
type Identity struct {
	Server key.NodePrivate
	Client key.NodePrivate
}

type identityFile struct {
	Server string `json:"server"`
	Client string `json:"client"`
}

// New generates a fresh identity.
func New() *Identity {
	return &Identity{Server: key.NewNode(), Client: key.NewNode()}
}

// Save writes the identity to path with owner-only permissions.
func (id *Identity) Save(path string) error {
	sp, err := id.Server.MarshalText()
	if err != nil {
		return err
	}
	cp, err := id.Client.MarshalText()
	if err != nil {
		return err
	}
	b, err := json.MarshalIndent(identityFile{Server: string(sp), Client: string(cp)}, "", "  ")
	if err != nil {
		return err
	}
	return config.WriteAtomic(path, append(b, '\n'), 0o600)
}

// Load reads an identity previously written by Save.
func Load(path string) (*Identity, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var f identityFile
	if err := json.Unmarshal(b, &f); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	id := &Identity{}
	if err := id.Server.UnmarshalText([]byte(f.Server)); err != nil {
		return nil, fmt.Errorf("%s: server key: %w", path, err)
	}
	if err := id.Client.UnmarshalText([]byte(f.Client)); err != nil {
		return nil, fmt.Errorf("%s: client key: %w", path, err)
	}
	if id.Server.IsZero() || id.Client.IsZero() {
		return nil, fmt.Errorf("%s: identity contains a zero key", path)
	}
	if id.Server.Public() == id.Client.Public() {
		return nil, fmt.Errorf("%s: server and client keys must differ", path)
	}
	return id, nil
}

// PubText returns the text form of a public key, as published in the roster.
func PubText(k key.NodePublic) string {
	b, err := k.MarshalText()
	if err != nil {
		return ""
	}
	return string(b)
}

// ParsePub parses the text form written by PubText.
func ParsePub(s string) (key.NodePublic, error) {
	var k key.NodePublic
	err := k.UnmarshalText([]byte(s))
	return k, err
}

// Addr reproduces tailcat's IPv6 derivation (fd7a:115c:a1e0::/48 + low 80 bits
// of k) to map accepted tunnel connections back to an allowlisted peer.
func Addr(k key.NodePublic) netip.Addr {
	var a [16]byte
	r := k.Raw32()
	a[0], a[1], a[2], a[3], a[4], a[5] = 0xfd, 0x7a, 0x11, 0x5c, 0xa1, 0xe0
	copy(a[6:], r[:10])
	return netip.AddrFrom16(a)
}

// Info is a node's public roster entry.
type Info struct {
	Name      string    `json:"name"`
	Mesh      string    `json:"mesh,omitempty"`
	Blob      string    `json:"blob"`
	ServerPub string    `json:"server_pub"`
	ClientPub string    `json:"client_pub"`
	Agent     string    `json:"agent,omitempty"`
	Kinds     []string  `json:"kinds,omitempty"`
	Note      string    `json:"note,omitempty"`
	Started   time.Time `json:"started,omitzero"` // invalidates cached tunnels across restarts at same Blob
	Seen      time.Time `json:"seen,omitzero"`
	Online    bool      `json:"online,omitempty"`
}

// ClientAddr returns the tunnel address this peer calls other nodes from.
func (i Info) ClientAddr() (netip.Addr, error) {
	k, err := ParsePub(i.ClientPub)
	if err != nil {
		return netip.Addr{}, err
	}
	return Addr(k), nil
}
