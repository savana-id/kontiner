// Package execstream is the wire format of interactive kt exec sessions
// (kt exec -i / -t). A session is two byte streams of frames: the client's
// (start, stdin, end of stdin, window size) and the worker's (stdout,
// stderr, exit). The master passes frames between the CLI and the worker
// that runs the instance; neither side ever connects to the other directly.
//
// A frame is a 1-byte type, a 4-byte big-endian payload length, and the
// payload.
package execstream

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sync"
)

// Frame types.
const (
	// Client to worker.
	Start  byte = 1 // JSON Session, the first frame of a session
	Stdin  byte = 2 // bytes for the command's standard input
	Close  byte = 3 // end of standard input (no payload)
	Resize byte = 4 // JSON Size: the client terminal's new size

	// Worker to client.
	Stdout byte = 16 // bytes the command wrote (with a terminal: all output)
	Stderr byte = 17 // bytes the command wrote to standard error
	Exit   byte = 18 // JSON Result, the last frame of a session
)

// MaxPayload bounds one frame. Writers split larger data.
const MaxPayload = 32 << 10

// Session opens a session: the payload of the Start frame.
type Session struct {
	Instance string   `json:"instance"`
	Command  []string `json:"command"`
	// Stdin: the client sends standard input (kt exec -i).
	Stdin bool `json:"stdin,omitempty"`
	// TTY: run the command on a terminal (kt exec -t); output then comes
	// as Stdout only.
	TTY  bool   `json:"tty,omitempty"`
	Size Size   `json:"size,omitempty"`
	Term string `json:"term,omitempty"` // the client's TERM, for the command
}

// Size is a terminal size in character cells.
type Size struct {
	Cols uint16 `json:"cols"`
	Rows uint16 `json:"rows"`
}

// Result is how a session ended.
type Result struct {
	ExitCode int `json:"exitCode"`
	// Error is why the command could not run (or the session broke).
	Error string `json:"error,omitempty"`
}

var termRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]{0,63}$`)

// ValidTerm reports whether t is safe to pass as TERM.
func ValidTerm(t string) bool { return termRE.MatchString(t) }

// ErrTooLarge is returned for a frame longer than MaxPayload.
var ErrTooLarge = errors.New("exec stream: frame too large")

// Read reads one frame.
func Read(r io.Reader) (byte, []byte, error) {
	var hdr [5]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, err
	}
	n := binary.BigEndian.Uint32(hdr[1:])
	if n > MaxPayload {
		return 0, nil, ErrTooLarge
	}
	p := make([]byte, n)
	if _, err := io.ReadFull(r, p); err != nil {
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		return 0, nil, err
	}
	return hdr[0], p, nil
}

// Writer writes frames; it is safe for concurrent use, and flushes after
// each frame when the underlying writer can (an HTTP response).
type Writer struct {
	mu    sync.Mutex
	w     io.Writer
	flush func() error
}

// NewWriter writes frames to w. flush, when not nil, is called after each
// frame.
func NewWriter(w io.Writer, flush func() error) *Writer {
	return &Writer{w: w, flush: flush}
}

// Frame writes one frame, splitting a payload larger than MaxPayload.
func (fw *Writer) Frame(t byte, p []byte) error {
	fw.mu.Lock()
	defer fw.mu.Unlock()
	for first := true; first || len(p) > 0; first = false {
		chunk := p
		if len(chunk) > MaxPayload {
			chunk = chunk[:MaxPayload]
		}
		p = p[len(chunk):]
		var hdr [5]byte
		hdr[0] = t
		binary.BigEndian.PutUint32(hdr[1:], uint32(len(chunk)))
		if _, err := fw.w.Write(hdr[:]); err != nil {
			return err
		}
		if _, err := fw.w.Write(chunk); err != nil {
			return err
		}
	}
	if fw.flush != nil {
		return fw.flush()
	}
	return nil
}

// JSON writes v as the payload of one frame.
func (fw *Writer) JSON(t byte, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if len(b) > MaxPayload {
		return ErrTooLarge
	}
	return fw.Frame(t, b)
}

// Stream returns an io.Writer whose writes become frames of type t.
func (fw *Writer) Stream(t byte) io.Writer { return streamWriter{fw, t} }

type streamWriter struct {
	fw *Writer
	t  byte
}

func (s streamWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if err := s.fw.Frame(s.t, p); err != nil {
		return 0, err
	}
	return len(p), nil
}

// ClientFrame reports whether t may come from the client after Start.
func ClientFrame(t byte) bool { return t == Stdin || t == Close || t == Resize }

// WorkerFrame reports whether t may come from the worker.
func WorkerFrame(t byte) bool { return t == Stdout || t == Stderr || t == Exit }

// DecodeStart parses and checks the first client frame.
func DecodeStart(t byte, p []byte) (Session, error) {
	var s Session
	if t != Start {
		return s, fmt.Errorf("exec stream: the first frame must be start, got type %d", t)
	}
	if err := json.Unmarshal(p, &s); err != nil {
		return s, fmt.Errorf("exec stream: start: %w", err)
	}
	if s.Term != "" && !ValidTerm(s.Term) {
		return s, fmt.Errorf("exec stream: invalid TERM %q", s.Term)
	}
	return s, nil
}

// Hold blocks writers until Release: the owner of the underlying writer
// can finish its own writes (an HTTP response header) first.
func (fw *Writer) Hold() { fw.mu.Lock() }

// Release ends Hold.
func (fw *Writer) Release() { fw.mu.Unlock() }

// Detach makes later frames go nowhere, once the underlying writer must no
// longer be used (its HTTP handler returned).
func (fw *Writer) Detach() {
	fw.mu.Lock()
	fw.w, fw.flush = io.Discard, nil
	fw.mu.Unlock()
}
