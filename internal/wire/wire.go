// Package wire defines the mesh data-plane envelope and bounded newline-JSON framing.
package wire

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"time"
)

// MaxFrameBytes bounds a single newline-delimited JSON frame (file chunks are
// 256 KiB, ~350 KiB base64 JSON).
const MaxFrameBytes = 2 << 20

const (
	Version = 1
	Port    = 7020
	HubPort = 7010
)

// Kind is an envelope's message type.
type Kind string

const (
	KindTell  Kind = "tell"
	KindAsk   Kind = "ask"
	KindAck   Kind = "ack"
	KindChunk Kind = "chunk"
	KindDone  Kind = "done"
	KindError Kind = "error"
	KindFile  Kind = "file"
)

// File describes an attachment travelling with a message.
type File struct {
	Name string `json:"name"`
	Size int64  `json:"size"`
	Sum  string `json:"sum,omitempty"`  // SHA-256 hex
	Path string `json:"path,omitempty"` // local-only; never sent on the wire
}

// Envelope is one message on the mesh.
type Envelope struct {
	V        int             `json:"v"`
	ID       string          `json:"id,omitempty"`
	Corr     string          `json:"corr,omitempty"`
	From     string          `json:"from,omitempty"` // verified against tunnel RemoteAddr
	To       string          `json:"to,omitempty"`
	Kind     Kind            `json:"kind"`
	Thread   string          `json:"thread,omitempty"`
	Deadline time.Time       `json:"deadline,omitzero"`
	TS       time.Time       `json:"ts,omitzero"`
	Body     string          `json:"body,omitempty"`
	Type     string          `json:"type,omitempty"`  // opaque application type
	Data     json.RawMessage `json:"data,omitempty"`  // opaque application payload
	Files    []File          `json:"files,omitempty"` // announced attachments followed by KindFile frames
	Chunk    []byte          `json:"chunk,omitempty"`
	Index    int             `json:"index,omitempty"`
	Last     bool            `json:"last,omitempty"`
}

// NewID returns a sortable unique message ID: a millisecond timestamp followed
// by random bytes, so an inbox sorts chronologically by ID alone.
func NewID() string {
	var b [8]byte
	rand.Read(b[:])
	return fmt.Sprintf("%011x%s", time.Now().UnixMilli(), hex.EncodeToString(b[:]))
}

// ValidID reports whether id is a safe, bounded message identifier.
// Message IDs are used in attachment directory names and shell reply prompts,
// so anything containing path separators, "..", whitespace, or shell
// metacharacters is rejected at ingress.
func ValidID(id string) bool {
	if id == "" || len(id) > 64 || id[0] == '.' || strings.Contains(id, "..") {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.'
		if !ok {
			return false
		}
	}
	return true
}

// ReadJSONLine reads one newline-delimited JSON object from r, rejecting any
// frame larger than maxBytes without buffering unbounded input.
func ReadJSONLine(r *bufio.Reader, maxBytes int, dst any) error {
	for {
		line, err := readBoundedLine(r, maxBytes)
		if err != nil {
			return err
		}
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		return json.Unmarshal(line, dst)
	}
}

func readBoundedLine(r *bufio.Reader, maxBytes int) ([]byte, error) {
	var buf []byte
	for {
		frag, err := r.ReadSlice('\n')
		if len(buf)+len(frag) > maxBytes {
			return nil, fmt.Errorf("frame exceeds %d-byte limit", maxBytes)
		}
		buf = append(buf, frag...)
		if err == nil {
			return buf, nil
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if errors.Is(err, io.EOF) && len(buf) > 0 {
			return buf, nil
		}
		return nil, err
	}
}

// Conn is a framed mesh connection.
type Conn struct {
	c   net.Conn
	enc *json.Encoder
	r   *bufio.Reader
}

// NewConn wraps c in the mesh framing.
func NewConn(c net.Conn) *Conn {
	return &Conn{c: c, enc: json.NewEncoder(c), r: bufio.NewReaderSize(c, 32*1024)}
}

// Send writes one envelope.
func (c *Conn) Send(e Envelope) error {
	if e.V == 0 {
		e.V = Version
	}
	if e.TS.IsZero() {
		e.TS = time.Now().UTC()
	}
	return c.enc.Encode(e)
}

// Recv reads one envelope. It returns io.EOF when the peer has finished.
func (c *Conn) Recv() (Envelope, error) {
	var e Envelope
	if err := ReadJSONLine(c.r, MaxFrameBytes, &e); err != nil {
		return e, err
	}
	if e.V != 0 && e.V != Version {
		return e, fmt.Errorf("unsupported envelope version %d", e.V)
	}
	return e, nil
}

// Close closes the underlying connection.
func (c *Conn) Close() error { return c.c.Close() }

// RemoteAddr reports the peer's address, which on a tunnel connection is
// derived from the peer's node public key and is therefore an identity.
func (c *Conn) RemoteAddr() net.Addr { return c.c.RemoteAddr() }

// SetDeadline sets the read/write deadline on the underlying connection.
func (c *Conn) SetDeadline(t time.Time) error { return c.c.SetDeadline(t) }

// IsEOF reports whether err means the peer closed cleanly.
func IsEOF(err error) bool {
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}
