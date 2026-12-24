package check

import (
	"context"
	"encoding/binary"
	"os"
	"sort"
)

var be = binary.BigEndian

// boxes splits a buffer into child boxes; ok is false when a size does not fit.
func boxes(b []byte) (map[string][][]byte, bool) {
	m := map[string][][]byte{}
	for len(b) >= 8 {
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

func checkMP4(ctx context.Context, f *os.File, r *Result) {
	var moov []byte
	var mdat []span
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
		name := string(h[4:8])
		trailing := moov != nil && len(mdat) > 0 && name != "mdat" && name != "moov"
		if trailing && (n < hl || n > r.Size-off) {
			r.note("%d unrecognised bytes at the end", r.Size-off)
			break
		}
		if n < hl {
			r.bad("broken box header at byte %d", off)
			break
		}
		if n > r.Size-off {
			r.bad("%q box needs %d bytes past the end of the file (cut short)", name, n-(r.Size-off))
			n = r.Size - off
		}
		switch name {
		case "moov":
			if n > 64<<20 {
				r.unknown("index is too large to load")
				return
			}
			moov = make([]byte, n-hl)
			if _, err := f.ReadAt(moov, off+hl); err != nil {
				r.unknown("read: %v", err)
				return
			}
		case "mdat":
			mdat = append(mdat, span{off + hl, off + n})
		case "moof":
			r.unknown("fragmented MP4 is not supported")
			return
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
	videos := 0
	for _, trak := range top["trak"] {
		hdlr := child(trak, "mdia", "hdlr")
		if len(hdlr) >= 12 && string(hdlr[8:12]) == "vide" {
			videos++
		}
		checkTrack(ctx, f, r, trak, mdat, len(hdlr) >= 12 && string(hdlr[8:12]) == "vide")
	}
	if videos == 0 {
		r.bad("no video track")
	}
}

func checkTrack(ctx context.Context, f *os.File, r *Result, trak []byte, mdat []span, isVideo bool) {
	stbl := child(trak, "mdia", "minf", "stbl")
	stsz := child(stbl, "stsz")
	stsc := child(stbl, "stsc")
	offs, width := child(stbl, "stco"), 4
	if offs == nil {
		offs, width = child(stbl, "co64"), 8
	}
	if stsz == nil || stsc == nil || offs == nil || len(stsz) < 12 {
		if isVideo {
			r.unknown("video sample tables are missing or in an unsupported form")
		}
		return
	}
	fixed := int64(be.Uint32(stsz[4:]))
	count := int(be.Uint32(stsz[8:]))
	if count < 0 || count > 1<<26 || (fixed == 0 && count > (len(stsz)-12)/4) {
		r.bad("damaged sample size table")
		return
	}
	nChunks, chunks, ok1 := table(offs, 4, width)
	nRuns, runs, ok2 := table(stsc, 4, 12)
	if !ok1 || !ok2 || nRuns == 0 {
		r.bad("damaged chunk tables")
		return
	}

	var check func([]byte) error
	if isVideo {
		check = mp4FrameChecker(r, child(stbl, "stsd"))
	}

	sample, outside, broken := 0, 0, 0
	var buf []byte
	var firstErr error
	for c := 0; c < nChunks && sample < count; c++ {
		if ctx.Err() != nil {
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
			r.bad("damaged chunk run table")
			return
		}
		per := int(be.Uint32(runs[run*12+4:]))
		for i := 0; i < per && sample < count; i++ {
			size := fixed
			if fixed == 0 {
				size = int64(be.Uint32(stsz[12+sample*4:]))
			}
			sample++
			inside := false
			for _, m := range mdat {
				if off >= m.from && off <= m.to && size <= m.to-off {
					inside = true
					break
				}
			}
			switch {
			case !inside:
				outside++
			case check != nil:
				if size > 64<<20 {
					broken++
				} else {
					if int64(cap(buf)) < size {
						buf = make([]byte, size)
					}
					if _, err := f.ReadAt(buf[:size], off); err != nil {
						r.unknown("read: %v", err)
						return
					}
					if err := check(buf[:size]); err != nil {
						broken++
						if firstErr == nil {
							firstErr = err
						}
					}
				}
			}
			off += size
		}
	}
	if outside > 0 {
		r.bad("%d of %d samples point outside the media data", outside, count)
	}
	if sample < count {
		r.bad("chunk tables cover %d of %d samples", sample, count)
	}
	if broken > 0 {
		r.bad("%d of %d video frames are broken: %v", broken, count, firstErr)
	}
}

func mp4FrameChecker(r *Result, stsd []byte) func([]byte) error {
	if len(stsd) < 16 {
		return nil
	}
	entry := stsd[8:]
	n := int(be.Uint32(entry))
	if n < 86 || n > len(entry) {
		r.note("no frame check for this video sample entry")
		return nil
	}
	fourcc, kids := string(entry[4:8]), entry[86:n]
	var codec, conf string
	switch fourcc {
	case "avc1", "avc3":
		codec, conf = "h264", "avcC"
	case "hvc1", "hev1", "dvh1", "dvhe":
		codec, conf = "hevc", "hvcC"
	case "av01":
		codec, conf = "av1", "av1C"
	default:
		r.Codec = fourcc
		r.note("no frame check for %s", fourcc)
		return nil
	}
	r.Codec = codec
	return frameChecker(codec, child(kids, conf))
}
