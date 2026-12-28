package check

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
)

type moof struct {
	off  int64
	body []byte
}

// versioned reads the 32-bit field of a full box that sits at v0, or at v1 in version 1.
func versioned(b []byte, v0, v1 int) (uint32, bool) {
	if len(b) > 0 && b[0] == 1 {
		v0 = v1
	}
	if len(b) < v0+4 {
		return 0, false
	}
	return be.Uint32(b[v0:]), true
}

// duration reads a time field that is 64 bits wide in version 1 of its box.
func duration(b []byte, v0, v1 int) uint64 {
	switch {
	case len(b) >= v1+8 && b[0] == 1:
		return be.Uint64(b[v1:])
	case len(b) >= v0+4 && b[0] == 0:
		return uint64(be.Uint32(b[v0:]))
	}
	return 0
}

// nextMoof finds the next movie fragment at or after off, 0 when there is none.
func nextMoof(ctx context.Context, f *os.File, off, size int64) (int64, error) {
	buf := make([]byte, 1<<20)
	for off < size {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		n, err := f.ReadAt(buf, off)
		if err != nil && !errors.Is(err, io.EOF) {
			return 0, err
		}
		for p := 0; ; p++ {
			i := bytes.Index(buf[p:n], []byte("moof"))
			if i < 0 {
				break
			}
			p += i
			if p >= 4 && p+12 <= n && string(buf[p+8:p+12]) == "mfhd" {
				return off + int64(p) - 4, nil
			}
		}
		if n < len(buf) {
			break
		}
		off += int64(n) - 16
	}
	return 0, nil
}

// sidxSeconds is the play time a segment index covers.
func sidxSeconds(b []byte) float64 {
	p := 20
	if len(b) > 0 && b[0] == 1 {
		p = 28
	}
	if len(b) < p+4 || be.Uint32(b[8:]) == 0 {
		return 0
	}
	n := min(int(be.Uint16(b[p+2:])), (len(b)-p-4)/12)
	total := 0.0
	for i := range n {
		total += float64(be.Uint32(b[p+4+i*12+4:]))
	}
	return total / float64(be.Uint32(b[8:]))
}

// fragTrack is what fragments need to know about a track.
type fragTrack struct {
	*mp4Track
	trex  []byte
	scale float64
	clock uint64 // where the next fragment starts
	end   uint64
}

func (m *mp4File) fragments(top map[string][][]byte, moofs []moof, tracks map[uint32]*mp4Track, sidx float64) {
	info := map[uint32]*fragTrack{}
	emptyEdit := false
	for _, trak := range top["trak"] {
		id, _ := versioned(child(trak, "tkhd"), 12, 20)
		mdhd := child(trak, "mdia", "mdhd")
		scale, _ := versioned(mdhd, 12, 20)
		if tracks[id] != nil {
			length := duration(mdhd, 16, 24)
			if length == 1<<32-1 || length == 1<<64-1 { // unknown
				length = 0
			}
			info[id] = &fragTrack{mp4Track: tracks[id], scale: float64(scale), clock: length, end: length}
		}
		// A list that starts with a gap makes the movie longer than its media.
		if e := child(trak, "edts", "elst"); len(e) >= 16 && (e[0] == 0 && be.Uint32(e[12:]) == 1<<32-1 || len(e) >= 24 && e[0] == 1 && be.Uint64(e[16:]) == 1<<64-1) {
			emptyEdit = true
		}
	}
	var mvex map[string][][]byte
	if len(top["mvex"]) > 0 {
		mvex, _ = boxes(top["mvex"][0])
	}
	for _, trex := range mvex["trex"] {
		if len(trex) >= 24 && info[be.Uint32(trex[4:])] != nil {
			info[be.Uint32(trex[4:])].trex = trex
		}
	}
	// Deferred as well, so that a check which stops early judges the offsets it saw the same way.
	defer m.misplaced(info)
	for _, mf := range moofs {
		if m.ctx.Err() != nil {
			m.r.unknown("stopped")
			return
		}
		kids, ok := namedBoxes(mf.body)
		next := mf.off
		for _, traf := range kids["traf"] {
			var good bool
			if next, good = m.traf(traf, mf.off, next, info); !good {
				ok = false
			}
			if m.halted {
				return
			}
		}
		if !ok {
			m.r.bad("damaged fragment index at byte %d", mf.off)
		}
	}

	if m.misplaced(info) {
		return
	}
	end := 0.0
	for _, t := range info {
		if t.scale > 0 {
			end = max(end, float64(t.end)/t.scale)
		}
	}
	want := sidx
	if scale, ok := versioned(first(top["mvhd"]), 12, 20); ok && scale > 0 && len(mvex["mehd"]) > 0 {
		want = max(want, float64(duration(mvex["mehd"][0], 4, 4))/float64(scale))
	}
	if want >= end*0.98 && want > 0 && !emptyEdit {
		checkDuration(m.r, end, want)
	} else {
		m.r.note("fragmented file without a declared length: a cut between fragments cannot be detected")
	}
}

// misplaced reports whether every sample counted so far misses the media data. That means the
// offsets were misread, so the counts are dropped and the file is not judged by them.
func (m *mp4File) misplaced(info map[uint32]*fragTrack) bool {
	all, outside := int64(0), int64(0)
	for _, t := range info {
		all, outside = all+t.total, outside+t.outside
	}
	if all == 0 || outside != all || len(m.mdat) == 0 {
		return false
	}
	for _, t := range info {
		t.outside = 0
	}
	m.r.unknown("fragment offsets are not understood")
	return true
}

// namedBoxes is boxes that also rejects unreadable box names.
func namedBoxes(b []byte) (map[string][][]byte, bool) {
	m, ok := boxes(b)
	for name := range m {
		ok = ok && fourccOK([]byte(name))
	}
	return m, ok
}

func first(b [][]byte) []byte {
	if len(b) == 0 {
		return nil
	}
	return b[0]
}

// traf checks one track fragment and returns where its data ends; false means its boxes are damaged.
func (m *mp4File) traf(b []byte, moofOff, next int64, info map[uint32]*fragTrack) (int64, bool) {
	kids, ok := namedBoxes(b)
	tfhd := first(kids["tfhd"])
	if !ok || len(tfhd) < 8 {
		return next, false
	}
	t := info[be.Uint32(tfhd[4:])]
	if t == nil {
		t = &fragTrack{mp4Track: &mp4Track{}} // a track the index does not describe
	}
	flags := be.Uint32(tfhd) & 0xffffff
	desc, dur, size := uint32(1), uint32(0), uint32(0)
	if t.trex != nil {
		desc, dur, size = be.Uint32(t.trex[8:]), be.Uint32(t.trex[12:]), be.Uint32(t.trex[16:])
	}
	base, rest := next, tfhd[8:]
	if flags&0x20000 != 0 {
		base = moofOff
	}
	if flags&1 != 0 {
		if len(rest) < 8 {
			return next, false
		}
		base, rest = int64(be.Uint64(rest)), rest[8:]
	}
	for _, opt := range []struct {
		flag uint32
		to   *uint32
	}{{2, &desc}, {8, &dur}, {16, &size}} {
		if flags&opt.flag == 0 {
			continue
		}
		if len(rest) < 4 {
			return next, false
		}
		*opt.to, rest = be.Uint32(rest), rest[4:]
	}
	if tfdt := first(kids["tfdt"]); len(tfdt) >= 8 {
		t.clock = duration(tfdt, 4, 4)
	}
	off := base
	for _, run := range kids["trun"] {
		if len(run) < 8 {
			return next, false
		}
		flags, count, rest := be.Uint32(run)&0xffffff, int64(be.Uint32(run[4:])), run[8:]
		if flags&1 != 0 {
			if len(rest) < 4 {
				return next, false
			}
			off, rest = base+int64(int32(be.Uint32(rest))), rest[4:]
		}
		if flags&4 != 0 {
			if len(rest) < 4 {
				return next, false
			}
			rest = rest[4:]
		}
		width := int64(0)
		for _, f := range []uint32{0x100, 0x200, 0x400, 0x800} {
			if flags&f != 0 {
				width += 4
			}
		}
		if count*width > int64(len(rest)) || t.video && count > 1<<24 {
			return next, false
		}
		if width == 0 && !t.video {
			m.sound(t.mp4Track, off, count)
			off += count * int64(size)
			t.clock += uint64(count) * uint64(dur)
			t.end = max(t.end, t.clock)
			continue
		}
		for range count {
			d, s, field := dur, size, rest
			if flags&0x100 != 0 {
				d, field = be.Uint32(field), field[4:]
			}
			if flags&0x200 != 0 {
				s = be.Uint32(field)
			}
			rest = rest[width:]
			if !m.sample(t.mp4Track, int(desc)-1, off, int64(s)) {
				m.halted = true
				return next, true
			}
			off += int64(s)
			t.clock += uint64(d)
			t.end = max(t.end, t.clock)
		}
	}
	return off, true
}
