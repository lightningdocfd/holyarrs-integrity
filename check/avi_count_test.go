package check

import (
	"context"
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The count of declared frames is only given when no video is left beyond the last frame counted.
func TestAVIFrameCount(t *testing.T) {
	strh := make([]byte, 56)
	copy(strh, "vids")
	copy(strh[4:], "XVID")
	binary.LittleEndian.PutUint32(strh[32:], 1000)
	strf := make([]byte, 40)
	copy(strf[16:], "XVID")
	hdrl := list("hdrl", list("strl", chunk("strh", strh), chunk("strf", strf)))
	frame := chunk("00dc", cat([]byte{0, 0, 1, 0xB6}, make([]byte, 196)))
	frames := func(n int) []byte {
		var fr [][]byte
		for range n {
			fr = append(fr, frame)
		}
		return cat(fr...)
	}
	file := func(movi []byte) []byte {
		return chunk("RIFF", cat([]byte("AVI "), hdrl, list("movi", movi)))
	}
	whole := file(frames(1000))
	zeros := make([]byte, 70000)
	bad := cat([]byte("00dc"), []byte{0, 0, 0, 0x7f})

	// OpenDML: a second segment whose media list header is zeroed.
	avix := chunk("RIFF", cat([]byte("AVIX"), list("movi", frames(700))))
	copy(avix[12:16], make([]byte, 4))

	// The same segment with its RIFF tag zeroed: the count is all that shows the loss.
	lost := chunk("RIFF", cat([]byte("AVIX"), list("movi", frames(700))))
	copy(lost, make([]byte, 4))

	for _, c := range []struct {
		name  string
		data  []byte
		count bool
	}{
		{"zeros in the middle", file(cat(frames(400), zeros, frames(600))), false},
		{"bad size in the middle", file(cat(frames(400), bad, frames(600))), false},
		{"bad size in a file also cut short", file(cat(frames(200), bad, frames(800)))[:150000], false},
		{"second segment damaged", cat(file(frames(300)), avix), false},
		{"media list size too small", chunk("RIFF", cat([]byte("AVI "), hdrl, list("movi", frames(400)), zeros, frames(600))), false},
		{"damage before the first frame", file(cat(zeros, frames(1000))), false},
		{"cut short by much", whole[:len(whole)/2], true},
		{"cut short by little", whole[:len(whole)-60000], true},
		{"zeros to the end", file(cat(frames(400), zeros)), true},
		{"frames missing, index present", cat(file(frames(400)), chunk("idx1", cat([]byte("00dc"), []byte{16, 0, 0, 0}, make([]byte, 8)))), true},
		{"second segment lost", cat(file(frames(300)), lost), true},
	} {
		p := filepath.Join(t.TempDir(), "a.avi")
		if err := os.WriteFile(p, c.data, 0o600); err != nil {
			t.Fatal(err)
		}
		r := File(context.Background(), p)
		got := strings.Join(r.Reasons, "; ")
		if strings.Contains(got, "no video frames") {
			t.Errorf("%s: got %q", c.name, got)
		}
		if r.Status != Bad || strings.Contains(got, "declared video frames") != c.count {
			t.Errorf("%s: got %s %q, count wanted: %v", c.name, r.Status, got, c.count)
		}
	}
}
