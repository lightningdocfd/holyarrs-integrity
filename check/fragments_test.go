package check

import (
	"context"
	"encoding/binary"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// cancelAfter is a context that is cancelled once it has been asked a number of times.
type cancelAfter struct {
	context.Context
	left int
}

func (c *cancelAfter) Err() error {
	if c.left--; c.left < 0 {
		return context.Canceled
	}
	return nil
}

// misplacedMP4 is a fragmented file whose sample offsets all point far past its media data.
func misplacedMP4() []byte {
	init, f := fragMP4(1, 0, cat([]byte{0, 0, 1, 0xb6}, fill(100)))
	b := cat(init, cat(f...))
	for i := range len(b) - 20 {
		if string(b[i:i+4]) == "tfhd" {
			binary.BigEndian.PutUint64(b[i+12:], 1<<40)
		}
	}
	return b
}

// Offsets the full check does not trust must not become damage because the check stopped early.
func TestStoppedCheckTrustsNoMisplacedOffsets(t *testing.T) {
	p := filepath.Join(t.TempDir(), "a.mp4")
	if err := os.WriteFile(p, misplacedMP4(), 0o600); err != nil {
		t.Fatal(err)
	}
	for n := range 100 {
		if r := File(&cancelAfter{context.Background(), n}, p); r.Status != Unknown {
			t.Fatalf("stopped after %d: %s %v", n, r.Status, r.Reasons)
		}
	}
}

// The limit on samples ends a check early too.
func TestWorkLimitTrustsNoMisplacedOffsets(t *testing.T) {
	b := misplacedMP4()
	top, _ := boxes(b)
	moov, _ := boxes(top["moov"][0])
	track := &mp4Track{video: true}
	r := &Result{Status: OK, Size: int64(len(b))}
	m := &mp4File{ctx: context.Background(), r: r, mdat: []span{{0, int64(len(b))}}, steps: 1<<27 - 3}
	var moofs []moof
	for _, body := range slices.Clone(top["moof"]) {
		moofs = append(moofs, moof{body: body})
	}
	m.fragments(moov, moofs, map[uint32]*mp4Track{1: track}, 0)
	if r.Status != Unknown || track.total == 0 || track.outside != 0 {
		t.Errorf("%s: %d of %d outside", r.Status, track.outside, track.total)
	}
}
