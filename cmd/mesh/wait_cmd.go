package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/xuy/agent-mesh/internal/node"
)

// cmdWait blocks until a peer says something, then prints it and exits.
func cmdWait(args []string) error {
	fs := flag.NewFlagSet("wait", flag.ExitOnError)
	name := fs.String("name", "", "act as this node")
	timeout := fs.Duration("timeout", 30*time.Minute, "give up after this long")
	since := fs.String("since", "", "also report anything newer than this message id, in case it arrived while you were away")
	asJSON := fs.Bool("json", false, "machine-readable output")
	fs.Parse(hoistFlags(fs, args))

	secs, err := timeoutSeconds(*timeout)
	if err != nil {
		return err
	}
	c, _, err := ctlFor(*name)
	if err != nil {
		return err
	}
	r, err := c.Do(node.CtlReq{
		Op: "wait", ID: *since, TimeoutSec: secs,
	}, nil)
	if err != nil {
		if errors.Is(err, node.ErrWaitTimeout) {
			// Nothing arriving is not a failure of the mesh, but a distinct
			// outcome (exit 3) so scripts can tell a quiet timeout from a dead
			// daemon (exit 1).
			fmt.Fprintln(os.Stderr, "mesh: "+err.Error())
			os.Exit(3)
		}
		return err
	}
	if *asJSON {
		return printJSON(r.Msgs)
	}
	for _, m := range r.Msgs {
		for _, f := range m.Files {
			fmt.Printf("%s sent a file: %s (%d bytes)\n  saved at %s\n", m.From, f.Name, f.Size, f.Path)
		}
		switch m.Kind {
		case "ask":
			fmt.Printf("%s asks: %s\n", m.From, m.Body)
			fmt.Printf("  they are waiting -- answer with: mesh reply %s \"...\"\n", m.ID)
		default:
			fmt.Printf("%s says: %s\n", m.From, m.Body)
		}
	}
	if len(r.Msgs) > 0 {
		fmt.Printf("\n(latest id %s -- pass it as --since next time so nothing is missed)\n", r.Msgs[len(r.Msgs)-1].ID)
	}
	return nil
}
