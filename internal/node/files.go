package node

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/xuy/agent-mesh/internal/config"
	"github.com/xuy/agent-mesh/internal/wire"
)

// chunkSize is how much of a file travels in one frame. Large enough that a
// big file is not thousands of frames, small enough that a slow reader is not
// waiting on megabytes.
const chunkSize = 256 * 1024

// fileChunkTimeout bounds how long a peer may stall between attachment frames.
const fileChunkTimeout = 2 * time.Minute

// MaxFileSize caps an attachment (and the combined total of attachments on one
// message). A mesh peer can make this node write to disk, so the limit exists
// whether or not anyone would ever hit it.
const MaxFileSize = 100 << 20

// MaxFiles caps how many attachments one message may announce. Without it a
// peer could announce a hundred thousand files and make this node create a
// hundred thousand handles before a single byte of content arrived.
const MaxFiles = 32

// describeFiles reads the attachments a caller wants to send, without loading
// them, and returns what to announce.
func describeFiles(paths []string) ([]wire.File, error) {
	if len(paths) > MaxFiles {
		return nil, fmt.Errorf("cannot attach %d files; the limit is %d", len(paths), MaxFiles)
	}
	var out []wire.File
	var total int64
	for _, p := range paths {
		st, err := os.Stat(p)
		if err != nil {
			return nil, fmt.Errorf("cannot attach %s: %w", p, err)
		}
		if st.IsDir() {
			return nil, fmt.Errorf("cannot attach %s: it is a directory", p)
		}
		if st.Size() > MaxFileSize {
			return nil, fmt.Errorf("cannot attach %s: %d bytes is over the %d byte limit", p, st.Size(), MaxFileSize)
		}
		total += st.Size()
		if total > MaxFileSize {
			return nil, fmt.Errorf("attachments total %d bytes, over the %d byte limit", total, MaxFileSize)
		}
		sum, err := sumFile(p)
		if err != nil {
			return nil, err
		}
		out = append(out, wire.File{Name: filepath.Base(p), Size: st.Size(), Sum: sum, Path: p})
	}
	return out, nil
}

func sumFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// sendFiles streams announced attachments after the message that announced
// them. Path is local-only, so it is cleared before anything goes on the wire.
func sendFiles(wc *wire.Conn, from, to, corr string, files []wire.File) error {
	for i, f := range files {
		src, err := os.Open(f.Path)
		if err != nil {
			return err
		}
		buf := make([]byte, chunkSize)
		for {
			n, err := src.Read(buf)
			if n > 0 {
				frame := wire.Envelope{
					Corr: corr, From: from, To: to, Kind: wire.KindFile,
					Index: i, Chunk: append([]byte(nil), buf[:n]...),
				}
				if serr := wc.Send(frame); serr != nil {
					src.Close()
					return serr
				}
			}
			if err == io.EOF {
				break
			}
			if err != nil {
				src.Close()
				return err
			}
		}
		src.Close()
		if err := wc.Send(wire.Envelope{
			Corr: corr, From: from, To: to, Kind: wire.KindFile, Index: i, Last: true,
		}); err != nil {
			return err
		}
	}
	return nil
}

// receiveFiles reads the announced attachments into the node's file store and
// fills in where each landed.
//
// A message and its attachments are one unit: if a transfer is cut short the
// message is refused and partial files are deleted rather than left behind.
func (n *Node) receiveFiles(wc *wire.Conn, msgID string, files []wire.File) ([]wire.File, error) {
	if !wire.ValidID(msgID) {
		return nil, fmt.Errorf("invalid message id for attachments")
	}
	if len(files) > MaxFiles {
		return nil, fmt.Errorf("%d attachments announced; this node accepts at most %d", len(files), MaxFiles)
	}
	var announced int64
	for _, f := range files {
		if f.Size < 0 || f.Size > MaxFileSize {
			return nil, fmt.Errorf("attachment %q declares an unacceptable size", f.Name)
		}
		announced += f.Size
	}
	if announced > MaxFileSize {
		return nil, fmt.Errorf("attachments total %d bytes, over the %d byte limit", announced, MaxFileSize)
	}

	baseDir := config.FilesDir(n.cfg.Name)
	dir := filepath.Join(baseDir, msgID)
	rel, err := filepath.Rel(baseDir, dir)
	if err != nil || strings.HasPrefix(rel, "..") || filepath.IsAbs(rel) {
		return nil, fmt.Errorf("invalid attachment directory")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}

	out := make([]wire.File, len(files))
	copy(out, files)

	open := make(map[int]*os.File, len(files))
	hashers := make(map[int]hash.Hash, len(files))
	ok := false
	defer func() {
		for _, f := range open {
			f.Close()
		}
		if !ok {
			os.RemoveAll(dir)
		}
	}()

	usedNames := map[string]int{}
	for i, f := range files {
		name := uniqueSafeName(f.Name, usedNames)
		path := filepath.Join(dir, name)
		dst, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			return nil, err
		}
		open[i] = dst
		hashers[i] = sha256.New()
		out[i].Path = path
	}

	written := make([]int64, len(files))
	done := make([]bool, len(files))
	remaining := len(files)
	for remaining > 0 {
		_ = wc.SetDeadline(time.Now().Add(fileChunkTimeout))
		e, err := wc.Recv()
		if err != nil {
			return nil, fmt.Errorf("attachment transfer stopped early: %w", err)
		}
		if e.Kind != wire.KindFile {
			return nil, fmt.Errorf("expected an attachment, got a %s frame", e.Kind)
		}
		if e.Corr != "" && e.Corr != msgID {
			return nil, fmt.Errorf("attachment frame belongs to a different message")
		}
		if e.Index < 0 || e.Index >= len(files) {
			return nil, fmt.Errorf("attachment frame refers to file %d, which was not announced", e.Index)
		}
		if done[e.Index] {
			return nil, fmt.Errorf("attachment %s received data after completion", files[e.Index].Name)
		}
		if len(e.Chunk) > 0 {
			written[e.Index] += int64(len(e.Chunk))
			// The announcement is a claim, not a guarantee. Enforce it while
			// writing, or a peer that announced one byte could send forever.
			if written[e.Index] > files[e.Index].Size {
				return nil, fmt.Errorf("%s sent more data than it announced", files[e.Index].Name)
			}
			if _, err := open[e.Index].Write(e.Chunk); err != nil {
				return nil, err
			}
			hashers[e.Index].Write(e.Chunk)
		}
		if e.Last {
			done[e.Index] = true
			remaining--
			if written[e.Index] != files[e.Index].Size {
				return nil, fmt.Errorf("%s arrived truncated (%d of %d bytes)", files[e.Index].Name, written[e.Index], files[e.Index].Size)
			}
			got := hex.EncodeToString(hashers[e.Index].Sum(nil))
			if files[e.Index].Sum != "" && got != files[e.Index].Sum {
				return nil, fmt.Errorf("%s arrived corrupted or truncated", files[e.Index].Name)
			}
			if err := open[e.Index].Close(); err != nil {
				delete(open, e.Index)
				return nil, err
			}
			delete(open, e.Index)
		}
	}
	ok = true
	return out, nil
}

func uniqueSafeName(raw string, used map[string]int) string {
	base := safeName(raw)
	key := strings.ToLower(base)
	n := used[key]
	used[key] = n + 1
	if n == 0 {
		return base
	}
	ext := filepath.Ext(base)
	stem := strings.TrimSuffix(base, ext)
	return fmt.Sprintf("%s_%d%s", stem, n+1, ext)
}

// safeName strips anything that would let an attachment name escape the
// directory it is being written into or collide with Windows device names.
func safeName(name string) string {
	name = filepath.Base(filepath.FromSlash(name))
	name = strings.TrimLeft(name, ".")
	name = strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
			return r
		case strings.ContainsRune("._- ()[]+,", r):
			return r
		default:
			return '_'
		}
	}, name)
	name = strings.TrimRight(name, ". ")
	if name == "" {
		return "attachment"
	}
	upper := strings.ToUpper(name)
	if dot := strings.IndexByte(upper, '.'); dot >= 0 {
		upper = upper[:dot]
	}
	switch upper {
	case "CON", "PRN", "AUX", "NUL",
		"COM1", "COM2", "COM3", "COM4", "COM5", "COM6", "COM7", "COM8", "COM9",
		"LPT1", "LPT2", "LPT3", "LPT4", "LPT5", "LPT6", "LPT7", "LPT8", "LPT9":
		name = "_" + name
	}
	if len(name) > 120 {
		name = strings.TrimRight(name[:120], ". ")
	}
	if name == "" {
		return "attachment"
	}
	return name
}

// stripPaths removes the local path before an announcement goes on the wire.
// Where a file happens to live on this machine is nobody else's business, and
// leaking it would hand a peer a map of the sender's filesystem.
func stripPaths(files []wire.File) []wire.File {
	out := make([]wire.File, len(files))
	for i, f := range files {
		f.Path = ""
		out[i] = f
	}
	return out
}
