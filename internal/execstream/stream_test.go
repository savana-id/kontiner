package execstream

import (
	"bytes"
	"encoding/binary"
	"io"
	"strings"
	"testing"
)

func TestFramesRoundTrip(t *testing.T) {
	var buf bytes.Buffer
	flushes := 0
	w := NewWriter(&buf, func() error { flushes++; return nil })
	if err := w.JSON(Start, Session{Instance: "shop-web-1", Command: []string{"sh"}, TTY: true, Size: Size{Cols: 80, Rows: 24}, Term: "xterm-256color"}); err != nil {
		t.Fatal(err)
	}
	big := bytes.Repeat([]byte("x"), MaxPayload+10)
	io.WriteString(w.Stream(Stdin), "")
	w.Stream(Stdin).Write(big)
	w.Frame(Close, nil)

	typ, p, err := Read(&buf)
	s, err2 := DecodeStart(typ, p)
	if err != nil || err2 != nil || s.Instance != "shop-web-1" || !s.TTY || s.Size.Cols != 80 || s.Term != "xterm-256color" {
		t.Fatalf("start: %v %v %+v", err, err2, s)
	}
	var got []byte
	for {
		typ, p, err := Read(&buf)
		if err != nil {
			t.Fatal(err)
		}
		if typ == Close {
			break
		}
		if typ != Stdin || len(p) > MaxPayload {
			t.Fatalf("frame %d of %d bytes", typ, len(p))
		}
		got = append(got, p...)
	}
	if !bytes.Equal(got, big) {
		t.Errorf("payload split lost data: %d bytes", len(got))
	}
	if flushes != 3 {
		t.Errorf("flushes = %d, want one per Frame call (empty writes send nothing)", flushes)
	}
	if _, _, err := Read(&buf); err != io.EOF {
		t.Errorf("end: %v", err)
	}
}

func TestReadRejects(t *testing.T) {
	var hdr [5]byte
	hdr[0] = Stdin
	binary.BigEndian.PutUint32(hdr[1:], MaxPayload+1)
	if _, _, err := Read(bytes.NewReader(hdr[:])); err != ErrTooLarge {
		t.Errorf("oversize: %v", err)
	}
	binary.BigEndian.PutUint32(hdr[1:], 4)
	if _, _, err := Read(bytes.NewReader(append(hdr[:], 'a'))); err != io.ErrUnexpectedEOF {
		t.Errorf("short payload: %v", err)
	}
	if _, err := DecodeStart(Stdin, nil); err == nil || !strings.Contains(err.Error(), "first frame") {
		t.Errorf("not start: %v", err)
	}
	if _, err := DecodeStart(Start, []byte(`{"term":"x; rm -rf /"}`)); err == nil {
		t.Error("bad TERM accepted")
	}
	if !ClientFrame(Resize) || ClientFrame(Exit) || !WorkerFrame(Stderr) || WorkerFrame(Stdin) {
		t.Error("frame direction")
	}
}
