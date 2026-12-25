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
	zeros, longest, nals, forbidden, holes, escapes := 0, 0, 0, 0, 0, 0
	header, sps, first, slice, escaped := false, false, true, false, false
	for {
		if ctx.Err() != nil {
			r.unknown("stopped")
			return
		}
		n, err := f.Read(buf)
		for _, c := range buf[:n] {
			if escaped && c > 3 && slice {
				escapes++
			}
			escaped = false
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
				slice, zeros = isSlice(r.Codec, c), 0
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
				if slice && zeros >= minHole {
					holes++
				} else if slice && (zeros > 2 || zeros == 2 && c == 2) {
					escapes++
				}
				escaped, zeros = zeros == 2 && c == 3, 0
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
		r.note("a run of %d zero bytes", longest)
	}
	if holes > 0 {
		r.bad("%d holes of zero bytes inside picture data", holes)
	}
	if escapes >= 3 {
		r.bad("%d byte sequences that are forbidden inside picture data", escapes)
	} else if escapes > 0 {
		r.note("%d byte sequences that are forbidden inside picture data", escapes)
	}
	if zeros > 1<<16 {
		r.note("the last %d bytes are zero", zeros)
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
	r.Codec = fourccCodec(string(h[8:12]))
	check := frameChecker(r.Codec, nil)
	var t tally
	declared := int64(le.Uint32(h[24:]))
	var frames, blank int64 // blank counts all-zero records since the last real frame
	var buf []byte
	for off := int64(le.Uint16(h[6:])); off < r.Size; {
		if ctx.Err() != nil {
			r.unknown("stopped")
			return
		}
		var fh [12]byte
		if r.Size-off < 12 {
			if blankAt(f, off, r.Size) {
				break // zero padding
			}
			r.bad("last frame header is cut off")
			break
		}
		if _, err := f.ReadAt(fh[:], off); err != nil {
			r.unknown("read: %v", err)
			return
		}
		n := int64(le.Uint32(fh[:]))
		if n > r.Size-off-12 {
			r.bad("frame %d overruns the file", frames)
			break
		}
		if check != nil && n <= 64<<20 {
			if int64(cap(buf)) < n {
				buf = make([]byte, n)
			}
			if _, err := f.ReadAt(buf[:n], off+12); err != nil {
				r.unknown("read: %v", err)
				return
			}
			t.frame(check, buf[:n])
		}
		frames++
		if blank++; !allZero(fh[:]) {
			blank = 0
		}
		off += 12 + n
	}
	t.report(r)
	if frames -= blank; frames == 0 {
		r.bad("no video frames")
	}
	if blank*12 > 1<<16 && frames < declared {
		r.bad("the last %d bytes are zero and frames are missing", blank*12)
	}
	if declared > 0 && declared != frames { // writers put a length in ticks, or nothing useful, in this field
		r.note("%d of %d declared frames are present", frames, declared)
	}
}
