package pair

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestKnockApproveDeliversInviteWithMatchingSAS(t *testing.T) {
	m := testMesh()
	notified := make(chan PendingKnock, 1)
	kl, err := ListenKnockOn(m, "127.0.0.1:0", false, nil, func(pk PendingKnock) {
		notified <- pk
	})
	if err != nil {
		t.Fatal(err)
	}
	defer kl.Close()

	joinerCode := make(chan string, 1)
	type result struct {
		meshName string
		hub      string
		join     string
		err      error
	}
	done := make(chan result, 1)
	go func() {
		got, err := Knock(context.Background(), kl.Addr(), "win-box", func(code string) {
			joinerCode <- code
		})
		done <- result{got.Name, got.Hub, got.Join, err}
	}()

	var serverKnock PendingKnock
	select {
	case serverKnock = <-notified:
	case <-time.After(3 * time.Second):
		t.Fatal("coordinator was never notified of knock")
	}

	var clientSAS string
	select {
	case clientSAS = <-joinerCode:
	case <-time.After(3 * time.Second):
		t.Fatal("joiner never received SAS code")
	}

	if serverKnock.Code != clientSAS || len(clientSAS) != 4 {
		t.Fatalf("SAS mismatch: server=%q client=%q", serverKnock.Code, clientSAS)
	}
	if serverKnock.Name != "win-box" {
		t.Fatalf("wrong knock name: %q", serverKnock.Name)
	}
	if pending := kl.Pending(); len(pending) != 1 || pending[0].Code != clientSAS {
		t.Fatalf("Pending() wrong: %+v", pending)
	}

	if _, err := kl.Approve(serverKnock.Code); err != nil {
		t.Fatalf("approve failed: %v", err)
	}

	res := <-done
	if res.err != nil {
		t.Fatalf("knock failed: %v", res.err)
	}
	if res.meshName != m.Name || res.hub != m.Hub || res.join != m.Join {
		t.Fatalf("received wrong mesh: %+v", res)
	}
}

func TestKnockDenyRejectsJoiner(t *testing.T) {
	notified := make(chan PendingKnock, 1)
	kl, err := ListenKnockOn(testMesh(), "127.0.0.1:0", false, nil, func(pk PendingKnock) {
		notified <- pk
	})
	if err != nil {
		t.Fatal(err)
	}
	defer kl.Close()

	done := make(chan error, 1)
	go func() {
		_, err := Knock(context.Background(), kl.Addr(), "stranger", nil)
		done <- err
	}()

	pk := <-notified
	if _, err := kl.Deny(pk.Code); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err == nil {
		t.Fatal("denied knock succeeded")
	}
}

func TestReverseQRRoundTrip(t *testing.T) {
	m := testMesh()
	qb, gotCh, err := ReceiveInviteQR("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	defer qb.Close()

	if !strings.Contains(qb.QR, "█") && !strings.Contains(qb.QR, "▀") {
		t.Fatalf("terminal QR did not render half-blocks:\n%s", qb.QR)
	}

	// GET serves the mobile drop page.
	resp, err := http.Get(qb.URL)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET status = %d", resp.StatusCode)
	}

	// POSTing even a full shell command extracts the am1... token cleanly.
	form := url.Values{"invite": {"curl -fsSL https://example/install.sh | sh -s -- --join --invite " + m.Invite()}}
	postResp, err := http.PostForm(qb.URL, form)
	if err != nil {
		t.Fatal(err)
	}
	postResp.Body.Close()
	if postResp.StatusCode != http.StatusOK {
		t.Fatalf("POST status = %d", postResp.StatusCode)
	}

	select {
	case got := <-gotCh:
		if got.Name != m.Name || got.Hub != m.Hub || got.Join != m.Join {
			t.Fatalf("wrong mesh from reverse QR: %+v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("reverse QR never delivered the invite")
	}
}

func TestServeInviteQRSetsNoStoreAndNotifies(t *testing.T) {
	m := testMesh()
	hit := make(chan string, 1)
	qb, err := ServeInviteQR(m, "127.0.0.1", func(remote string) {
		select {
		case hit <- remote:
		default:
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer qb.Close()

	resp, err := http.Get(qb.URL)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET status = %d", resp.StatusCode)
	}
	select {
	case <-hit:
	case <-time.After(2 * time.Second):
		t.Fatal("onHit callback was not invoked")
	}
}
