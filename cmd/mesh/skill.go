package main

import (
	_ "embed"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"

	"github.com/xuy/agent-mesh/internal/config"
	"github.com/xuy/agent-mesh/internal/connect"
	"github.com/xuy/agent-mesh/internal/service"
)

//go:embed SKILL.md
var skillText string

// cmdInstallSkill teaches an agent how to use the mesh before it has ever seen
// it. A skill file is the cheapest possible onboarding: the next session that
// starts on this machine can already reach its peers.
func cmdInstallSkill(args []string) error {
	fs := flag.NewFlagSet("install-skill", flag.ExitOnError)
	dir := fs.String("dir", "", "install into this skills directory instead of the detected harness defaults")
	print := fs.Bool("print", false, "write the skill to stdout and install nothing")
	asJSON := fs.Bool("json", false, "machine-readable output")
	fs.Parse(hoistFlags(fs, args))

	if *print {
		fmt.Print(skillText)
		return nil
	}
	var installed []string
	var err error
	if *dir != "" {
		var p string
		p, err = installSkillTo(*dir)
		if err == nil {
			installed = []string{p}
		}
	} else {
		installed, err = installSkillFiles("")
	}
	if err != nil {
		return err
	}
	if *asJSON {
		return printJSON(map[string]any{"installed": installed})
	}
	for _, p := range installed {
		fmt.Println("installed", p)
	}

	fmt.Println("\nA new agent session on this machine can now find its peers on its own.")
	fmt.Println("`mesh connect` goes further and registers the mesh as a tool server with")
	fmt.Println("the desktop and editor harnesses installed here.")

	exe, err := service.Executable()
	if err == nil {
		nm, nerr := resolveName("")
		if nerr != nil {
			nm = "your-node"
		}
		fmt.Println("\nTo register one by hand:")
		fmt.Println()
		fmt.Println(connect.Snippet(exe, nm))
	}
	return nil
}

type skillLocation struct {
	target    string
	detectDir string
	bin       string
	skillsDir string
}

func skillLocations(home string) []skillLocation {
	xdg := os.Getenv("XDG_CONFIG_HOME")
	if xdg == "" {
		if runtime.GOOS == "windows" {
			if d := os.Getenv("APPDATA"); d != "" {
				xdg = d
			}
		}
		if xdg == "" {
			xdg = filepath.Join(home, ".config")
		}
	}
	return []skillLocation{
		{target: "agents", detectDir: filepath.Join(home, ".agents"), skillsDir: filepath.Join(home, ".agents", "skills")},
		{target: "antigravity", detectDir: filepath.Join(home, ".gemini", "antigravity-cli"), bin: "agy", skillsDir: filepath.Join(home, ".gemini", "antigravity-cli", "skills")},
		{target: "claude-code", detectDir: filepath.Join(home, ".claude"), bin: "claude", skillsDir: filepath.Join(home, ".claude", "skills")},
		{target: "codex", detectDir: filepath.Join(home, ".codex"), bin: "codex", skillsDir: filepath.Join(home, ".codex", "skills")},
		{target: "gemini-cli", detectDir: filepath.Join(home, ".gemini"), bin: "gemini", skillsDir: filepath.Join(home, ".gemini", "skills")},
		{target: "cursor", detectDir: filepath.Join(home, ".cursor"), skillsDir: filepath.Join(home, ".cursor", "skills")},
		{target: "opencode", detectDir: filepath.Join(xdg, "opencode"), bin: "opencode", skillsDir: filepath.Join(xdg, "opencode", "skills")},
	}
}

func dirExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}

// installSkillFiles writes join-mesh/SKILL.md into the skills directories of
// detected harnesses on this machine (or the vendor-neutral ~/.agents/skills if
// no harness directory exists yet). It returns the written paths silently so
// callers like `mesh connect --json` keep stdout clean.
func installSkillFiles(only string) ([]string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	locs := skillLocations(home)
	var chosen []skillLocation
	for _, loc := range locs {
		if only != "" {
			if loc.target == only {
				chosen = append(chosen, loc)
			}
			continue
		}
		present := dirExists(loc.detectDir)
		if !present && loc.bin != "" {
			_, berr := exec.LookPath(loc.bin)
			present = berr == nil
		}
		if present {
			chosen = append(chosen, loc)
		}
	}
	if len(chosen) == 0 && only == "" {
		// No known harness dir yet: write to the vendor-neutral ~/.agents/skills.
		chosen = append(chosen, locs[0])
	}
	var installed []string
	var firstErr error
	for _, loc := range chosen {
		p, err := installSkillTo(loc.skillsDir)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		installed = append(installed, p)
	}
	return installed, firstErr
}

func installSkillTo(dir string) (string, error) {
	p := filepath.Join(dir, "join-mesh", "SKILL.md")
	if err := config.WriteAtomic(p, []byte(skillText), 0o644); err != nil {
		return "", err
	}
	return p, nil
}
