package hub

import (
	"net/netip"
	"strings"
	"testing"

	"github.com/xuy/agent-mesh/internal/config"
	"github.com/xuy/agent-mesh/internal/ident"
)

func testHub(t *testing.T) *Hub {
	t.Helper()
	t.Setenv("MESH_HOME", t.TempDir())
	return New(config.Mesh{Name: "test", Join: "k"}, func(string, ...any) {})
}

// nodeFor builds a registration for a fresh identity, along with the tunnel
// address the hub will see that node calling from.
func nodeFor(t *testing.T, name string) (ident.Info, netip.Addr, *ident.Identity) {
	t.Helper()
	id := ident.New()
	info := ident.Info{
		Name:      name,
		Blob:      "tcoBLOB-" + name,
		ServerPub: ident.PubText(id.Server.Public()),
		ClientPub: ident.PubText(id.Client.Public()),
	}
	return info, ident.Addr(id.Client.Public()), id
}

func discard() func() { return func() {} }

func TestRegisterClaimsAName(t *testing.T) {
	h := testHub(t)
	info, addr, _ := nodeFor(t, "master")
	if _, err := h.register(info, addr, false, discard(), nil); err != nil {
		t.Fatal(err)
	}
	if got := h.roster(); len(got) != 1 || got[0].Name != "master" {
		t.Fatalf("roster wrong after registration: %+v", got)
	}
}

// A name, once claimed, must belong to one identity. Otherwise anyone who can
// reach the hub could impersonate a peer by taking its name.
func TestAnotherIdentityCannotStealAName(t *testing.T) {
	h := testHub(t)
	first, addr1, _ := nodeFor(t, "master")
	if _, err := h.register(first, addr1, false, discard(), nil); err != nil {
		t.Fatal(err)
	}
	impostor, addr2, _ := nodeFor(t, "master")
	_, err := h.register(impostor, addr2, false, discard(), nil)
	if err == nil {
		t.Fatal("a different identity was allowed to claim a taken name")
	}
	if !strings.Contains(err.Error(), "already") {
		t.Fatalf("unhelpful rejection: %v", err)
	}
}

// Even if an attacker copies the victim's public ServerPub from the roster,
// they cannot hijack the name because ClientPub is bound too and proven by
// the tunnel.
func TestServerPubCopyCannotHijackNameOrSpoofCoordinator(t *testing.T) {
	h := testHub(t)
	victim, addr1, _ := nodeFor(t, "coord")
	if _, err := h.register(victim, addr1, false, discard(), nil); err != nil {
		t.Fatal(err)
	}

	// Attempt 1: same name + copied ServerPub, attacker's ClientPub.
	hijack, addr2, _ := nodeFor(t, "coord")
	hijack.ServerPub = victim.ServerPub
	if _, err := h.register(hijack, addr2, false, discard(), nil); err == nil {
		t.Fatal("attacker hijacked name by replaying victim's public ServerPub")
	}

	// Attempt 2: fresh name + copied ServerPub (coordinator auto-trust escalation).
	spoof, addr3, _ := nodeFor(t, "helper")
	spoof.ServerPub = victim.ServerPub
	if _, err := h.register(spoof, addr3, false, discard(), nil); err == nil {
		t.Fatal("attacker registered a fresh name with another node's ServerPub")
	}
}

// A node that died without closing its tunnel leaves a session the hub cannot
// see is dead. When the same identity comes back it must reclaim its own name
// rather than be locked out of it -- this is the bug that made a restarted
// agent permanently unreachable.
func TestSameIdentityReclaimsItsNameAfterAGhostSession(t *testing.T) {
	h := testHub(t)
	info, addr, _ := nodeFor(t, "opencode")
	if _, err := h.register(info, addr, false, discard(), nil); err != nil {
		t.Fatal(err)
	}
	info.Blob = "tcoBLOB-after-restart" // a restart changes the address
	if _, err := h.register(info, addr, false, discard(), nil); err != nil {
		t.Fatalf("a restarted node could not reclaim its own name: %v", err)
	}
	got := h.roster()
	if len(got) != 1 {
		t.Fatalf("the ghost session was not replaced: %+v", got)
	}
	if got[0].Blob != "tcoBLOB-after-restart" {
		t.Fatalf("peers would still dial the dead address: %q", got[0].Blob)
	}
}

// The hub trusts the tunnel, not the payload: a registration must arrive on a
// connection whose address derives from the client key it claims.
func TestRegistrationMustMatchTheConnectionItArrivedOn(t *testing.T) {
	h := testHub(t)
	info, _, _ := nodeFor(t, "master")
	_, other, _ := nodeFor(t, "someone-else")
	if _, err := h.register(info, other, false, discard(), nil); err == nil {
		t.Fatal("accepted a registration claiming a key the caller does not hold")
	}
	// An invalid/unparsed remote addr must also be refused for remote callers.
	if _, err := h.register(info, netip.Addr{}, false, discard(), nil); err == nil {
		t.Fatal("accepted a remote registration with an invalid remote address")
	}
}

func TestIncompleteRegistrationRejected(t *testing.T) {
	h := testHub(t)
	info, addr, _ := nodeFor(t, "master")
	info.Blob = ""
	if _, err := h.register(info, addr, false, discard(), nil); err == nil {
		t.Fatal("accepted a node with no address")
	}
	for _, bad := range []string{"", "../evil", "--all", "a/b"} {
		binfo, baddr, _ := nodeFor(t, bad)
		if _, err := h.register(binfo, baddr, false, discard(), nil); err == nil {
			t.Errorf("accepted invalid node name %q", bad)
		}
	}
}

func TestClaimsSurviveAHubRestart(t *testing.T) {
	home := t.TempDir()
	t.Setenv("MESH_HOME", home)

	h1 := New(config.Mesh{Name: "test", Join: "k"}, func(string, ...any) {})
	info, addr, _ := nodeFor(t, "master")
	if _, err := h1.register(info, addr, false, discard(), nil); err != nil {
		t.Fatal(err)
	}

	h2 := New(config.Mesh{Name: "test", Join: "k"}, func(string, ...any) {})
	if err := h2.LoadClaims(); err != nil {
		t.Fatal(err)
	}
	impostor, addr2, _ := nodeFor(t, "master")
	if _, err := h2.register(impostor, addr2, false, discard(), nil); err == nil {
		t.Fatal("a name claim did not survive a hub restart, so names are stealable across one")
	}
}
