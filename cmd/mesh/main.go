// Command mesh is the whole agent mesh: control plane, node daemon, and the
// client an agent uses to talk to its peers.
//
// It is written to be driven by an agent, not only a human: query commands take
// --json, every error names the command that fixes it, and `mesh guide` prints
// everything a fresh agent needs to know without reading this source.
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
)

const usage = `mesh -- let your AI agents talk to each other across machines.

Setup & adding machines:

  mesh join [--name N]        join (or start) your mesh on this machine
  mesh join --qr              join by scanning a terminal QR code with your phone
  mesh approve [code]         approve a machine knocking on your Wi-Fi
  mesh invite --qr            show a QR code for your phone to copy an invite
  mesh invite --lan           pair a machine on your Wi-Fi with an 8-char code
  mesh invite [--prompt|--copy|--ssh user@host]  invite a remote machine
  mesh connect                register the mesh with the AI apps installed here
  mesh service install        keep this node running across reboots and crashes

Talking to peers:

  mesh peers                  see who is on your mesh
  mesh ask <peer> <question>  ask a peer and wait for an answer
  mesh send <peer> <message>  send a message without waiting (queues if offline)
  mesh group                  create a group, then ask or send to @group
  mesh inbox / outbox         read received messages or queued deliveries
  mesh wait                   block until a message arrives
  mesh waiting                list questions waiting for your answer
  mesh reply <id> <answer>    answer a waiting question
  mesh guide                  full agent-ready reference with live roster

Permissions & management:

  mesh status / doctor        node health and diagnostics
  mesh ping <peer>            check if a peer is reachable
  mesh allow / deny <peer>    control who can ask this machine to run commands
  mesh block / unblock <peer> refuse a peer entirely
  mesh trust / id / log       permissions, fingerprint, and audit log
  mesh verify / forget <peer> verify a peer's key or reset a rebuilt machine
  mesh up / down / restart    start, stop, or restart the background daemon
  mesh install-skill / mcp    install agent skills or run the stdio MCP server
  mesh version                show build version

Run "mesh <command> --help" for a command's options.`

func main() {
	if len(os.Args) < 2 {
		fmt.Println(usage)
		os.Exit(2)
	}
	cmd, args := os.Args[1], os.Args[2:]
	var err error
	switch cmd {
	case "join":
		err = cmdJoin(args)
	case "up":
		err = cmdUp(args)
	case "down":
		err = cmdDown(args)
	case "restart":
		err = cmdRestart(args)
	case "service":
		err = cmdService(args)
	case "hub":
		err = cmdHub(args)
	case "invite":
		err = cmdInvite(args)
	case "approve":
		err = cmdApprove(args)
	case "peers":
		err = cmdPeers(args)
	case "ask":
		err = cmdAsk(args)
	case "send", "tell":
		err = cmdSend(args)
	case "inbox":
		err = cmdInbox(args)
	case "outbox":
		err = cmdOutbox(args)
	case "wait":
		err = cmdWait(args)
	case "waiting":
		err = cmdWaiting(args)
	case "reply":
		err = cmdReply(args)
	case "ping":
		err = cmdPing(args)
	case "id":
		err = cmdID(args)
	case "trust":
		err = cmdTrust(args)
	case "allow", "deny", "block", "unblock", "verify", "forget":
		err = cmdTrustAction(cmd)(args)
	case "log":
		err = cmdLog(args)
	case "group":
		err = cmdGroup(args)
	case "status":
		err = cmdStatus(args)
	case "doctor":
		err = cmdDoctor(args)
	case "guide":
		err = cmdGuide(args)
	case "install-skill":
		err = cmdInstallSkill(args)
	case "connect":
		err = cmdConnect(args)
	case "mcp":
		err = cmdMCP(args)
	case "version", "--version", "-v":
		err = cmdVersion(args)
	case "-h", "--help", "help":
		fmt.Println(usage)
		return
	default:
		fmt.Fprintf(os.Stderr, "mesh: unknown command %q\n\n%s\n", cmd, usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "mesh: "+err.Error())
		os.Exit(1)
	}
}

func printJSON(v any) error {
	e := json.NewEncoder(os.Stdout)
	e.SetIndent("", "  ")
	return e.Encode(v)
}

func joinArgs(a []string) string { return strings.Join(a, " ") }
