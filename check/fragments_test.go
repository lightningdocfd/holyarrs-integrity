package check

import (
	"bytes"
	"context"
	"encoding/binary"
	"os"
	"path/filepath"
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

// misplacedMP4 is a fragmented file of ten seconds whose first n fragments point far past its
// media data, declaring the given length.
func misplacedMP4(n int, seconds uint32) []byte {
	init, f := fragMP4(1, seconds, cat([]byte{0, 0, 1, 0xb6}, fill(100)))
	for _, frag := range f[:n] {
		binary.BigEndian.PutUint64(frag[bytes.Index(frag, []byte("tfhd"))+12:], 1<<40)
	}
	return cat(init, cat(f...))
}

// Only offsets that all miss are taken as misread; otherwise the missing samples are damage.
func TestMisplacedOffsetsThatAreDamage(t *testing.T) {
	// A length the file falls short of must not count against offsets that were misread.
	verdict(t, "all.mp4", misplacedMP4(10, 100), Unknown)
	// No declared length here, so only the missing samples can make these bad.
	verdict(t, "some.mp4", misplacedMP4(1, 0), Bad)
	verdict(t, "nomedia.mp4", bytes.ReplaceAll(misplacedMP4(10, 0), []byte("mdat"), []byte("free")), Bad)
}

// Offsets the full check does not trust must not become damage because the check stopped early.
func TestStoppedCheckTrustsNoMisplacedOffsets(t *testing.T) {
	p := filepath.Join(t.TempDir(), "a.mp4")
	if err := os.WriteFile(p, misplacedMP4(10, 100), 0o600); err != nil {
		t.Fatal(err)
	}
	for n := range 100 {
		if r := File(&cancelAfter{context.Background(), n}, p); r.Status != Unknown {
			t.Fatalf("stopped after %d: %s %v", n, r.Status, r.Reasons)
		}
	}
}

// The limit on samples ends a check early too. Samples found before it still count once any of
// them was where the index said.
func TestWorkLimitAndMisplacedOffsets(t *testing.T) {
	for _, c := range []struct {
		misplaced int // fragments
		taken     int64
		want      Status
		outside   int64
	}{{10, 3, Unknown, 0}, {1, 8, Bad, 5}} {
		b := misplacedMP4(c.misplaced, 0)
		top, _ := boxes(b)
		moov, _ := boxes(top["moov"][0])
		var moofs []moof
		for _, body := range top["moof"] {
			moofs = append(moofs, moof{body: body})
		}
		track := &mp4Track{video: true}
		r := &Result{Status: OK, Size: int64(len(b))}
		m := &mp4File{ctx: context.Background(), r: r, mdat: []span{{0, int64(len(b))}}, steps: 1<<27 - c.taken}
		m.fragments(moov, moofs, map[uint32]*mp4Track{1: track}, 0)
		// checkMP4 turns any count left here into damage.
		if r.Status == OK {
			t.Fatal("the limit was not reached")
		}
		got := Unknown
		if track.outside > 0 {
			got = Bad
		}
		if got != c.want || track.total != c.taken || track.outside != c.outside {
			t.Errorf("%d misplaced: %d of %d outside", c.misplaced, track.outside, track.total)
		}
	}
}
