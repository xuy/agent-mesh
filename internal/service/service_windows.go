package service

import (
	"bytes"
	"encoding/csv"
	"encoding/xml"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/xuy/agent-mesh/internal/config"
)

type schtasks struct{}

func newManager() Manager { return schtasks{} }

func (schtasks) Describe() string { return "Task Scheduler (a logon task)" }

func taskName(name string) string { return `\` + label(name) }

// Install registers an unelevated per-user Task Scheduler XML definition.
// XML is required for: user-scoped LogonTrigger (no elevation), PT0S time
// limit (default kills after 72h), battery flags, and a 1-minute TimeTrigger
// with IgnoreNew (since RestartOnFailure does not restart exited processes).
func (s schtasks) Install(name, exe string) error {
	if err := config.ValidateNodeName(name); err != nil {
		return err
	}
	who, err := user.Current()
	if err != nil {
		return fmt.Errorf("cannot tell which user to run as: %w", err)
	}
	doc, err := taskXML(who.Username, exe, name)
	if err != nil {
		return err
	}

	// schtasks reads the definition from a file, and wants UTF-16.
	f, err := os.CreateTemp("", "agent-mesh-task-*.xml")
	if err != nil {
		return fmt.Errorf("writing the task definition: %w", err)
	}
	path := f.Name()
	keepXML := false
	defer func() {
		if !keepXML {
			os.Remove(path)
		}
	}()
	_, err = f.Write(utf16LE(doc))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("writing the task definition: %w", err)
	}

	out, err := exec.Command("schtasks", "/Create", "/F",
		"/TN", taskName(name),
		"/XML", filepath.Clean(path),
	).CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if strings.Contains(msg, "Access is denied") {
			keepXML = true
			return fmt.Errorf("Task Scheduler refused the task: %s\n"+
				"run this from an elevated shell, or install it by hand from %s", msg, path)
		}
		return fmt.Errorf("schtasks refused the task: %v: %s", err, msg)
	}
	// Best effort: start it now so the node does not wait for a logon.
	_ = exec.Command("schtasks", "/Run", "/TN", taskName(name)).Run()
	return nil
}

// taskXML renders the task definition. Every value that comes from outside --
// the user's name and the path to the binary -- is XML-escaped, because a
// Windows account name may legitimately contain an ampersand.
func taskXML(username, exe, node string) (string, error) {
	esc := func(s string) (string, error) {
		var b bytes.Buffer
		if err := xml.EscapeText(&b, []byte(s)); err != nil {
			return "", err
		}
		return b.String(), nil
	}
	u, err := esc(username)
	if err != nil {
		return "", err
	}
	cmd, err := esc(exe)
	if err != nil {
		return "", err
	}
	args, err := esc(fmt.Sprintf(`up --name "%s" --foreground`, node))
	if err != nil {
		return "", err
	}
	// A start boundary just in the past, so the watchdog's first tick is due
	// immediately rather than a minute after installing.
	started := time.Now().Add(-time.Minute).Format("2006-01-02T15:04:05")
	return `<?xml version="1.0" encoding="UTF-16"?>
<Task version="1.2" xmlns="http://schemas.microsoft.com/windows/2004/02/mit/task">
  <RegistrationInfo>
    <Description>agent-mesh node ` + esc0(node) + `</Description>
  </RegistrationInfo>
  <Triggers>
    <LogonTrigger>
      <Enabled>true</Enabled>
      <UserId>` + u + `</UserId>
    </LogonTrigger>
    <TimeTrigger>
      <Enabled>true</Enabled>
      <StartBoundary>` + started + `</StartBoundary>
      <Repetition>
        <Interval>PT1M</Interval>
        <StopAtDurationEnd>false</StopAtDurationEnd>
      </Repetition>
    </TimeTrigger>
  </Triggers>
  <Principals>
    <Principal id="Author">
      <UserId>` + u + `</UserId>
      <LogonType>InteractiveToken</LogonType>
      <RunLevel>LeastPrivilege</RunLevel>
    </Principal>
  </Principals>
  <Settings>
    <MultipleInstancesPolicy>IgnoreNew</MultipleInstancesPolicy>
    <DisallowStartIfOnBatteries>false</DisallowStartIfOnBatteries>
    <StopIfGoingOnBatteries>false</StopIfGoingOnBatteries>
    <StartWhenAvailable>true</StartWhenAvailable>
    <RunOnlyIfNetworkAvailable>false</RunOnlyIfNetworkAvailable>
    <ExecutionTimeLimit>PT0S</ExecutionTimeLimit>
    <Enabled>true</Enabled>
    <Hidden>false</Hidden>
    <RestartOnFailure>
      <Interval>PT1M</Interval>
      <Count>999</Count>
    </RestartOnFailure>
  </Settings>
  <Actions Context="Author">
    <Exec>
      <Command>` + cmd + `</Command>
      <Arguments>` + args + `</Arguments>
    </Exec>
  </Actions>
</Task>
`, nil
}

// esc0 escapes for the one place a failure cannot be reported, the description.
func esc0(s string) string {
	var b bytes.Buffer
	if err := xml.EscapeText(&b, []byte(s)); err != nil {
		return ""
	}
	return b.String()
}

// utf16LE encodes with a byte order mark, which is what schtasks /XML expects.
func utf16LE(s string) []byte {
	rs := utf16.Encode([]rune(s))
	b := make([]byte, 0, 2+len(rs)*2)
	b = append(b, 0xFF, 0xFE)
	for _, r := range rs {
		b = append(b, byte(r), byte(r>>8))
	}
	return b
}

func (s schtasks) Uninstall(name string) error {
	if err := config.ValidateNodeName(name); err != nil {
		return err
	}
	// Check existence before deleting so uninstalling an absent task succeeds
	// regardless of Windows UI language.
	if err := exec.Command("schtasks", "/Query", "/TN", taskName(name)).Run(); err != nil {
		return nil
	}
	_ = exec.Command("schtasks", "/End", "/TN", taskName(name)).Run()
	out, err := exec.Command("schtasks", "/Delete", "/F", "/TN", taskName(name)).CombinedOutput()
	if err != nil {
		return fmt.Errorf("schtasks: %v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (s schtasks) Restart(name string) error {
	if err := config.ValidateNodeName(name); err != nil {
		return err
	}
	_ = exec.Command("schtasks", "/End", "/TN", taskName(name)).Run()
	if out, err := exec.Command("schtasks", "/Run", "/TN", taskName(name)).CombinedOutput(); err != nil {
		return fmt.Errorf("schtasks run: %v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (s schtasks) Status(name string) (string, error) {
	if err := config.ValidateNodeName(name); err != nil {
		return "", err
	}
	// CSV output has stable column positions (TaskName, Next Run Time, Status)
	// across Windows locales.
	out, err := exec.Command("schtasks", "/Query", "/TN", taskName(name), "/FO", "CSV", "/NH").CombinedOutput()
	if err != nil {
		return "not installed", nil
	}
	recs, rerr := csv.NewReader(bytes.NewReader(out)).ReadAll()
	if rerr == nil && len(recs) > 0 && len(recs[0]) >= 3 && strings.TrimSpace(recs[0][2]) != "" {
		return "installed, " + strings.TrimSpace(recs[0][2]), nil
	}
	return "installed", nil
}
