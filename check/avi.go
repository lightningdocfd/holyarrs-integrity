package check

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"os"
	"regexp"
)

var le = binary.LittleEndian

type aviState struct {
	ctx              context.Context
	f                *os.File
	r                *Result
	video            int
	declared, frames int64
	counted          int64 // where the last counted frame ends
	stream           int
	stop             bool
	unfinished       bool // the writer never filled in the sizes
	movi             bool // the media list has been read
	missing          int64
	late             string // damage after the media list, harmless when every frame is there
	check            func([]byte) error
	tally            tally
	buf              []byte
}

func checkAVI(ctx context.Context, f *os.File, r *Result) {
	s := &aviState{ctx: ctx, f: f, r: r, video: -1}
	for off := int64(0); off+12 <= r.Size && !s.stop; {
		var h [12]byte
		if _, err := f.ReadAt(h[:], off); err != nil {
			r.unknown("read: %v", err)
			return
		}
		if string(h[:4]) != "RIFF" {
			r.note("%d bytes after the last RIFF segment", r.Size-off)
			break
		}
		n := int64(le.Uint32(h[4:]))
		if unsized(n) {
			s.unfinished = true
			r.note("sizes were never filled in: a cut between frames cannot be detected")
			n = r.Size - off - 8
		}
		end := off + 8 + n
		if missing := end - r.Size; missing > 0 {
			// A slightly wrong size field alone is a muxer quirk; chunk and frame checks catch real loss.
			if missing > 1<<16 {
				s.missing = missing
			} else {
				r.note("size field is %d bytes too large", missing)
			}
			end = r.Size
			s.walk(off+12, end, 0, false)
			break
		}
		s.walk(off+12, end, 0, true)
		off += 8 + n + n&1
	}
	whole := s.declared > 0 && s.frames >= s.declared
	if s.missing > 0 && whole && r.Status == OK {
		r.note("size field is %d bytes too large, but every frame is present", s.missing)
	} else if s.missing > 0 {
		r.bad("%d bytes are missing from the end (cut short)", s.missing)
	}
	if s.late != "" && whole {
		r.note("%s, after the last frame", s.late)
	} else if s.late != "" {
		r.bad("%s", s.late)
	}
	// Damage can stop the reading with frames still ahead, and then what was counted says nothing.
	// Asked only of a file already found bad, so the verdict never rests on the answer.
	more := r.Status == Bad && s.video >= 0 && (s.frames == 0 || s.declared-s.frames > max(250, s.declared/50)) && s.framesAfter(s.counted)
	switch {
	case s.r.Status == Unknown:
	case s.video < 0:
		if s.stream > 0 {
			r.unknown("no video stream, so not judged")
		} else {
			r.bad("no streams")
		}
	case s.frames == 0 && !more:
		r.bad("no video frames")
	default:
		if s.declared > 0 && !s.unfinished && !more && s.declared-s.frames > max(250, s.declared/50) {
			r.bad("%d of %d declared video frames are present", s.frames, s.declared)
		}
		s.tally.report(r)
	}
}

// framesAfter looks for a video frame, with another chunk following it, anywhere from off on.
func (s *aviState) framesAfter(off int64) bool {
	id := []byte{'0' + byte(s.video/10), '0' + byte(s.video%10), 'd'}
	buf := make([]byte, 1<<20)
	for ; off < s.r.Size && s.ctx.Err() == nil; off += int64(len(buf) - 3) {
		n, _ := s.f.ReadAt(buf, off)
		for i := 0; ; i++ {
			j := bytes.Index(buf[i:n], id)
			if j < 0 || i+j+4 > n {
				break
			}
			if i += j; (buf[i+3] == 'c' || buf[i+3] == 'b') && s.chunkFollows(off+int64(i)) {
				return true
			}
		}
		if n < len(buf) {
			break
		}
	}
	return false
}

// chunkFollows tells a real frame from the same four letters in an index or in picture data.
func (s *aviState) chunkFollows(off int64) bool {
	var h [8]byte
	if _, err := s.f.ReadAt(h[:], off); err != nil {
		return false
	}
	n := int64(le.Uint32(h[4:]))
	next := off + 8 + n
	var b [5]byte
	got, _ := s.f.ReadAt(b[:], next)
	return n > 0 && got >= 4 && (chunkID.Match(b[:4]) || n&1 == 1 && got == 5 && chunkID.Match(b[1:]))
}

// unsized reports a size left blank by a writer that streamed or was stopped.
func unsized(n int64) bool { return n == 0 || n == 1<<32-1 }

func fourccOK(b []byte) bool {
	for _, c := range b {
		if c < 0x20 || c > 0x7e {
			return false
		}
	}
	return true
}

// problem records damage at a chunk: outside the media list of a complete file it may not matter.
func (s *aviState) problem(depth int, complete bool, format string, a ...any) {
	if depth == 0 && complete && s.movi {
		s.late = fmt.Sprintf(format, a...)
		return
	}
	s.r.bad(format, a...)
}

// walk reads the chunks in a list; complete tells whether the file holds all of the enclosing RIFF segment.
func (s *aviState) walk(off, end int64, depth int, complete bool) {
	for off+8 <= end && !s.stop {
		if s.ctx.Err() != nil {
			s.r.unknown("stopped")
			s.stop = true
			return
		}
		var h [12]byte
		if _, err := s.f.ReadAt(h[:min(12, end-off)], off); err != nil {
			s.r.unknown("read: %v", err)
			s.stop = true
			return
		}
		id, n := string(h[:4]), int64(le.Uint32(h[4:]))
		if !fourccOK(h[:4]) {
			if s.zeroUntil(off, end) {
				return
			}
			s.problem(depth, complete, "unreadable chunk at byte %d", off)
			s.stop = true
			return
		}
		if s.unfinished && id == "LIST" && unsized(n) {
			n = end - off - 8
		}
		if n > end-off-8 {
			s.problem(depth, complete && id != "LIST", "%q chunk at byte %d overruns its container", id, off)
			if id != "LIST" {
				s.stop = true
				return
			}
			n = end - off - 8 // still count what a cut-off list holds
		}
		switch {
		case id == "LIST" && n >= 4 && depth < 4:
			switch kind := string(h[8:12]); kind {
			case "movi", "rec ":
				s.movi = true
				s.walk(off+12, off+8+n, depth+1, complete)
			case "hdrl", "strl":
				s.header(off+12, off+8+n, depth+1)
			}
		case id == "strh" && n >= 48:
			b := make([]byte, 48)
			if _, err := s.f.ReadAt(b, off+8); err != nil {
				s.r.unknown("read: %v", err)
				s.stop = true
				return
			}
			if kind := string(b[:4]); (kind == "vids" || kind == "iavs") && s.video < 0 { // iavs is DV with its sound interleaved
				s.video = s.stream
				if kind == "iavs" {
					s.r.Codec, s.check = "dvvideo", frameChecker("dvvideo", nil)
				}
				s.declared = int64(le.Uint32(b[32:]))
			}
			s.stream++
		case id == "strf" && n >= 20 && s.video == s.stream-1 && s.r.Codec == "":
			b := make([]byte, 20)
			if _, err := s.f.ReadAt(b, off+8); err == nil {
				s.r.Codec = fourccCodec(string(b[16:20]))
				if s.check = frameChecker(s.r.Codec, nil); s.check == nil {
					s.r.note("no frame check for %q", s.r.Codec)
				}
			}
		case len(id) == 4 && id[2:] != "wb" && id[2:] != "tx" && id[2:] != "pc" && s.video >= 0 && id[:2] == string([]byte{'0' + byte(s.video/10), '0' + byte(s.video%10)}):
			s.frames++
			s.counted = off + 8 + n
			if s.check == nil || n > 64<<20 {
				break
			}
			if int64(cap(s.buf)) < n {
				s.buf = make([]byte, n)
			}
			if _, err := s.f.ReadAt(s.buf[:n], off+8); err != nil {
				s.r.unknown("read: %v", err)
				s.stop = true
				return
			}
			s.tally.frame(s.check, s.buf[:n])
		}
		off += 8 + n
		if n&1 == 1 && !s.unpadded(off, end) {
			off++
		}
	}
}

// header reads a header list; its names and notes are often badly padded, so what cannot be read is only noted.
func (s *aviState) header(off, end int64, depth int) {
	outer := s.r
	s.r = &Result{Status: OK, Codec: outer.Codec}
	s.walk(off, end, depth, true)
	inner := s.r
	s.r, s.stop = outer, inner.Status == Unknown
	s.r.Codec = inner.Codec
	for _, n := range append(inner.Notes, inner.Reasons...) {
		s.r.note("%s", n)
	}
	if inner.Status == Unknown {
		s.r.unknown("header not read")
	}
}

var chunkID = regexp.MustCompile(`^(?:[0-9]{2}[0-9A-Za-z_]{2}|ix[0-9]{2}|LIST|JUNK|idx1)$`)

// unpadded reports whether a chunk starts right after one of odd length, where some writers leave out the pad byte.
func (s *aviState) unpadded(off, end int64) bool {
	var b [5]byte
	if off+5 > end {
		return false
	}
	if _, err := s.f.ReadAt(b[:], off); err != nil {
		return false
	}
	return chunkID.Match(b[:4]) && !chunkID.Match(b[1:])
}

// zeroUntil reports whether only zero padding remains before end.
func (s *aviState) zeroUntil(off, end int64) bool {
	if end-off > 1<<16 {
		return false
	}
	b := make([]byte, end-off)
	_, err := s.f.ReadAt(b, off)
	return err == nil && allZero(b)
}
