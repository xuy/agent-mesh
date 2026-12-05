package main

import (
	"flag"
	"fmt"
	"strings"
	"time"
)

// hoistFlags moves flag arguments ahead of positional ones.
//
// Go's flag package stops parsing at the first non-flag token, so
// `mesh ask opencode --timeout 3m "how are you"` would otherwise fold
// "--timeout 3m" into the question and silently use the default timeout.
// Agents and humans both write flags after the peer name, so accept it.
//
// A dash-prefixed token that is not a flag of this command stays positional,
// which keeps a question like "-v is failing" intact. Everything after a bare
// "--" is positional, and "--" is re-inserted before positional arguments that
// start with "-" so flag.FlagSet.Parse does not reject them as unknown flags.
func hoistFlags(fs *flag.FlagSet, args []string) []string {
	var flags, pos []string
	sawSep := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			sawSep = true
			pos = append(pos, args[i+1:]...)
			break
		}
		if !strings.HasPrefix(a, "-") || a == "-" {
			pos = append(pos, a)
			continue
		}
		if a == "-h" || a == "-help" || a == "--help" {
			flags = append(flags, a)
			continue
		}
		name := strings.TrimLeft(a, "-")
		if eq := strings.IndexByte(name, '='); eq >= 0 {
			if fs.Lookup(name[:eq]) != nil {
				flags = append(flags, a)
			} else {
				pos = append(pos, a)
			}
			continue
		}
		f := fs.Lookup(name)
		if f == nil {
			pos = append(pos, a)
			continue
		}
		flags = append(flags, a)
		if !isBoolFlag(f) && i+1 < len(args) {
			i++
			flags = append(flags, args[i])
		}
	}
	if len(pos) > 0 && (sawSep || strings.HasPrefix(pos[0], "-")) {
		flags = append(flags, "--")
	}
	return append(flags, pos...)
}

func isBoolFlag(f *flag.Flag) bool {
	b, ok := f.Value.(interface{ IsBoolFlag() bool })
	return ok && b.IsBoolFlag()
}

// timeoutSeconds converts a CLI duration into whole seconds without letting a
// positive sub-second duration truncate to 0 (which means no timeout).
func timeoutSeconds(d time.Duration) (int, error) {
	if d <= 0 {
		return 0, fmt.Errorf("--timeout must be positive (got %s)", d)
	}
	secs := int(d / time.Second)
	if d%time.Second != 0 || secs == 0 {
		secs++
	}
	return secs, nil
}
