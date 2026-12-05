package main

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/xuy/agent-mesh/internal/config"
	"github.com/xuy/agent-mesh/internal/ident"
	"github.com/xuy/agent-mesh/internal/node"
	"github.com/xuy/agent-mesh/internal/pair"
	"github.com/xuy/agent-mesh/internal/service"
)

// resolveName picks which local node a command acts as: an explicit flag, then
// $MESH_NAME, then the last node joined on this machine.
func resolveName(flagName string) (string, error) {
	nm := flagName
	if nm == "" {
		nm = config.Current()
	}
	if nm == "" {
		return "", fmt.Errorf("no node on this machine yet -- run `mesh join` to create one")
	}
	if err := config.ValidateNodeName(nm); err != nil {
		return "", err
	}
	return nm, nil
}

// detectAgent guesses what software is running this command, so a joining agent
// does not have to be told what it is.
func detectAgent() string {
	switch {
	case os.Getenv("CLAUDECODE") != "" || os.Getenv("CLAUDE_CODE_ENTRYPOINT") != "":
		return "claude-code"
	case os.Getenv("OPENCODE") != "" || os.Getenv("OPENCODE_BIN_PATH") != "" || os.Getenv("OPENCODE_APP_INFO") != "":
		return "opencode"
	case os.Getenv("CODEX_SANDBOX") != "" || os.Getenv("CODEX_THREAD_ID") != "" || os.Getenv("CODEX_CI") != "":
		return "codex"
	case os.Getenv("GEMINI_CLI") != "":
		return "gemini-cli"
	case os.Getenv("ANTIGRAVITY_AGENT") != "" || os.Getenv("AGY_SESSION_ID") != "":
		return "antigravity"
	case os.Getenv("CURSOR_AGENT") != "" || os.Getenv("CURSOR_TRACE_ID") != "":
		return "cursor"
	default:
		return "agent"
	}
}

// defaultMeshName names a brand-new mesh after the machine that started it,
// which is almost always what a single person wants and is easy to change.
func defaultMeshName() string {
	h, _ := os.Hostname()
	h = strings.TrimSuffix(strings.ToLower(h), ".local")
	if h == "" {
		return "mesh"
	}
	return h
}

func defaultName(agent string) string {
	if agent != "agent" {
		return agent
	}
	h, _ := os.Hostname()
	h = strings.TrimSuffix(strings.ToLower(h), ".local")
	if h == "" {
		h = "agent"
	}
	return h
}

func cmdJoin(args []string) error {
	fs := flag.NewFlagSet("join", flag.ExitOnError)
	name := fs.String("name", "", "this node's name on the mesh (must be unique)")
	invite := fs.String("invite", "", "invite string from `mesh invite` on a machine already in the mesh")
	meshName := fs.String("mesh", "", "name for a new mesh, if this is the first node")
	lan := fs.Bool("lan", false, "find the mesh on the local network instead of pasting an invite")
	code := fs.String("code", "", "the short code shown by `mesh invite --lan` on the other machine")
	knock := fs.Bool("knock", false, "knock on a LAN mesh and wait for `mesh approve <code>` on the coordinator")
	qrMode := fs.Bool("qr", false, "show a terminal QR code so your phone can send the invite to this machine")
	host := fs.String("host", "", "LAN IP to advertise in --qr mode (default: auto-detected)")
	from := fs.String("from", "", "the other machine's address, if the two cannot find each other")
	agent := fs.String("agent", "", "what software is behind this node (default: detected)")
	execCmd := fs.String("exec", "", "answer questions by running this shell command instead of parking them for a human")
	webhook := fs.String("webhook", "", "deliver questions to a resident agent's local API, e.g. http://127.0.0.1:8080/api/sessions/main/messages")
	webhookHdr := fs.String("webhook-header", "", "header the local API needs, e.g. \"Authorization: Bearer <token>\"")
	webhookAsync := fs.Bool("webhook-async", false, "the local API only acknowledges; the answer comes back later via `mesh reply`")
	notify := fs.String("notify", "", "park questions for `mesh reply`, but run this command first so someone notices")
	note := fs.String("note", "", "one line telling other agents what you are for")
	wait := fs.Duration("wait", 90*time.Second, "how long to wait for the tunnel to come up")
	fs.Parse(args)

	if *qrMode {
		m, err := receiveOverQR(*host)
		if err != nil {
			return err
		}
		if err := m.Save(); err != nil {
			return err
		}
		fmt.Printf("received invite for mesh %q\n", m.Name)
	} else if *knock {
		ag := *agent
		if ag == "" {
			ag = detectAgent()
		}
		nm := *name
		if nm == "" {
			nm = defaultName(ag)
		}
		m, err := knockOnLAN(nm, *from)
		if err != nil {
			return err
		}
		if err := m.Save(); err != nil {
			return err
		}
		fmt.Printf("joined mesh %q\n", m.Name)
	} else if *lan || *code != "" || *from != "" {
		m, err := fetchOverLAN(*code, *from)
		if err != nil {
			return err
		}
		if err := m.Save(); err != nil {
			return err
		}
		fmt.Printf("found mesh %q on this network\n", m.Name)
	} else if *invite != "" {
		m, err := config.ParseInvite(pair.ExtractInvite(*invite))
		if err != nil {
			return err
		}
		if err := m.Save(); err != nil {
			return err
		}
		fmt.Printf("joined mesh %q\n", m.Name)
	}
	// No mesh here and no invite: check LAN briefly when interactive so a user
	// on a second machine can knock & approve instead of founding a second mesh.
	m, err := config.LoadMesh()
	founding := false
	if err != nil {
		if *meshName == "" && *invite == "" && !*lan && !*knock && !*qrMode && *code == "" && *from == "" && isTTY(os.Stdin) {
			ag := *agent
			if ag == "" {
				ag = detectAgent()
			}
			nm := *name
			if nm == "" {
				nm = defaultName(ag)
			}
			if discovered, ok, derr := maybeJoinFromLAN(nm); derr != nil {
				return derr
			} else if ok {
				m = discovered
				if err := m.Save(); err != nil {
					return err
				}
				fmt.Printf("joined mesh %q\n", m.Name)
				err = nil
			}
		}
	}
	if err != nil {
		nm := *meshName
		if nm == "" {
			nm = defaultMeshName()
		}
		m = config.Mesh{Name: nm, Join: config.NewJoinKey()}
		founding = true
	} else if *meshName != "" && *meshName != m.Name {
		return fmt.Errorf("this machine already belongs to mesh %q; delete %s to start a different one", m.Name, config.MeshPath())
	}

	ag := *agent
	if ag == "" {
		ag = detectAgent()
	}
	nm := *name
	if nm == "" {
		nm = defaultName(ag)
	}
	if err := config.ValidateNodeName(nm); err != nil {
		return err
	}

	prevCfg, hadPrev := config.LoadNode(nm)
	cfg := prevCfg
	if hadPrev != nil {
		cfg = config.Node{Name: nm}
	}
	cfg.Name, cfg.Mesh = nm, m.Name
	if ag != "" {
		cfg.Agent = ag
	}
	if *note != "" {
		cfg.Note = *note
	}
	switch {
	case *webhook != "":
		cfg.Adapter, cfg.WebhookURL = "webhook", *webhook
		cfg.WebhookHeader, cfg.WebhookAsync = *webhookHdr, *webhookAsync
	case *notify != "":
		cfg.Adapter, cfg.Exec = "notify", *notify
	case *execCmd != "":
		cfg.Adapter, cfg.Exec = "exec", *execCmd
	case cfg.Adapter == "":
		cfg.Adapter = "mailbox"
	}
	if founding {
		m.Coordinator = nm
		if err := m.Save(); err != nil {
			return err
		}
		fmt.Printf("created mesh %q with %s as its coordinator\n", m.Name, nm)
	}
	if err := ensureIdentity(nm); err != nil {
		return err
	}
	if err := cfg.Save(); err != nil {
		return err
	}
	if err := config.SetCurrent(nm); err != nil {
		return err
	}

	settingsChanged := hadPrev == nil && (prevCfg.Adapter != cfg.Adapter ||
		prevCfg.Exec != cfg.Exec ||
		prevCfg.WebhookURL != cfg.WebhookURL ||
		prevCfg.WebhookHeader != cfg.WebhookHeader ||
		prevCfg.WebhookAsync != cfg.WebhookAsync ||
		prevCfg.Note != cfg.Note)

	if _, err := node.Dial(nm); err == nil {
		if settingsChanged {
			fmt.Printf("restarting %s to apply the new settings...\n", nm)
			if err := restartDaemon(nm, *wait); err != nil {
				return err
			}
		} else {
			fmt.Printf("%s is already on mesh %q\n", nm, m.Name)
		}
	} else {
		if err := spawnDaemon(nm, *wait); err != nil {
			return err
		}
	}
	return joinSummary(nm, m.Name)
}

func maybeJoinFromLAN(nodeName string) (config.Mesh, bool, error) {
	var zero config.Mesh
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	found, err := pair.Discover(ctx, 1500*time.Millisecond)
	if err != nil || len(found) == 0 {
		return zero, false, nil
	}
	// Prefer an active `mesh invite --lan` code offer if one is up; otherwise
	// use passive Knock & Approve against the running coordinator daemon.
	for _, f := range found {
		if f.Mode == pair.ModeCode {
			fmt.Printf("Found mesh %q offering a pairing code on this network.\n", f.Mesh)
			fmt.Print("Enter its 8-character code (or press Enter to start a new mesh): ")
			line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
			code := pair.NormalizeCode(line)
			if code == "" {
				return zero, false, nil
			}
			m, err := fetchOverLAN(code, f.Addr)
			if err != nil {
				return zero, false, err
			}
			return m, true, nil
		}
	}
	target := found[0]
	fmt.Printf("Found mesh %q on this network.\n", target.Mesh)
	fmt.Print("Request to join it? [Y/n]: ")
	line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
	ans := strings.ToLower(strings.TrimSpace(line))
	if ans == "n" || ans == "no" {
		return zero, false, nil
	}
	m, err := knockAt(target.Mesh, target.Addr, nodeName)
	if err != nil {
		return zero, false, err
	}
	return m, true, nil
}

func knockOnLAN(nodeName, from string) (config.Mesh, error) {
	var zero config.Mesh
	if from != "" {
		return knockAt("mesh", from, nodeName)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	fmt.Print("looking for a mesh on this network...")
	found, err := pair.Discover(ctx, 3*time.Second)
	fmt.Println()
	if err != nil {
		return zero, fmt.Errorf("%w -- try again with --from <coordinator IP:port>", err)
	}
	for _, f := range found {
		if f.Mode == pair.ModeKnock {
			return knockAt(f.Mesh, f.Addr, nodeName)
		}
	}
	return zero, fmt.Errorf("no mesh coordinator answered on this network (try `mesh join --qr` or `mesh join --invite <string>`)")
}

func knockAt(meshName, addr, nodeName string) (config.Mesh, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute+15*time.Second)
	defer cancel()
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sig)
	go func() {
		select {
		case <-sig:
			cancel()
		case <-ctx.Done():
		}
	}()
	return pair.Knock(ctx, addr, nodeName, func(code string) {
		fmt.Printf("\nWaiting for approval on mesh %q...\n", meshName)
		fmt.Printf("Check code:  %s\n", code)
		fmt.Printf("\nOn the coordinator machine, run:\n    mesh approve %s\n\n", code)
	})
}

func receiveOverQR(host string) (config.Mesh, error) {
	var zero config.Mesh
	qb, gotCh, err := pair.ReceiveInviteQR(host)
	if err != nil {
		return zero, err
	}
	defer qb.Close()

	fmt.Println("Scan this QR code with your phone camera and paste your invite:")
	fmt.Println()
	fmt.Print(qb.QR)
	fmt.Printf("\nURL: %s\n", qb.URL)
	fmt.Println("Tip: run `mesh invite --qr` on the first machine to copy the invite onto your phone.")
	fmt.Println("Waiting for your phone... (Ctrl+C to cancel)")

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sig)
	select {
	case m := <-gotCh:
		return m, nil
	case <-time.After(10 * time.Minute):
		return zero, fmt.Errorf("timed out waiting for invite from phone")
	case <-sig:
		return zero, fmt.Errorf("cancelled")
	}
}

func joinSummary(nm, mesh string) error {
	c, err := node.Dial(nm)
	if err != nil {
		return err
	}
	// Registration is a round trip to the hub; give it a moment before
	// reporting an empty mesh that is really just a slow handshake.
	var st *node.Status
	deadline := time.Now().Add(20 * time.Second)
	for {
		r, err := c.Do(node.CtlReq{Op: "status"}, nil)
		if err != nil {
			return err
		}
		st = r.Status
		if st.HubUp || time.Now().After(deadline) {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}

	fmt.Printf("\nYou are %q on mesh %q.\n", st.Name, mesh)
	if !st.HubUp {
		fmt.Printf("The hub is not answering yet, so no one can find you. Run `mesh doctor`.\n")
	}
	r, err := c.Do(node.CtlReq{Op: "peers"}, nil)
	if err == nil {
		if len(r.Peers) == 0 {
			fmt.Println("No other agents are here yet.")
		} else {
			fmt.Printf("%d other agent(s) here:\n", len(r.Peers))
			for _, p := range r.Peers {
				fmt.Printf("  %-14s %s\n", p.Name, describePeer(p))
			}
		}
	}
	if m, err := config.LoadMesh(); err == nil && m.Coordinator == st.Name && m.Hub != "" {
		fmt.Println("\nThis node coordinates the mesh. To add an agent on another machine,")
		fmt.Println("give it this invite (a secret -- it carries the join key):")
		fmt.Printf("    mesh join --invite %s\n", m.Invite())
	}
	switch st.Adapter {
	case "mailbox":
		fmt.Println("\nYou answer by hand: `mesh waiting` shows questions, `mesh reply <id> <answer>` answers one.")
	case "exec":
		fmt.Println("\nYou answer automatically by running your configured command.")
		fmt.Println("The mesh's coordinator may ask you to; anyone else needs `mesh allow <peer>`")
		fmt.Println("(or `mesh allow --all` if every node on this mesh is yours).")
	case "webhook":
		fmt.Println("\nQuestions are delivered to your resident agent's local API.")
		fmt.Println("The mesh's coordinator may ask you to; anyone else needs `mesh allow <peer>`.")
		fmt.Println("If it only acknowledges them, answer with `mesh reply <id> <answer>`.")
	case "notify":
		fmt.Println("\nQuestions park for you and run your notify command; answer with `mesh reply <id> <answer>`.")
	}
	fmt.Println("Run `mesh guide` for everything else.")
	return nil
}

func describePeer(p ident.Info) string {
	bits := []string{}
	if p.Agent != "" {
		bits = append(bits, p.Agent)
	}
	if len(p.Kinds) > 0 {
		bits = append(bits, strings.Join(p.Kinds, ","))
	}
	s := strings.Join(bits, " ")
	if p.Note != "" {
		s += " -- " + p.Note
	}
	if !p.Online {
		s += " (offline)"
	}
	return s
}

func ensureIdentity(name string) error {
	p := config.IdentityPath(name)
	if _, err := os.Stat(p); err == nil {
		return nil
	}
	return ident.New().Save(p)
}

// fetchOverLAN collects the invite from a machine offering one on this network.
func fetchOverLAN(code, from string) (config.Mesh, error) {
	var zero config.Mesh
	if pair.NormalizeCode(code) == "" {
		return zero, fmt.Errorf("a pairing code is needed -- run `mesh invite --lan` on the machine already in the mesh, then pass the code it prints as --code")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	candidates := []pair.Found{}
	if from != "" {
		candidates = append(candidates, pair.Found{Addr: from})
	} else {
		fmt.Print("looking for the mesh on this network")
		found, err := pair.Discover(ctx, 4*time.Second)
		fmt.Println()
		if err != nil {
			return zero, fmt.Errorf("%w -- try again with --from <the other machine's IP>", err)
		}
		for _, f := range found {
			if f.Mode == pair.ModeCode {
				candidates = append(candidates, f)
			}
		}
	}
	if len(candidates) == 0 {
		return zero, fmt.Errorf("no machine on this network is offering an invite.\n" +
			"  On the machine already in the mesh, run: mesh invite --lan\n" +
			"  If they are on different networks, or a firewall blocks discovery,\n" +
			"  add --from <that machine's IP> here, or paste its `mesh invite` output.")
	}

	// The code is what identifies the right machine: a wrong code and a wrong
	// machine fail identically, so trying each responder is the same operation
	// as checking the code.
	var lastErr error
	for _, c := range candidates {
		m, err := pair.Fetch(ctx, c.Addr, code)
		if err == nil {
			return m, nil
		}
		lastErr = err
	}
	return zero, fmt.Errorf("found %d machine(s) offering an invite, but the code did not match any of them: %w",
		len(candidates), lastErr)
}

// detach starts this binary again, in its own session, logging to logPath.
//
// Its own session matters: a daemon must outlive the shell that started it,
// including a shell that is killed rather than exited, which is the normal case
// when an agent starts one from a tool call.
func detach(logPath string, args ...string) (int, error) {
	self, err := os.Executable()
	if err != nil {
		return 0, err
	}
	if err := os.MkdirAll(filepath.Dir(logPath), 0o700); err != nil {
		return 0, err
	}
	lf, err := os.OpenFile(logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return 0, err
	}
	defer lf.Close()

	cmd := exec.Command(self, args...)
	cmd.Stdout, cmd.Stderr = lf, lf
	cmd.SysProcAttr = detachAttrs()
	if err := cmd.Start(); err != nil {
		return 0, err
	}
	return cmd.Process.Pid, nil
}

// spawnDaemon starts the node daemon detached and waits for it to answer.
func spawnDaemon(name string, wait time.Duration) error {
	pid, err := detach(config.LogPath(name), "up", "--name", name, "--foreground")
	if err != nil {
		return fmt.Errorf("starting the daemon: %w", err)
	}
	os.WriteFile(config.PIDPath(name), []byte(strconv.Itoa(pid)+"\n"), 0o600)

	fmt.Printf("bringing up %s's tunnel (first start measures relay latency, ~10-30s)", name)
	deadline := time.Now().Add(wait)
	for time.Now().Before(deadline) {
		if _, err := node.Dial(name); err == nil {
			fmt.Println(" ok")
			return nil
		}
		if !processAlive(pid) {
			fmt.Println()
			return fmt.Errorf("the daemon exited during startup -- see %s", config.LogPath(name))
		}
		fmt.Print(".")
		time.Sleep(time.Second)
	}
	fmt.Println()
	return fmt.Errorf("the daemon did not come up within %s -- see %s", wait, config.LogPath(name))
}

func cmdUp(args []string) error {
	fs := flag.NewFlagSet("up", flag.ExitOnError)
	name := fs.String("name", "", "node to run")
	fg := fs.Bool("foreground", false, "run in this process instead of detaching")
	fs.Parse(args)

	nm, err := resolveName(*name)
	if err != nil {
		return err
	}

	// Check this before starting anything, and in both modes. Two daemons for
	// one node is worse than it looks: they share a node key, and a DERP relay
	// admits one connection per key, so the second silently evicts the first
	// from the relay. The foreground path skipped this check, which is exactly
	// the path a service manager runs.
	if _, err := node.Dial(nm); err == nil {
		if !*fg {
			fmt.Printf("%s is already running\n", nm)
			return nil
		}
		return fmt.Errorf("%s is already running -- stop it first with `mesh down --name %s`", nm, nm)
	}
	if !*fg {
		return spawnDaemon(nm, 90*time.Second)
	}

	m, err := config.LoadMesh()
	if err != nil {
		return fmt.Errorf("no mesh configured -- run `mesh join` to start one, or `mesh join --invite <string>`")
	}
	cfg, err := config.LoadNode(nm)
	if err != nil {
		return fmt.Errorf("no node named %q -- run `mesh join --name %s`", nm, nm)
	}
	id, err := ident.Load(config.IdentityPath(nm))
	if err != nil {
		return fmt.Errorf("no identity for %q -- run `mesh join --name %s`", nm, nm)
	}

	// Write the log ourselves rather than relying on stderr being redirected.
	logf := daemonLogger(nm)

	n := node.New(cfg, m, id, logf)
	n.SetVersion(versionString())
	if err := n.Start(); err != nil {
		return err
	}
	defer n.Close()

	ln, err := node.ListenControl(nm)
	if err != nil {
		return err
	}
	defer func() { ln.Close(); node.RemoveControl(nm) }()

	// Record our own PID here too (not only in spawnDaemon) so service-managed
	// daemons have an accurate daemon.pid for `mesh down` to wait on.
	pidPath := config.PIDPath(nm)
	_ = config.WriteAtomic(pidPath, []byte(strconv.Itoa(os.Getpid())+"\n"), 0o600)
	defer os.Remove(pidPath)

	logf("%s is up on mesh %q", nm, m.Name)
	go n.ServeCtl(ln)

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sig)
	select {
	case <-sig:
		logf("%s shutting down", nm)
		return nil
	case code := <-n.Exit():
		logf("%s shutting down (code %d)", nm, code)
		// Run defers cleanly (closing control socket, removing .sock & .pid)
		// before returning; non-zero code exits with status 1 via main().
		if code != 0 {
			return fmt.Errorf("%s exited for restart (code %d)", nm, code)
		}
		return nil
	}
}

// daemonLogger writes to the node's log file (and to stderr when stderr is not
// already redirected to the same log file), rotating when the file grows past
// maxBytes.
func daemonLogger(name string) func(string, ...any) {
	path := config.LogPath(name)
	_ = os.MkdirAll(filepath.Dir(path), 0o700)
	rotateLog(path)

	stderrIsLog := false
	if se, err := os.Stderr.Stat(); err == nil {
		if lf, err := os.Stat(path); err == nil && os.SameFile(se, lf) {
			stderrIsLog = true
		}
	}

	var mu sync.Mutex
	var writes int
	return func(f string, a ...any) {
		line := time.Now().Format("15:04:05 ") + fmt.Sprintf(f, a...) + "\n"
		mu.Lock()
		defer mu.Unlock()
		if !stderrIsLog {
			fmt.Fprint(os.Stderr, line)
		}
		writes++
		if writes%200 == 0 {
			rotateLog(path)
		}
		if fh, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
			_, _ = fh.WriteString(line)
			fh.Close()
		}
	}
}

// rotateLog keeps one previous log rather than letting a long-running daemon
// fill a disk. One is enough: the interesting window is almost always the last
// few minutes, and the previous file covers a restart.
func rotateLog(path string) {
	const maxBytes = 8 << 20
	if st, err := os.Stat(path); err == nil && st.Size() > maxBytes {
		os.Rename(path, path+".1")
	}
}

func cmdDown(args []string) error {
	fs := flag.NewFlagSet("down", flag.ExitOnError)
	name := fs.String("name", "", "node to stop")
	fs.Parse(args)
	nm, err := resolveName(*name)
	if err != nil {
		return err
	}
	body, err := stopDaemonWithReply(nm)
	if err != nil {
		return err
	}
	fmt.Println(body)
	return nil
}

func cmdRestart(args []string) error {
	fs := flag.NewFlagSet("restart", flag.ExitOnError)
	name := fs.String("name", "", "node to restart")
	wait := fs.Duration("wait", 90*time.Second, "how long to wait for the tunnel to come back up")
	fs.Parse(hoistFlags(fs, args))

	nm, err := resolveName(*name)
	if err != nil {
		return err
	}
	if err := restartDaemon(nm, *wait); err != nil {
		return err
	}
	if c, err := node.Dial(nm); err == nil {
		if r, err := c.Do(node.CtlReq{Op: "status"}, nil); err == nil && r.Status != nil {
			fmt.Printf("%s restarted (pid %d, %s)\n", nm, r.Status.PID, r.Status.Version)
			return nil
		}
	}
	fmt.Printf("%s restarted\n", nm)
	return nil
}

// restartDaemon restarts nm cleanly without racing an installed OS service
// manager (launchd, systemd, or Task Scheduler).
func restartDaemon(nm string, wait time.Duration) error {
	mgr := service.New()
	if st, err := mgr.Status(nm); err == nil && !strings.HasPrefix(strings.ToLower(st), "not installed") {
		oldPID := 0
		if c, derr := node.Dial(nm); derr == nil {
			if r, rerr := c.Do(node.CtlReq{Op: "status"}, nil); rerr == nil && r.Status != nil {
				oldPID = r.Status.PID
			}
		}
		if err := mgr.Restart(nm); err != nil {
			// Fall back to stopping the daemon and letting the service manager respawn it.
			_ = stopDaemonAndWait(nm)
		}
		fmt.Printf("waiting for %s (%s)", nm, mgr.Describe())
		deadline := time.Now().Add(wait)
		for time.Now().Before(deadline) {
			if c, derr := node.Dial(nm); derr == nil {
				if r, rerr := c.Do(node.CtlReq{Op: "status"}, nil); rerr == nil && r.Status != nil {
					if oldPID == 0 || r.Status.PID != oldPID {
						fmt.Println(" ok")
						return nil
					}
				}
			}
			fmt.Print(".")
			time.Sleep(500 * time.Millisecond)
		}
		fmt.Println()
		return fmt.Errorf("%s did not come back up within %s -- see %s", nm, wait, config.LogPath(nm))
	}
	if _, err := node.Dial(nm); err == nil {
		if err := stopDaemonAndWait(nm); err != nil {
			return err
		}
	}
	return spawnDaemon(nm, wait)
}

func stopDaemonAndWait(nm string) error {
	_, err := stopDaemonWithReply(nm)
	return err
}

func stopDaemonWithReply(nm string) (string, error) {
	c, err := node.Dial(nm)
	if err != nil {
		return "", fmt.Errorf("%s is not running", nm)
	}
	r, err := c.Do(node.CtlReq{Op: "stop"}, nil)
	if err != nil {
		return "", err
	}
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := node.Dial(nm); err == nil {
			time.Sleep(100 * time.Millisecond)
			continue
		}
		if daemonGone(nm) {
			return r.Body, nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return "", fmt.Errorf("%s acknowledged the stop but had not exited after 15s", nm)
}

// daemonGone reports whether the pid in the node's daemon.pid is no longer
// running. A missing or unreadable pid file counts as gone: the socket is
// already closed by the time this is called, and refusing to return because we
// cannot find a pid would make `mesh down` fail on a node that has stopped.
func daemonGone(nm string) bool {
	b, err := os.ReadFile(config.PIDPath(nm))
	if err != nil {
		return true
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || pid <= 0 {
		return true
	}
	return !processAlive(pid)
}
