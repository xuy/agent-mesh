package main

import (
	"bufio"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/xuy/agent-mesh/internal/config"
	"github.com/xuy/agent-mesh/internal/node"
)

// cmdApprove lists and approves (or denies) LAN machines knocking to join.
func cmdApprove(args []string) error {
	fs := flag.NewFlagSet("approve", flag.ExitOnError)
	name := fs.String("name", "", "act as this node")
	deny := fs.Bool("deny", false, "reject the join request instead of approving it")
	list := fs.Bool("list", false, "list pending join requests without prompting")
	asJSON := fs.Bool("json", false, "machine-readable output")
	fs.Parse(hoistFlags(fs, args))

	target := *name
	if target == "" {
		if m, err := config.LoadMesh(); err == nil && m.Coordinator != "" {
			target = m.Coordinator
		}
	}
	c, _, err := ctlFor(target)
	if err != nil {
		return err
	}
	rest := fs.Args()
	if len(rest) > 0 {
		op := "approve"
		if *deny {
			op = "deny-knock"
		}
		r, err := c.Do(node.CtlReq{Op: op, ID: rest[0]}, nil)
		if err != nil {
			return err
		}
		if *asJSON {
			return printJSON(map[string]string{"result": r.Body})
		}
		fmt.Println(r.Body)
		return nil
	}

	r, err := c.Do(node.CtlReq{Op: "knocks"}, nil)
	if err != nil {
		return err
	}
	if *asJSON {
		return printJSON(r.Knocks)
	}
	if len(r.Knocks) == 0 {
		fmt.Println("no machines are waiting to join")
		return nil
	}
	for _, k := range r.Knocks {
		age := time.Since(k.Created).Round(time.Second)
		fmt.Printf("%s  %-16s (%s, %s ago)\n", k.Code, k.Name, k.Host, age)
	}
	if *list || !isTTY(os.Stdin) {
		return nil
	}
	if len(r.Knocks) > 1 {
		fmt.Println("\nRun `mesh approve <code>` (or `mesh approve --deny <code>`).")
		return nil
	}
	k := r.Knocks[0]
	fmt.Printf("\nApprove %s (%s) with check code %s? [y/N]: ", k.Name, k.Host, k.Code)
	line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
	ans := strings.ToLower(strings.TrimSpace(line))
	if ans == "y" || ans == "yes" {
		res, err := c.Do(node.CtlReq{Op: "approve", ID: k.Code}, nil)
		if err != nil {
			return err
		}
		fmt.Println(res.Body)
		return nil
	}
	if ans == "n" || ans == "no" {
		res, err := c.Do(node.CtlReq{Op: "deny-knock", ID: k.Code}, nil)
		if err != nil {
			return err
		}
		fmt.Println(res.Body)
	}
	return nil
}
