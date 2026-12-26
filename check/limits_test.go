package check

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// quickly fails when a crafted file keeps the checker busy.
func quickly(t *testing.T, name string, data []byte) Result {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, data, 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan Result, 1)
	go func() { done <- File(context.Background(), p) }()
	select {
	case r := <-done:
		return r
	case <-time.After(60 * time.Second):
		t.Fatalf("%s: still checking", name)
		return Result{}
	}
}

func TestEndlessSampleTable(t *testing.T) {
	frame := cat([]byte{0, 0, 1, 0xb6}, fill(1<<20))
	entry := box("XVID", make([]byte, 78))
	stbl := box("stbl", box("stsd", w(0, 1), entry), box("stsz", w(0, uint32(len(frame)), 1<<25)),
		box("stsc", w(0, 1, 1, 1, 1)), box("stco", w(0, 1<<16), bytes.Repeat(w(16), 1<<16)))
	moov := box("moov", box("trak", box("mdia", box("hdlr", w(0, 0), []byte("vide"), w(0, 0, 0)), box("minf", stbl))))
	if r := quickly(t, "loop.mp4", cat(box("wide"), box("mdat", frame), moov)); r.Status != Unknown {
		t.Errorf("%s %v %v", r.Status, r.Reasons, r.Notes)
	}
}

func TestCountlessBoxes(t *testing.T) {
	if m, ok := boxes(bytes.Repeat(box("free"), 1<<21)); ok || len(m["free"]) > 1<<20 {
		t.Errorf("%d boxes kept", len(m["free"]))
	}
	if r := quickly(t, "mdats.mp4", bytes.Repeat(box("mdat"), 3<<20)); r.Status != Unknown {
		t.Errorf("%s %v %v", r.Status, r.Reasons, r.Notes)
	}
}

func TestLongCodecName(t *testing.T) {
	long := bytes.Repeat([]byte("V"), 2<<20)
	body := cat(el(0x1549A966, u(0x2AD7B1, 1_000_000)),
		el(0x1654AE6B, el(0xAE, u(0xD7, 1), u(0x73C5, 1), u(0x83, 1), el(0x86, long))),
		el(0x1F43B675, u(0xE7, 0), el(0xA3, []byte{0x81, 0, 0, 0x80, 1, 2, 3})))
	r := quickly(t, "codec.mkv", cat(el(0x1A45DFA3, el(0x4282, []byte("matroska"))), el(0x18538067, body)))
	if len(r.Codec) > 1000 {
		t.Errorf("codec of %d bytes, %s", len(r.Codec), r.Status)
	}
	for _, n := range append(r.Notes, r.Reasons...) {
		if len(n) > 1000 {
			t.Errorf("note of %d bytes", len(n))
		}
	}
}
