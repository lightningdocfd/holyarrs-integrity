package check

import (
	"context"
	"encoding/binary"
	"os"
	"slices"
	"sort"
)

var be = binary.BigEndian

// boxes splits a buffer into child boxes; ok is false when a size does not fit.
func boxes(b []byte) (map[string][][]byte, bool) {
	m := map[string][][]byte{}
	for count := 0; len(b) >= 8; count++ {
		if count == 1<<20 { // no real index comes near this, and each box costs memory
			return m, false
		}
		n, h := uint64(be.Uint32(b)), uint64(8)
		if n == 1 && len(b) >= 16 {
			n, h = be.Uint64(b[8:]), 16
		} else if n == 0 {
			n = uint64(len(b))
		}
		if n < h || n > uint64(len(b)) {
			return m, false
		}
		m[string(b[4:8])] = append(m[string(b[4:8])], b[h:n])
		b = b[n:]
	}
	return m, true
}

func child(b []byte, path ...string) []byte {
	for _, name := range path {
		m, _ := boxes(b)
		if len(m[name]) == 0 {
			return nil
		}
		b = m[name][0]
	}
	return b
}

// table returns the entry count and entries of a full box whose count sits at off.
func table(b []byte, off, width int) (int, []byte, bool) {
	if len(b) < off+4 {
		return 0, nil, false
	}
	n := int(be.Uint32(b[off:]))
	rest := b[off+4:]
	if n < 0 || n > len(rest)/width {
		return 0, nil, false
	}
	return n, rest, true
}

type span struct{ from, to int64 }

// mp4File is the state shared by the index and fragment checks of one file.
type mp4File struct {
	ctx    context.Context
	f      *os.File
	r      *Result
	mdat   []span // in file order
	buf    []byte
	frames int // video samples seen
	bulk   bool
	halted bool  // a fragment sample could not be taken, so stop
	steps  int64 // samples visited one by one
	read   int64 // bytes of samples read
}

type mp4Track struct {
	video  bool
	spare  bool                 // neither picture nor sound
	remote bool                 // the samples are in another file
	checks []func([]byte) error // by sample description
	tally  tally
	total  int64
	// outside counts samples that are not in the media data.
	outside int64
}

// inMedia reports whether a sample lies inside one media data box.
func (m *mp4File) inMedia(off, size int64) bool {
	i := sort.Search(len(m.mdat), func(i int) bool { return m.mdat[i].to >= off })
	if i+1 < len(m.mdat) && size > 0 && off == m.mdat[i].to {
		i++ // an empty sample may sit on the edge between two boxes
	}
	return i < len(m.mdat) && off >= m.mdat[i].from && size <= m.mdat[i].to-off
}

// sound counts n equal samples stored together; only their start is checked, as QuickTime misstates packed sound sizes.
func (m *mp4File) sound(t *mp4Track, off, n int64) {
	t.total += n
	m.bulk = m.bulk || !t.spare
	if n > 0 && !m.inMedia(off, 1) {
		t.outside += n
	}
}

// sample checks one sample; false means the file could not be read.
func (m *mp4File) sample(t *mp4Track, desc int, off, size int64) bool {
	if m.steps++; m.ctx.Err() != nil {
		m.r.unknown("stopped")
		return false
	}
	if m.steps > 1<<27 || m.read > 2*m.r.Size+1<<30 { // a crafted index can name the same data without end
		m.r.unknown("the index lists far more samples than the file holds")
		return false
	}
	t.total++
	if t.video && !t.spare {
		m.frames++
	}
	if !m.inMedia(off, size) {
		t.outside++
		return true
	}
	if desc < 0 || desc >= len(t.checks) || t.checks[desc] == nil || size > 64<<20 {
		return true
	}
	m.read += size
	if int64(cap(m.buf)) < size {
		m.buf = make([]byte, size)
	}
	if _, err := m.f.ReadAt(m.buf[:size], off); err != nil {
		m.r.unknown("read: %v", err)
		return false
	}
	t.tally.frame(t.checks[desc], m.buf[:size])
	return true
}

// maxJumps is how many damaged stretches of a fragmented file are passed over before the rest is left unread.
const maxJumps = 8

func checkMP4(ctx context.Context, f *os.File, r *Result) {
	m := &mp4File{ctx: ctx, f: f, r: r}
	var moov []byte
	var moofs []moof
	var sidx float64
	loaded, short, jumps := int64(0), int64(0), 0
	for off := int64(0); off < r.Size; {
		var h [16]byte
		if r.Size-off < 8 {
			r.note("%d stray bytes at the end", r.Size-off)
			break
		}
		if _, err := f.ReadAt(h[:min(16, r.Size-off)], off); err != nil {
			r.unknown("read: %v", err)
			return
		}
		n, hl := int64(be.Uint32(h[:])), int64(8)
		if n == 1 {
			n, hl = int64(be.Uint64(h[8:])), 16
		} else if n == 0 {
			n = r.Size - off
		}
		if r.Size-off < hl {
			n = 0 // the 64-bit size itself is cut off
		}
		if loaded += 32; ctx.Err() != nil { // every box counts, however small
			r.unknown("stopped")
			return
		}
		if loaded > 64<<20 {
			r.unknown("index is too large to load")
			return
		}
		name := string(h[4:8])
		if name == "\x00\x00\x00\x00" && n == r.Size-off {
			r.note("the last %d bytes are not in any box", n)
		}
		if len(moofs) > 0 && (n < hl || n > r.Size-off || !fourccOK(h[4:8])) {
			next, err := nextMoof(ctx, f, off+1, r.Size)
			if err != nil {
				r.unknown("read: %v", err)
				return
			}
			if next > 0 {
				r.bad("damaged from byte %d: the file carries on at byte %d, so replace it", off, next)
				if jumps++; jumps == maxJumps { // each one reads up to 1 MB, and the verdict stands
					break
				}
				off = next
				continue
			}
		}
		trailing := moov != nil && len(m.mdat) > 0 && name != "mdat" && name != "moov" && name != "moof"
		if trailing && (n < hl || n > r.Size-off) {
			r.note("%d unrecognised bytes at the end", r.Size-off)
			break
		}
		if n < hl {
			r.bad("broken box header at byte %d", off)
			break
		}
		if n > r.Size-off && name == "mdat" && moov != nil && len(moofs) == 0 {
			short = n - (r.Size - off) // harmless when every sample is present
			n = r.Size - off
		} else if n > r.Size-off {
			r.bad("%q box needs %d bytes past the end of the file (cut short)", name, n-(r.Size-off))
			n = r.Size - off
		}
		switch name {
		case "moov", "moof", "sidx":
			if loaded += n; loaded > 64<<20 {
				r.unknown("index is too large to load")
				return
			}
			b := make([]byte, n-hl)
			if _, err := f.ReadAt(b, off+hl); err != nil {
				r.unknown("read: %v", err)
				return
			}
			switch name {
			case "moov":
				moov = b
			case "moof":
				moofs = append(moofs, moof{off, b})
			default:
				sidx = max(sidx, sidxSeconds(b))
			}
		case "mdat":
			m.mdat = append(m.mdat, span{off + hl, off + n})
		}
		off += n
	}
	if moov == nil {
		r.bad("no index (moov box)")
		return
	}
	top, ok := boxes(moov)
	if !ok {
		r.bad("damaged index (moov box)")
	}
	tracks := map[uint32]*mp4Track{}
	var order []*mp4Track
	if len(top["cmov"])+len(top["rmra"]) > 0 {
		r.unknown("a compressed index or a link to another movie is not supported")
		return
	}
	kindOf := func(trak []byte) string {
		if hdlr := child(trak, "mdia", "hdlr"); len(hdlr) >= 12 {
			return string(hdlr[8:12])
		}
		return ""
	}
	played := slices.ContainsFunc(top["trak"], func(trak []byte) bool { return kindOf(trak) == "vide" && !isDisabled(trak) })
	videos := 0
	for _, trak := range top["trak"] {
		kind := kindOf(trak)
		t := &mp4Track{video: kind == "vide", spare: kind != "vide" && kind != "soun" || kind == "vide" && played && isDisabled(trak), remote: isRemote(trak)}
		if t.video {
			videos++
		}
		if t.video && !t.spare {
			t.checks = mp4FrameCheckers(r, child(trak, "mdia", "minf", "stbl", "stsd"))
		}
		if id, ok := versioned(child(trak, "tkhd"), 12, 20); ok {
			tracks[id] = t
		}
		order = append(order, t)
		m.indexed(t, trak)
	}
	if len(moofs) > 0 {
		m.fragments(top, moofs, tracks, sidx)
	}
	lost := false
	for _, t := range order {
		switch {
		case t.outside == 0:
		case t.remote:
			r.unknown("a track keeps its data in another file")
		case t.spare:
			r.note("%d of %d samples of a track that is not played are missing", t.outside, t.total)
		default:
			lost = true
			r.bad("%d of %d samples point outside the media data", t.outside, t.total)
		}
		t.tally.report(r)
	}
	switch {
	case short == 0:
	case lost || m.bulk || len(moofs) > 0:
		r.bad("\"mdat\" box needs %d bytes past the end of the file (cut short)", short)
	default:
		r.note("media data is %d bytes shorter than stated, but no sample is missing", short)
	}
	switch {
	case videos == 0 && len(order) > 0:
		r.unknown("no video track, so not judged")
	case videos == 0:
		r.bad("no tracks")
	case m.frames == 0 && r.Status == OK:
		r.bad("no video frames")
	}
}

// isDisabled reports whether players skip a track, as they do for chapter pictures.
func isDisabled(trak []byte) bool {
	tkhd := child(trak, "tkhd")
	return len(tkhd) >= 4 && tkhd[3]&1 == 0
}

// isRemote reports whether a track refers to media data in another file.
func isRemote(trak []byte) bool {
	dref := child(trak, "mdia", "minf", "dinf", "dref")
	if len(dref) < 8 {
		return false
	}
	kinds, _ := boxes(dref[8:])
	for _, entries := range kinds {
		for _, e := range entries {
			if len(e) > 4 && e[3]&1 == 0 {
				return true
			}
		}
	}
	return false
}

// indexed checks the samples listed in a track's own tables.
func (m *mp4File) indexed(t *mp4Track, trak []byte) {
	r, damaged := m.r, m.r.bad
	if t.spare {
		damaged = r.note
	}
	stbl := child(trak, "mdia", "minf", "stbl")
	stsz := child(stbl, "stsz")
	stsc := child(stbl, "stsc")
	offs, width := child(stbl, "stco"), 4
	if offs == nil {
		offs, width = child(stbl, "co64"), 8
	}
	if stsz == nil || stsc == nil || offs == nil || len(stsz) < 12 {
		if t.video {
			r.unknown("video sample tables are missing or in an unsupported form")
		}
		return
	}
	fixed := int64(be.Uint32(stsz[4:]))
	count := int64(be.Uint32(stsz[8:]))
	bulk := fixed > 0 && !t.video // uncompressed sound counts every sample
	if fixed == 0 && count > int64(len(stsz)-12)/4 || t.video && count > 1<<26 {
		damaged("damaged sample size table")
		return
	}
	nChunks, chunks, ok1 := table(offs, 4, width)
	nRuns, runs, ok2 := table(stsc, 4, 12)
	if count == 0 && ok1 && nChunks == 0 {
		return // a fragmented file keeps its samples elsewhere
	}
	if !ok1 || !ok2 || nRuns == 0 {
		damaged("damaged chunk tables")
		return
	}
	sample := int64(0)
	for c := 0; c < nChunks && sample < count; c++ {
		if m.ctx.Err() != nil {
			r.unknown("stopped")
			return
		}
		var off int64
		if width == 4 {
			off = int64(be.Uint32(chunks[c*4:]))
		} else {
			off = int64(be.Uint64(chunks[c*8:]))
		}
		run := sort.Search(nRuns, func(i int) bool { return int(be.Uint32(runs[i*12:])) > c+1 }) - 1
		if run < 0 {
			damaged("damaged chunk run table")
			return
		}
		per, desc := int64(be.Uint32(runs[run*12+4:])), int(be.Uint32(runs[run*12+8:]))-1
		if bulk {
			n := min(per, count-sample)
			m.sound(t, off, n)
			sample += n
			continue
		}
		for i := int64(0); i < per && sample < count; i++ {
			size := fixed
			if fixed == 0 {
				size = int64(be.Uint32(stsz[12+sample*4:]))
			}
			sample++
			if !m.sample(t, desc, off, size) {
				return
			}
			off += size
		}
	}
	if sample < count {
		damaged("chunk tables cover %d of %d samples", sample, count)
	}
}

// mp4FrameCheckers returns one frame check per sample description, nil where there is none.
func mp4FrameCheckers(r *Result, stsd []byte) []func([]byte) error {
	var out []func([]byte) error
	if len(stsd) < 16 {
		return nil
	}
	for entry := stsd[8:]; len(entry) >= 8; {
		n := int(be.Uint32(entry))
		if n < 86 || n > len(entry) {
			r.note("no frame check for this video sample entry")
			break
		}
		fourcc, kids := string(entry[4:8]), entry[86:n]
		entry = entry[n:]
		var codec string
		var private []byte
		switch fourcc {
		case "avc1", "avc3":
			codec, private = "h264", child(kids, "avcC")
		case "hvc1", "hev1", "dvh1", "dvhe":
			codec, private = "hevc", child(kids, "hvcC")
		case "av01":
			codec = "av1"
		case "mp4v":
			codec = esdsCodec(child(kids, "esds"))
		case "s263", "h263":
			codec = "h263"
		case "vc-1":
			if c := child(kids, "dvc1"); len(c) > 0 && c[0]>>4 == 12 {
				codec = "vc1"
			}
		default:
			codec = fourccCodec(fourcc)
		}
		if r.Codec == "" { // later tracks are often chapter pictures
			if r.Codec = codec; codec == "" {
				r.Codec = fourcc
			}
		}
		var check func([]byte) error
		if private != nil || codec != "h264" && codec != "hevc" { // without its record the NAL layout is unknown
			check = frameChecker(codec, private)
		}
		if check == nil {
			r.note("no frame check for %s", fourcc)
		}
		out = append(out, check)
	}
	return out
}

// esdsCodec reads the object type from an MPEG-4 elementary stream descriptor.
func esdsCodec(b []byte) string {
	b = b[min(4, len(b)):]
	open := func(tag byte) bool {
		if len(b) < 2 || b[0] != tag {
			return false
		}
		b = b[1:]
		for i := 0; i < 4 && len(b) > 0; i++ {
			c := b[0]
			b = b[1:]
			if c&0x80 == 0 {
				break
			}
		}
		return true
	}
	if !open(3) || len(b) < 3 {
		return ""
	}
	flags := b[2]
	b = b[3:]
	skip := 0
	if flags&0x80 != 0 {
		skip += 2
	}
	if flags&0x40 != 0 && len(b) > skip {
		skip += 1 + int(b[skip])
	}
	if flags&0x20 != 0 {
		skip += 2
	}
	b = b[min(skip, len(b)):]
	if !open(4) || len(b) == 0 {
		return ""
	}
	switch t := b[0]; {
	case t == 0x20:
		return "mpeg4"
	case t >= 0x60 && t <= 0x65:
		return "mpeg2video"
	case t == 0x6a:
		return "mpeg1video"
	case t == 0x6c:
		return "mjpeg"
	}
	return ""
}
