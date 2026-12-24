package check

import (
	"context"
	"errors"
	"io"
	"os"
)

// checkAnnexB scans a raw H.264 or HEVC stream. It has no declared length, so truncation cannot be seen.
func checkAnnexB(ctx context.Context, f *os.File, r *Result) {
	buf := make([]byte, 1<<20)
	zeros, longest, nals, forbidden := 0, 0, 0, 0
	header, sps, first := false, false, true
	for {
		if ctx.Err() != nil {
			r.unknown("stopped")
			return
		}
		n, err := f.Read(buf)
		for _, c := range buf[:n] {
			switch {
			case header:
				header = false
				nals++
				if c&0x80 != 0 {
					forbidden++
				}
				if r.Codec == "h264" && c&0x1f == 7 || r.Codec == "hevc" && (c>>1)&0x3f == 33 {
					sps = true
				}
				zeros = 0
			case c == 0:
				zeros++
			case c == 1 && zeros >= 2:
				longest = max(longest, zeros)
				header, first, zeros = true, false, 0
			default:
				if first {
					r.bad("does not begin with a start code")
					return
				}
				longest = max(longest, zeros)
				zeros = 0
			}
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			r.unknown("read: %v", err)
			return
		}
	}
	if nals == 0 || !sps {
		r.bad("no parameter sets found")
	}
	if forbidden > 0 {
		r.bad("%d NAL headers have the forbidden bit set", forbidden)
	}
	if longest > 1<<16 {
		r.bad("a run of %d zero bytes", longest)
	}
	r.note("raw stream: a cut-off end cannot be detected")
}

// checkIVF walks the frame records of an IVF file.
func checkIVF(ctx context.Context, f *os.File, r *Result) {
	h := make([]byte, 32)
	if _, err := f.ReadAt(h, 0); err != nil {
		if errors.Is(err, io.EOF) {
			r.bad("header is cut off")
		} else {
			r.unknown("read: %v", err)
		}
		return
	}
	var check func([]byte) error
	if string(h[8:12]) == "AV01" {
		r.Codec, check = "av1", checkOBUs
	}
	declared := int64(le.Uint32(h[24:]))
	var frames, broken int64
	var buf []byte
	for off := int64(le.Uint16(h[6:])); off < r.Size; {
		if ctx.Err() != nil {
			r.unknown("stopped")
			return
		}
		var fh [12]byte
		if r.Size-off < 12 {
			r.bad("last frame header is cut off")
			break
		}
		if _, err := f.ReadAt(fh[:], off); err != nil {
			r.unknown("read: %v", err)
			return
		}
		n := int64(le.Uint32(fh[:]))
		if n > r.Size-off-12 || n > 64<<20 {
			r.bad("frame %d overruns the file", frames)
			break
		}
		if check != nil {
			if int64(cap(buf)) < n {
				buf = make([]byte, n)
			}
			if _, err := f.ReadAt(buf[:n], off+12); err != nil {
				r.unknown("read: %v", err)
				return
			}
			if check(buf[:n]) != nil {
				broken++
			}
		}
		frames++
		off += 12 + n
	}
	if broken > 0 {
		r.bad("%d of %d frames are broken", broken, frames)
	}
	if declared > 0 && declared-frames > max(10, declared/50) {
		r.bad("%d of %d declared frames are present", frames, declared)
	}
}
