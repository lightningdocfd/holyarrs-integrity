package check

import (
	"context"
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A gap in the middle stops the reading; the frames beyond it were not counted, so none are reported missing.
func TestAVIGapGivesNoFrameCount(t *testing.T) {
	frame := chunk("00dc", []byte{0, 0, 1, 0xB6, 1, 2})
	strh := make([]byte, 56)
	copy(strh, "vids")
	copy(strh[4:], "XVID")
	binary.LittleEndian.PutUint32(strh[32:], 1000)
	strf := make([]byte, 40)
	copy(strf[16:], "XVID")
	var fr [][]byte
	for range 1000 {
		fr = append(fr, frame)
	}
	for name, gap := range map[string][]byte{
		"zeros":   make([]byte, 70000),
		"overrun": cat([]byte("00dc"), []byte{0, 0, 0, 0x7f}),
	} {
		movi := cat(cat(fr[:500]...), gap, cat(fr[500:]...))
		data := chunk("RIFF", cat([]byte("AVI "), list("hdrl", list("strl", chunk("strh", strh), chunk("strf", strf))), list("movi", movi)))
		p := filepath.Join(t.TempDir(), name+".avi")
		if err := os.WriteFile(p, data, 0o600); err != nil {
			t.Fatal(err)
		}
		r := File(context.Background(), p)
		if got := strings.Join(r.Reasons, "; "); r.Status != Bad || strings.Contains(got, "declared video frames") {
			t.Errorf("%s: got %s %q", name, r.Status, got)
		}
	}
}

// In a file cut short the frames really are gone, so the count stays.
func TestAVICutShortKeepsFrameCount(t *testing.T) {
	strh := make([]byte, 56)
	copy(strh, "vids")
	copy(strh[4:], "XVID")
	binary.LittleEndian.PutUint32(strh[32:], 1000)
	strf := make([]byte, 40)
	copy(strf[16:], "XVID")
	frame := chunk("00dc", cat([]byte{0, 0, 1, 0xB6}, make([]byte, 196)))
	var fr [][]byte
	for range 1000 {
		fr = append(fr, frame)
	}
	data := chunk("RIFF", cat([]byte("AVI "), list("hdrl", list("strl", chunk("strh", strh), chunk("strf", strf))), list("movi", cat(fr...))))
	p := filepath.Join(t.TempDir(), "cut.avi")
	if err := os.WriteFile(p, data[:len(data)/2], 0o600); err != nil {
		t.Fatal(err)
	}
	r := File(context.Background(), p)
	if got := strings.Join(r.Reasons, "; "); r.Status != Bad || !strings.Contains(got, "of 1000 declared video frames") {
		t.Errorf("got %s %q", r.Status, got)
	}
}
