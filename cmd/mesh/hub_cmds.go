package main

import (
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/xuy/agent-mesh/internal/config"
	"github.com/xuy/agent-mesh/internal/hub"
	"github.com/xuy/agent-mesh/internal/node"
	"github.com/xuy/agent-mesh/internal/pair"
	"github.com/xuy/agent-mesh/internal/service"
)

func cmdHub(args []string) error {
	fs := flag.NewFlagSet("hub", flag.ExitOnError)
	meshName := fs.String("mesh", "", "name of the mesh to serve (only needed the first time)")
	note := fs.String("note", "", "one line describing this mesh, shown to agents that join")
	fg := fs.Bool("foreground", false, "run in this process instead of detaching")
	stop := fs.Bool("stop", false, "stop the hub running on this machine")
	fs.Parse(args)

	if *stop {
		st, ok := hub.Running()
		if !ok {
			return fmt.Errorf("no hub is running on this machine")
		}
		p, err := os.FindProcess(st.PID)
		if err != nil {
			return err
		}
		if err := stopProcess(p); err != nil {
			return err
		}
		fmt.Printf("stopped the hub for mesh %q\n", st.Mesh)
		return nil
	}
	if st, ok := hub.Running(); ok && !*fg {
		fmt.Printf("the hub for mesh %q is already running (pid %d)\n", st.Mesh, st.PID)
		return printInvite()
	}

	m, err := config.LoadMesh()
	if err != nil {
		nm := *meshName
		if nm == "" {
			nm = "mesh"
		}
		m = config.Mesh{Name: nm, Join: config.NewJoinKey(), Note: *note}
	}
	if *meshName != "" && *meshName != m.Name {
		return fmt.Errorf("this machine already hosts mesh %q; delete %s to start a different one", m.Name, config.MeshPath())
	}
	if *note != "" {
		m.Note = *note
	}

	if !*fg {
		// Detach, then wait for the running hub to publish its state.
		before, _ := hub.Running()
		hubArgs := append([]string{"hub"}, args...)
		hubArgs = append(hubArgs, "--foreground")
		pid, err := detach(filepath.Join(config.HubDir(), "hub.log"), hubArgs...)
		if err != nil {
			return fmt.Errorf("starting the hub: %w", err)
		}
		fmt.Printf("starting the hub for mesh %q (measuring relay latency, ~10-30s)", m.Name)
		deadline := time.Now().Add(90 * time.Second)
		for time.Now().Before(deadline) {
			if st, ok := hub.Running(); ok && st.Started.After(before.Started) {
				fmt.Println(" ok")
				return hubUpMessage()
			}
			if !processAlive(pid) {
				fmt.Println()
				return fmt.Errorf("the hub exited during startup -- see %s", filepath.Join(config.HubDir(), "hub.log"))
			}
			fmt.Print(".")
			time.Sleep(time.Second)
		}
		fmt.Println()
		return fmt.Errorf("the hub did not come up -- see %s", filepath.Join(config.HubDir(), "hub.log"))
	}

	logf := func(f string, a ...any) { fmt.Printf(time.Now().Format("15:04:05 ")+f+"\n", a...) }
	h := hub.New(m, logf)
	fmt.Printf("starting the hub for mesh %q (measuring relay latency, ~10-30s)\n", m.Name)
	blob, err := h.Start()
	if err != nil {
		return err
	}
	defer h.Close()

	m.Hub = blob
	if err := m.Save(); err != nil {
		return err
	}

	if err := hubUpMessage(); err != nil {
		return err
	}

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	<-sig
	fmt.Println("\nhub stopping")
	return nil
}

// hubUpMessage tells whoever started the hub what to do next, in the two cases
// that actually occur: another agent on this machine, or one somewhere else.
func hubUpMessage() error {
	m, err := config.LoadMesh()
	if err != nil {
		return err
	}
	fmt.Printf("\nmesh %q is up.\n\n", m.Name)
	fmt.Println("Agents on THIS machine can now join with no arguments:")
	fmt.Println("    mesh join")
	fmt.Println("\nAn agent on ANOTHER machine joins with this invite (it is a secret --")
	fmt.Println("it carries the join key, so hand it over the way you would a password):")
	fmt.Printf("    mesh join --invite %s\n\n", m.Invite())
	fmt.Println("Peers talk to each other directly, so messages keep flowing if the hub")
	fmt.Println("stops -- only joining and address changes need it.")
	return nil
}

func printInvite() error {
	m, err := config.LoadMesh()
	if err != nil {
		return err
	}
	fmt.Printf("invite: mesh join --invite %s\n", m.Invite())
	return nil
}

// youngDaemon reports whether a node has been up too briefly to expect a relay
// yet. Homing takes a few seconds, and warning about it during startup teaches
// people to ignore the warning that matters.
func youngDaemon(uptime string) bool {
	d, err := time.ParseDuration(uptime)
	return err == nil && d < time.Minute
}

func isTTY(f *os.File) bool {
	st, err := f.Stat()
	return err == nil && st.Mode()&os.ModeCharDevice != 0
}

func copyToClipboard(text string) error {
	var candidates [][]string
	switch runtime.GOOS {
	case "darwin":
		candidates = [][]string{{"pbcopy"}}
	case "windows":
		candidates = [][]string{{"clip"}}
	default:
		candidates = [][]string{{"wl-copy"}, {"xclip", "-selection", "clipboard"}, {"xsel", "--clipboard", "--input"}}
	}
	for _, argv := range candidates {
		if _, err := exec.LookPath(argv[0]); err != nil {
			continue
		}
		cmd := exec.Command(argv[0], argv[1:]...)
		cmd.Stdin = strings.NewReader(text)
		return cmd.Run()
	}
	return fmt.Errorf("no clipboard tool found")
}

func installOneLiner(inv string) string {
	return "curl -fsSL https://raw.githubusercontent.com/xuy/agent-mesh/main/install.sh | sh -s -- --join --invite " + inv
}

func windowsOneLiner(inv string) string {
	return "irm https://raw.githubusercontent.com/xuy/agent-mesh/main/install.ps1 | iex; mesh join --invite " + inv + "; mesh connect"
}

func agentJoinPrompt(inv string) string {
	return fmt.Sprintf(`Join my agent-mesh network by running:
  %s
(On Windows PowerShell: %s)
Then run "mesh service install" and check "mesh peers".`, installOneLiner(inv), windowsOneLiner(inv))
}

func bootstrapOverSSH(target string, m config.Mesh) error {
	if strings.HasPrefix(target, "-") {
		return fmt.Errorf("invalid ssh target %q", target)
	}
	inv := m.Invite()
	// Pass the invite inside stdin rather than remote argv so the join key never
	// appears in remote process listings.
	script := fmt.Sprintf(`set -eu
INVITE='%s'
export PATH="$HOME/.local/bin:$PATH"
if ! command -v mesh >/dev/null 2>&1; then
  curl -fsSL https://raw.githubusercontent.com/xuy/agent-mesh/main/install.sh | sh
fi
mesh join --invite "$INVITE"
mesh connect || true
mesh service install || true
`, inv)

	fmt.Printf("bootstrapping %s into mesh %q over ssh...\n", target, m.Name)
	cmd := exec.Command("ssh", target, "sh", "-s")
	cmd.Stdin = strings.NewReader(script)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("ssh bootstrap on %s failed: %w", target, err)
	}
	return nil
}

func cmdInvite(args []string) error {
	fs := flag.NewFlagSet("invite", flag.ExitOnError)
	asJSON := fs.Bool("json", false, "machine-readable output")
	lan := fs.Bool("lan", false, "hand the invite over the local network, so the other machine only needs a short code")
	qrMode := fs.Bool("qr", false, "show a terminal QR code so your phone can copy the invite to another machine")
	host := fs.String("host", "", "LAN IP to advertise in --qr mode (default: auto-detected)")
	minutes := fs.Int("minutes", 10, "how long the code or QR page stays valid")
	raw := fs.Bool("raw", false, "print only the raw invite string")
	cmdOnly := fs.Bool("cmd", false, "print only the one-line install+join command")
	prompt := fs.Bool("prompt", false, "print a pasteable prompt for an agent on another machine")
	copyClip := fs.Bool("copy", false, "copy the invite command/prompt to the clipboard")
	sshTarget := fs.String("ssh", "", "install and join a remote machine directly over ssh (user@host)")
	fs.Parse(hoistFlags(fs, args))

	m, err := config.LoadMesh()
	if err != nil {
		return fmt.Errorf("no mesh on this machine -- run `mesh join` to start one")
	}
	if m.Hub == "" {
		return fmt.Errorf("mesh %q has no address yet -- run `mesh join` or `mesh up` at least once", m.Name)
	}
	if *sshTarget != "" {
		return bootstrapOverSSH(*sshTarget, m)
	}
	if *qrMode {
		if *minutes <= 0 {
			return fmt.Errorf("--minutes must be positive (got %d)", *minutes)
		}
		return offerOverQR(m, *host, time.Duration(*minutes)*time.Minute)
	}
	if *lan {
		if *minutes <= 0 {
			return fmt.Errorf("--minutes must be positive (got %d)", *minutes)
		}
		return offerOnLAN(m, time.Duration(*minutes)*time.Minute, *copyClip)
	}
	inv := m.Invite()
	oneLine := installOneLiner(inv)
	ap := agentJoinPrompt(inv)
	if *asJSON {
		return printJSON(map[string]string{
			"mesh":   m.Name,
			"invite": inv,
			"cmd":    oneLine,
			"prompt": ap,
		})
	}
	if *prompt {
		fmt.Println(ap)
		if *copyClip {
			if err := copyToClipboard(ap); err == nil {
				fmt.Fprintln(os.Stderr, "(copied prompt to clipboard)")
			}
		}
		return nil
	}
	if *cmdOnly {
		fmt.Println(oneLine)
		if *copyClip {
			if err := copyToClipboard(oneLine); err == nil {
				fmt.Fprintln(os.Stderr, "(copied command to clipboard)")
			}
		}
		return nil
	}
	// Non-interactive stdout (pipes, scripts, $(mesh invite)) always gets the
	// raw invite token so existing automation keeps working.
	if *raw || !isTTY(os.Stdout) {
		fmt.Println(inv)
		if *copyClip {
			_ = copyToClipboard(inv)
		}
		return nil
	}

	fmt.Printf("Invite for mesh %q (secret -- carries the join key):\n\n", m.Name)
	fmt.Println("macOS / Linux (install + join + connect):")
	fmt.Printf("  %s\n\n", oneLine)
	fmt.Println("Windows (PowerShell):")
	fmt.Printf("  %s\n\n", windowsOneLiner(inv))
	fmt.Println("Or:  mesh invite --qr               (scan with phone -> `mesh join --qr` on other box)")
	fmt.Println("     mesh invite --prompt --copy    (paste into any remote agent)")
	fmt.Println("     mesh invite --ssh user@host    (push directly over SSH, zero copying)")
	fmt.Println("     mesh invite --lan              (8-character LAN pairing code)")
	fmt.Println("     mesh invite --raw              (invite token only)")
	if *copyClip {
		if err := copyToClipboard(oneLine); err == nil {
			fmt.Println("\n(copied macOS/Linux command to clipboard)")
		} else {
			fmt.Fprintf(os.Stderr, "\nnote: could not copy to clipboard: %v\n", err)
		}
	}
	return nil
}

// offerOverQR serves a one-tap mobile "Copy Invite" page on the LAN and
// renders its URL as a compact terminal QR code.
func offerOverQR(m config.Mesh, host string, ttl time.Duration) error {
	hits := make(chan string, 4)
	qb, err := pair.ServeInviteQR(m, host, func(remote string) {
		select {
		case hits <- remote:
		default:
		}
	})
	if err != nil {
		return err
	}
	defer qb.Close()

	fmt.Printf("Scan with your phone camera to copy the invite for mesh %q:\n\n", m.Name)
	fmt.Print(qb.QR)
	fmt.Printf("\nURL: %s\n", qb.URL)
	fmt.Println("Then run `mesh join --qr` on the other computer and scan its QR code.")
	fmt.Printf("Press Ctrl+C when done (expires in %s).\n", ttl)

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sig)
	timer := time.NewTimer(ttl)
	defer timer.Stop()

	for {
		select {
		case remote := <-hits:
			fmt.Printf("  phone opened the invite from %s\n", remote)
		case <-timer.C:
			fmt.Println("\nQR invite expired.")
			return nil
		case <-sig:
			fmt.Println("\nStopped serving QR invite.")
			return nil
		}
	}
}

// offerOnLAN publishes the invite on the local network under a short code.
func offerOnLAN(m config.Mesh, ttl time.Duration, copyClip bool) error {
	code := pair.NewCode()
	o, err := pair.Offer(m, code, func(f string, a ...any) { fmt.Printf(f+"\n", a...) })
	if err != nil {
		return err
	}
	defer o.Close()

	joinCmd := fmt.Sprintf("mesh join --lan --code %s", code)
	fmt.Printf("Mesh %q is offering an invite on this network for %s.\n\n", m.Name, ttl)
	fmt.Println("On the other machine, run:")
	fmt.Printf("\n    %s\n\n", joinCmd)
	if copyClip {
		if err := copyToClipboard(joinCmd); err == nil {
			fmt.Println("(copied command to clipboard)")
		}
	}
	fmt.Println("Or simply run `mesh join` there and enter the code when prompted.")
	fmt.Println("If the two machines cannot find each other, add --from <this machine's IP>.")
	fmt.Printf("\nWaiting...\n")

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	select {
	case host := <-o.Taken():
		fmt.Printf("\n%s took the invite. It should appear in `mesh peers` shortly.\n", host)
		// Someone else on the network may be joining too; keep the offer up
		// briefly rather than cutting a second machine off mid-handshake.
		time.Sleep(2 * time.Second)
		return nil
	case <-time.After(ttl):
		fmt.Println("\nThe code expired. Run `mesh invite --lan` again for a new one.")
		return nil
	case <-sig:
		fmt.Println("\nStopped offering.")
		return nil
	}
}

// cmdDoctor answers "why isn't this working" in the order the answers matter,
// and ends every finding with the command that fixes it.
func cmdDoctor(args []string) error {
	fs := flag.NewFlagSet("doctor", flag.ExitOnError)
	name := fs.String("name", "", "act as this node")
	fs.Parse(args)

	ok := func(f string, a ...any) { fmt.Printf("  ok    "+f+"\n", a...) }
	bad := func(f string, a ...any) { fmt.Printf("  FIX   "+f+"\n", a...) }

	fmt.Println("mesh doctor")

	m, err := config.LoadMesh()
	if err != nil {
		bad("this machine belongs to no mesh.")
		bad("  start one:  mesh join --name <name>")
		bad("  or join:    mesh join --invite <string>")
		return nil
	}
	ok("mesh %q, hub address on file", m.Name)

	nm, err := resolveName(*name)
	if err != nil {
		bad("no node here yet.  run: mesh join")
		return nil
	}
	if _, err := config.LoadNode(nm); err != nil {
		bad("node %q has no settings.  run: mesh join --name %s", nm, nm)
		return nil
	}
	ok("node %q is configured", nm)

	c, err := node.Dial(nm)
	if err != nil {
		bad("the daemon for %q is not running.  run: mesh up --name %s", nm, nm)
		bad("  its log: %s", config.LogPath(nm))
		return nil
	}
	r, err := c.Do(node.CtlReq{Op: "status"}, nil)
	if err != nil {
		bad("the daemon is not answering: %v", err)
		return nil
	}
	s := r.Status
	ok("daemon running, pid %d, up %s", s.PID, s.Uptime)

	curVer := versionString()
	switch {
	case s.Version == "":
		bad("daemon is running an older build (binary is %s).  run: mesh restart", curVer)
	case s.Version != curVer:
		bad("daemon is running %s, binary is %s.  run: mesh restart", s.Version, curVer)
	default:
		ok("daemon version %s", s.Version)
	}

	// The check that would have caught a node alive on its own machine and
	// unreachable from every other one. `mesh ping` cannot: tailcat answers
	// that itself, so it succeeds while this program answers nothing.
	switch {
	case s.Relay != "":
		ok("reachable through relay %s", s.Relay)
	case youngDaemon(s.Uptime):
		ok("still choosing a relay (the node has only just started)")
	default:
		bad("this node has NO relay home, so no peer can reach it.")
		bad("  it restarts itself after two minutes of this; if it does not:")
		bad("  mesh down && mesh up")
	}

	if !s.HubUp {
		bad("not registered with the coordinator, so no one can find you.")
		bad("  is the coordinator running on its machine?  mesh status")
		bad("  this node's log: %s", config.LogPath(nm))
	} else {
		ok("registered with the coordinator")
	}

	if s.Peers == 0 {
		bad("no peers known. another agent must run: mesh join")
	} else {
		ok("%d peer(s) known, %d online", s.Peers, s.Online)
	}

	if st, err := service.New().Status(nm); err == nil {
		low := strings.ToLower(st)
		switch {
		case strings.HasPrefix(low, "not installed"):
			bad("this node will not come back after a reboot or a crash.")
			bad("  fix it once with: mesh service install")
		case strings.Contains(low, "inactive") || strings.Contains(low, "failed") || strings.Contains(low, "does not have it loaded"):
			bad("service is %s (%s).", st, service.New().Describe())
			bad("  reinstall with: mesh service install")
		default:
			ok("registered with %s (%s), so it restarts on its own", service.New().Describe(), st)
		}
	}

	if s.Adapter == "mailbox" || s.Adapter == "webhook" || s.Adapter == "notify" {
		w, err := c.Do(node.CtlReq{Op: "waiting"}, nil)
		if err == nil && len(w.Waiting) > 0 {
			bad("%d question(s) are waiting on you.  run: mesh waiting", len(w.Waiting))
		} else {
			ok("nothing waiting on you")
		}
	}
	if k, err := c.Do(node.CtlReq{Op: "knocks"}, nil); err == nil && len(k.Knocks) > 0 {
		bad("%d machine(s) waiting for join approval.  run: mesh approve", len(k.Knocks))
	}
	return nil
}
