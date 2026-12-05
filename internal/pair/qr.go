package pair

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"html"
	"net"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/xuy/agent-mesh/internal/config"
	"rsc.io/qr"
)

// RenderTerminalQR renders text as a compact UTF-8 half-block QR code with
// explicit black-on-white ANSI colors so phone cameras scan it reliably on
// both dark and light terminal themes.
func RenderTerminalQR(text string) (string, error) {
	code, err := qr.Encode(text, qr.L)
	if err != nil {
		return "", err
	}
	const quiet = 2
	size := code.Size
	total := size + quiet*2
	black := func(x, y int) bool {
		x -= quiet
		y -= quiet
		if x < 0 || y < 0 || x >= size || y >= size {
			return false
		}
		return code.Black(x, y)
	}

	var b strings.Builder
	const (
		inkOnPaper = "\x1b[30;47m"
		reset      = "\x1b[0m"
	)
	for y := 0; y < total; y += 2 {
		b.WriteString(inkOnPaper)
		for x := 0; x < total; x++ {
			top := black(x, y)
			bot := y+1 < total && black(x, y+1)
			switch {
			case top && bot:
				b.WriteRune('█')
			case top && !bot:
				b.WriteRune('▀')
			case !top && bot:
				b.WriteRune('▄')
			default:
				b.WriteRune(' ')
			}
		}
		b.WriteString(reset)
		b.WriteByte('\n')
	}
	return b.String(), nil
}

// LocalIP picks the machine's primary non-loopback IPv4 address for LAN QR URLs.
func LocalIP() (string, error) {
	// Asking the OS routing table for a UDP route sends no packets and picks
	// the active Wi-Fi/Ethernet interface even when VPN/bridge NICs exist.
	if c, err := net.Dial("udp4", "1.1.1.1:80"); err == nil {
		addr := c.LocalAddr().(*net.UDPAddr).IP
		c.Close()
		if ip := addr.To4(); ip != nil && !ip.IsLoopback() {
			return ip.String(), nil
		}
	}
	ifaces, err := net.Interfaces()
	if err != nil {
		return "", err
	}
	for _, ifi := range ifaces {
		if ifi.Flags&net.FlagUp == 0 || ifi.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, _ := ifi.Addrs()
		for _, a := range addrs {
			if ipn, ok := a.(*net.IPNet); ok {
				if ip := ipn.IP.To4(); ip != nil && !ip.IsLoopback() {
					return ip.String(), nil
				}
			}
		}
	}
	return "", fmt.Errorf("could not determine a local LAN IP address (pass --host <ip>)")
}

func randomToken() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

var inviteTokenRe = regexp.MustCompile(`am1\.[a-zA-Z0-9_-]+\.tc[a-zA-Z0-9_-]+\.[a-zA-Z0-9_-]+`)

// ExtractInvite pulls an am1.<mesh>.<hub>.<join> invite out of pasted text
// (whether raw token, shell one-liner, or agent prompt).
func ExtractInvite(s string) string {
	if m := inviteTokenRe.FindString(s); m != "" {
		return m
	}
	return strings.TrimSpace(s)
}

// QRBridge is a short-lived local HTTP endpoint paired with a terminal QR code.
type QRBridge struct {
	URL string
	QR  string

	srv  *http.Server
	ln   net.Listener
	once sync.Once
}

// Close shuts down the local HTTP server.
func (q *QRBridge) Close() {
	q.once.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = q.srv.Shutdown(ctx)
		_ = q.ln.Close()
	})
}

func listenQR(hostOverride string) (net.Listener, string, string, error) {
	host := strings.TrimSpace(hostOverride)
	if host == "" {
		var err error
		host, err = LocalIP()
		if err != nil {
			return nil, "", "", err
		}
	}
	ln, err := net.Listen("tcp4", ":0")
	if err != nil {
		return nil, "", "", err
	}
	port := ln.Addr().(*net.TCPAddr).Port
	token := randomToken()
	url := fmt.Sprintf("http://%s/%s", net.JoinHostPort(host, fmt.Sprint(port)), token)
	return ln, "/" + token, url, nil
}

// ServeInviteQR starts a local HTTP page showing a one-tap Copy Invite button
// for a phone camera to scan (`mesh invite --qr`).
func ServeInviteQR(m config.Mesh, hostOverride string, onHit func(remote string)) (*QRBridge, error) {
	ln, path, url, err := listenQR(hostOverride)
	if err != nil {
		return nil, err
	}
	qrText, err := RenderTerminalQR(url)
	if err != nil {
		ln.Close()
		return nil, err
	}
	inv := m.Invite()
	page := inviteHTML(m.Name, inv)

	mux := http.NewServeMux()
	mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if onHit != nil {
			host, _, _ := net.SplitHostPort(r.RemoteAddr)
			onHit(host)
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write([]byte(page))
	})

	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	qb := &QRBridge{URL: url, QR: qrText, srv: srv, ln: ln}
	go func() { _ = srv.Serve(ln) }()
	return qb, nil
}

// ReceiveInviteQR starts a one-shot local HTTP drop-box and prints a terminal
// QR code so a phone can scan the receiving computer and POST the invite back
// (`mesh join --qr`).
func ReceiveInviteQR(hostOverride string) (*QRBridge, <-chan config.Mesh, error) {
	ln, path, url, err := listenQR(hostOverride)
	if err != nil {
		return nil, nil, err
	}
	qrText, err := RenderTerminalQR(url)
	if err != nil {
		ln.Close()
		return nil, nil, err
	}

	got := make(chan config.Mesh, 1)
	var deliverOnce sync.Once

	mux := http.NewServeMux()
	mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		switch r.Method {
		case http.MethodGet:
			_, _ = w.Write([]byte(receiveHTML(path, "")))
		case http.MethodPost:
			r.Body = http.MaxBytesReader(w, r.Body, 16*1024)
			if err := r.ParseForm(); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(receiveHTML(path, "Could not read form input.")))
				return
			}
			raw := ExtractInvite(r.FormValue("invite"))
			m, err := config.ParseInvite(raw)
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(receiveHTML(path, err.Error())))
				return
			}
			_, _ = w.Write([]byte(receivedOKHTML(m.Name)))
			deliverOnce.Do(func() {
				got <- m
			})
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	})

	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	qb := &QRBridge{URL: url, QR: qrText, srv: srv, ln: ln}
	go func() { _ = srv.Serve(ln) }()
	return qb, got, nil
}

const baseStyle = `
:root { color-scheme: light dark; font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", sans-serif; }
body { max-width: 480px; margin: 24px auto; padding: 0 18px; line-height: 1.45; }
h1 { font-size: 1.35rem; margin-bottom: 0.35rem; }
p { opacity: 0.82; font-size: 0.95rem; }
textarea { width: 100%; box-sizing: border-box; font-family: ui-monospace, SFMono-Regular, Menlo, monospace; font-size: 0.85rem; padding: 12px; border-radius: 10px; border: 1px solid #8886; background: transparent; color: inherit; }
button { width: 100%; margin-top: 12px; padding: 14px; font-size: 1.05rem; font-weight: 600; border: 0; border-radius: 12px; background: #2563eb; color: #fff; cursor: pointer; }
button:active { opacity: 0.85; }
.err { color: #dc2626; font-weight: 500; margin-top: 10px; }
.ok { color: #16a34a; font-weight: 600; font-size: 1.1rem; }
code { font-family: ui-monospace, SFMono-Regular, Menlo, monospace; font-size: 0.9em; }
`

func inviteHTML(meshName, inv string) string {
	return fmt.Sprintf(`<!doctype html>
<html><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>agent-mesh invite</title><style>%s</style></head>
<body>
<h1>Mesh: %s</h1>
<p>Copy this invite, then run <code>mesh join --qr</code> on the other computer and scan its QR code.</p>
<textarea id="inv" rows="5" readonly>%s</textarea>
<button id="btn" type="button" onclick="copyInv()">Copy Invite</button>
<p id="msg"></p>
<script>
function copyInv() {
  var el = document.getElementById('inv');
  el.focus(); el.select(); el.setSelectionRange(0, el.value.length);
  var ok = false;
  try { ok = document.execCommand('copy'); } catch (e) {}
  if (ok) { done(); return; }
  if (navigator.clipboard && navigator.clipboard.writeText) {
    navigator.clipboard.writeText(el.value).then(done).catch(fallback);
  } else { fallback(); }
}
function done() {
  document.getElementById('btn').textContent = 'Copied!';
  document.getElementById('msg').textContent = 'Now scan the QR code from "mesh join --qr" on the other computer.';
}
function fallback() {
  document.getElementById('msg').textContent = 'Tap and hold the box above to copy.';
}
</script>
</body></html>`, baseStyle, html.EscapeString(meshName), html.EscapeString(inv))
}

func receiveHTML(action, errMsg string) string {
	errBlock := ""
	if errMsg != "" {
		errBlock = `<p class="err">` + html.EscapeString(errMsg) + `</p>`
	}
	return fmt.Sprintf(`<!doctype html>
<html><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>Join agent-mesh</title><style>%s</style></head>
<body>
<h1>Send invite to computer</h1>
<p>Paste the invite string (or full invite command) from your phone clipboard:</p>
<form method="POST" action="%s">
<textarea name="invite" rows="5" placeholder="am1...." autofocus required></textarea>
<button type="submit">Join Mesh</button>
%s
</form>
</body></html>`, baseStyle, html.EscapeString(action), errBlock)
}

func receivedOKHTML(meshName string) string {
	return fmt.Sprintf(`<!doctype html>
<html><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>Joined agent-mesh</title><style>%s</style></head>
<body>
<p class="ok">&#x2713; Sent invite for "%s" to your computer.</p>
<p>You can close this tab now.</p>
</body></html>`, baseStyle, html.EscapeString(meshName))
}
