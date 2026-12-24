package check

import (
	"bytes"
	"context"
	"encoding/binary"
	"os"
	"strings"
)

var le = binary.LittleEndian

type aviState struct {
	ctx                    context.Context
	f                      *os.File
	r                      *Result
	video                  int
	handler                string
	declared, frames, junk int64
	stream                 int
	stop                   bool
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
		end := off + 8 + n
		if missing := end - r.Size; missing > 0 {
			// A slightly wrong size field alone is a muxer quirk; chunk and frame checks catch real loss.
			if missing > 1<<16 {
				r.bad("%d bytes are missing from the end (cut short)", missing)
			} else {
				r.note("size field is %d bytes too large", missing)
			}
			end = r.Size
		}
		s.walk(off+12, end, 0)
		off += 8 + n + n&1
	}
	switch {
	case s.r.Status == Unknown:
	case s.video < 0:
		r.bad("no video stream")
	case s.frames == 0:
		r.bad("no video frames")
	default:
		if s.declared > 0 && s.declared-s.frames > max(250, s.declared/50) {
			r.bad("%d of %d declared video frames are present", s.frames, s.declared)
		}
		if s.junk > max(3, s.frames/200) {
			r.bad("%d of %d video frames do not start like %s data", s.junk, s.frames, r.Codec)
		}
	}
}

func fourccOK(b []byte) bool {
	for _, c := range b {
		if c < 0x20 || c > 0x7e {
			return false
		}
	}
	return true
}

func (s *aviState) walk(off, end int64, depth int) {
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
			s.r.bad("unreadable chunk at byte %d", off)
			s.stop = true
			return
		}
		if n > end-off-8 {
			s.r.bad("%q chunk at byte %d overruns its container", id, off)
			if id != "LIST" {
				s.stop = true
				return
			}
			n = end - off - 8 // still count what a cut-off list holds
		}
		switch {
		case id == "LIST" && n >= 4 && depth < 4:
			s.walk(off+12, off+8+n, depth+1)
		case id == "strh" && n >= 48:
			b := make([]byte, 48)
			if _, err := s.f.ReadAt(b, off+8); err != nil {
				s.r.unknown("read: %v", err)
				s.stop = true
				return
			}
			if string(b[:4]) == "vids" && s.video < 0 {
				s.video = s.stream
				s.handler = strings.ToUpper(string(b[4:8]))
				s.declared = int64(le.Uint32(b[32:]))
			}
			s.stream++
		case id == "strf" && n >= 20 && s.video == s.stream-1 && s.r.Codec == "":
			b := make([]byte, 20)
			if _, err := s.f.ReadAt(b, off+8); err == nil {
				s.r.Codec = strings.ToUpper(string(b[16:20]))
			}
		case len(id) == 4 && (id[2:] == "dc" || id[2:] == "db") && s.video >= 0 && id[:2] == string([]byte{'0' + byte(s.video/10), '0' + byte(s.video%10)}):
			s.frames++
			if n > 4 && s.startCodes() {
				b := make([]byte, 4)
				if _, err := s.f.ReadAt(b, off+8); err == nil && !bytes.HasPrefix(b, []byte{0, 0, 1}) && !bytes.HasPrefix(b, []byte{0, 0, 0, 1}) {
					s.junk++
				}
			}
		}
		off += 8 + n + n&1
	}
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

// startCodes reports whether this codec's frames begin with a start code.
func (s *aviState) startCodes() bool {
	switch s.r.Codec {
	case "XVID", "DIVX", "DX50", "FMP4", "MP4V", "H264", "X264":
		return true
	}
	return false
}
