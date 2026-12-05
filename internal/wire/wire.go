// Package wire defines the message envelope agents exchange over the mesh
// data plane, plus the framing used on every mesh connection.
//
// The framing is newline-delimited JSON in both directions. A request opens a
// connection and the connection stays open for the reply, so a long-running
// agent can stream progress before it answers.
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

// MaxFrameBytes bounds a single newline-delimited JSON frame on any mesh or
// control connection. File chunks are 256 KiB (~350 KiB base64 JSON), so 2 MiB
// leaves ample headroom while preventing unbounded memory allocation from a
// malicious or malfunctioning peer.
const MaxFrameBytes = 2 << 20

// Version is the envelope version. Receivers ignore unknown fields, so the
// format can grow without a version bump; this exists to reject a future
// incompatible change.
const Version = 1

// Port is the TCP port a node serves the mesh protocol on, inside its tunnel.
const Port = 7020

// HubPort is the TCP port the control plane serves on, inside its tunnel.
const HubPort = 7010

// Kind is an envelope's message type.
type Kind string

const (
	// KindTell is fire-and-forget: it lands in the recipient's inbox and is
	// acknowledged, but no answer is produced.
	KindTell Kind = "tell"
	// KindAsk expects an answer from the recipient's adapter.
	KindAsk Kind = "ask"
	// KindAck confirms receipt of a tell.
	KindAck Kind = "ack"
	// KindChunk is partial progress toward an answer.
	KindChunk Kind = "chunk"
	// KindDone carries the final answer and ends the exchange.
	KindDone Kind = "done"
	// KindError ends the exchange without an answer.
	KindError Kind = "error"
	// KindFile carries one chunk of an attached file, after the message that
	// announced it.
	KindFile Kind = "file"
)

// File describes an attachment travelling with a message.
//
// Agents produce things that are not sentences -- a patch, a log, a screenshot
// -- and without a way to send them every application invents base64 in a
// message body, badly. This is a communication primitive because the file is
// what is being communicated.
type File struct {
	Name string `json:"name"`
	Size int64  `json:"size"`
	// Sum is the SHA-256 of the contents, so the receiver can tell a truncated
	// transfer from a complete one rather than trusting a byte count.
	Sum string `json:"sum,omitempty"`
	// Path is filled in by the receiver: where the file was written locally.
	// It is never sent.
	Path string `json:"path,omitempty"`
}

// Envelope is one message on the mesh.
type Envelope struct {
	V    int    `json:"v"`
	ID   string `json:"id,omitempty"`   // unique per request
	Corr string `json:"corr,omitempty"` // the ID this frame answers
	From string `json:"from,omitempty"` // sender's mesh name; verified by the receiver
	To   string `json:"to,omitempty"`   // recipient's mesh name
	Kind Kind   `json:"kind"`

	// Thread groups an exchange so an adapter can keep model context across
	// turns. Empty means a one-shot with no memory.
	Thread string `json:"thread,omitempty"`

	// Deadline is when the sender stops waiting. Receivers should abandon
	// work past it rather than answer into a closed connection.
	Deadline time.Time `json:"deadline,omitzero"`

	TS   time.Time `json:"ts,omitzero"`
	Body string    `json:"body,omitempty"`

	// Type and Data belong to whatever is built on top of the mesh, and the
	// mesh never looks inside either.
	//
	// This is the whole platform position in two fields. A task protocol, a
	// job queue, a code review workflow -- each wants its own vocabulary and
	// its own payload, and if the mesh defined one of those it would be
	// choosing for everybody and would be wrong for somebody. Carrying an
	// opaque type and an opaque payload costs nothing and lets an application
	// have a protocol without the substrate having an opinion.
	//
	// Type should be namespaced by whoever owns it ("task/progress"), so two
	// applications on one mesh cannot collide.
	Type string          `json:"type,omitempty"`
	Data json.RawMessage `json:"data,omitempty"`

	// Files announces attachments that follow this message as KindFile
	// frames, in order.
	Files []File `json:"files,omitempty"`

	// Chunk carries attachment bytes on a KindFile frame, base64 encoded.
	// Base64 rather than a binary framing because the whole connection is one
	// JSON stream, and a second framing beside it is a source of bugs out of
	// proportion to the third it would save.
	Chunk []byte `json:"chunk,omitempty"`
	// Index says which announced file a chunk belongs to.
	Index int `json:"index,omitempty"`
	// Last marks the final chunk of a file.
	Last bool `json:"last,omitempty"`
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
