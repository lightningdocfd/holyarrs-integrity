package check

import (
	"bytes"
	"errors"
	"fmt"
	"strings"

	"github.com/gravity-zero/mkvgo/mkv"
)

// minHole is the shortest zero run called a hole where the bitstream syntax forbids long zero runs.
const minHole = 64

// oddErr is a frame that does not look like its codec; need is how many such frames make a file bad.
type oddErr struct {
	msg  string
	need int
}

func (e oddErr) Error() string { return e.msg }

// hintErr is something suspicious that the codec does not forbid.
type hintErr string

func (e hintErr) Error() string { return string(e) }

// tally collects the frame results of one video track.
type tally struct {
	frames, broken, odd, hints, need int
	tiny                             int // empty and placeholder frames, which show no layout
	err, oddErr, hint                error
}

// frame checks one frame and counts the result.
func (t *tally) frame(check func([]byte) error, b []byte) { t.count(check(b), len(b)) }

// count adds the result of a frame of size bytes.
func (t *tally) count(err error, size int) {
	if size <= 16 {
		t.tiny++
	}
	t.add(err)
}

func (t *tally) add(err error) {
	t.frames++
	var odd oddErr
	var hint hintErr
	switch {
	case err == nil:
	case errors.As(err, &odd):
		if t.odd == 0 {
			t.oddErr, t.need = err, odd.need
		}
		t.odd++
		t.need = min(t.need, odd.need)
	case errors.As(err, &hint):
		t.hints++
		t.hint = err
	default:
		if t.broken == 0 {
			t.err = err
		}
		t.broken++
	}
}

// reportBroken reports only what holds for part of a track: a broken frame stays broken whatever follows.
func (t *tally) reportBroken(r *Result) {
	if t.broken > 0 {
		r.bad("%d of %d video frames are broken: %v", t.broken, t.frames, t.err)
	}
}

func (t *tally) report(r *Result) {
	t.reportBroken(r)
	switch {
	case t.odd == 0:
	case t.odd*2 > t.frames-t.tiny: // most frames differ, so the codec label or layout is unusual rather than damaged
		r.note("frame layout not recognised, frames not judged: %v", t.oddErr)
	case t.odd >= t.need:
		r.bad("%d of %d video frames do not look like the rest: %v", t.odd, t.frames, t.oddErr)
	default:
		r.note("%d of %d video frames look odd: %v", t.odd, t.frames, t.oddErr)
	}
	if t.hints > 0 {
		r.note("%d of %d video frames may be damaged: %v", t.hints, t.frames, t.hint)
	}
}

// zeroRun finds the first run of at least n zero bytes that keep accepts.
func zeroRun(b []byte, n int, keep func(from, to int) bool) int {
	for p := n - 1; p < len(b); {
		if b[p] != 0 {
			p += n
			continue
		}
		from, to := p, p
		for from > 0 && b[from-1] == 0 {
			from--
		}
		for to < len(b) && b[to] == 0 {
			to++
		}
		if to-from >= n && keep(from, to) {
			return to - from
		}
		p = to + n
	}
	return 0
}

func holeErr(n int) error { return fmt.Errorf("%d zero bytes inside picture data", n) }

// isSlice reports whether a NAL header byte opens coded picture data.
func isSlice(codec string, h byte) bool {
	if codec == "hevc" {
		return h>>1&0x3f < 32
	}
	return h&0x1f >= 1 && h&0x1f <= 5
}

// sliceHole finds a zero run in a slice NAL; trailing zeros and zeros before a start code are legal.
func sliceHole(nal []byte) error {
	if n := zeroRun(nal, minHole, func(_, to int) bool { return to < len(nal) && nal[to] != 1 }); n > 0 {
		return holeErr(n)
	}
	return nil
}

// startCodes checks frames of codecs whose picture data can never hold a long zero run except before a start code.
func startCodes(picture func(code byte) bool, bareAllowed bool) func([]byte) error {
	return func(b []byte) error {
		if len(b) <= 16 {
			return nil // drop frames and placeholders
		}
		lead := len(b) - len(bytes.TrimLeft(b, "\x00"))
		if lead == len(b) { // short enough to be a placeholder
			return oddErr{fmt.Sprintf("%d zero bytes where picture data should be", lead), 3}
		}
		if !bareAllowed && (lead < 2 || b[lead] != 1 && !(lead == 2 && b[2]&0xfc == 0x80)) { // the last form is an H.263 header
			if lead >= minHole {
				return holeErr(lead)
			}
			return oddErr{"no start code at the start of the frame", 3}
		}
		n := zeroRun(b, minHole, func(from, to int) bool {
			if to == len(b) || b[to] == 1 {
				return false
			}
			i := bytes.LastIndex(b[:from], []byte{0, 0, 1})
			return i < 0 || i+3 == from || picture(b[i+3]) // user data and headers may hold anything
		})
		if n > 0 {
			return holeErr(n)
		}
		return nil
	}
}

func checkVP8(b []byte) error {
	if len(b) < 3 {
		return nil // dropped frame
	}
	first, head := int(b[0])|int(b[1])<<8|int(b[2])<<16, 3
	if b[0]&1 == 0 {
		if head = 10; len(b) < head || !bytes.Equal(b[3:6], []byte{0x9d, 0x01, 0x2a}) {
			return oddErr{"VP8 key frame without its sync code", 3}
		}
	}
	if first>>5 > len(b)-head {
		return oddErr{"VP8 partition overruns the frame", 3}
	}
	return nil
}

func checkVP9(b []byte) error {
	for _, f := range vp9Frames(b) {
		if len(f) == 0 {
			continue
		}
		if f[0]>>6 != 2 {
			return oddErr{"VP9 frame marker is missing", 3}
		}
		// Profile 3 shifts the header by a bit and is left alone.
		if f[0]&0x30 != 0x30 && f[0]&0x0c == 0 && (len(f) < 4 || !bytes.Equal(f[1:4], []byte{0x49, 0x83, 0x42})) {
			return oddErr{"VP9 key frame without its sync code", 3}
		}
	}
	return nil
}

// vp9Frames splits a superframe; anything without a consistent index is one frame.
func vp9Frames(b []byte) [][]byte {
	if len(b) == 0 {
		return nil
	}
	whole, last := [][]byte{b}, b[len(b)-1]
	count, width := int(last&7)+1, int(last>>3&3)+1
	idx := len(b) - 2 - count*width
	if last>>5 != 6 || idx < 0 || b[idx] != last {
		return whole
	}
	var out [][]byte
	p := 0
	for i := range count {
		n := 0
		for j := width - 1; j >= 0; j-- {
			n = n<<8 | int(b[idx+1+i*width+j])
		}
		if n < 0 || n > idx-p {
			return whole
		}
		out = append(out, b[p:p+n])
		p += n
	}
	if p != idx {
		return whole
	}
	return out
}

// checkProRes walks the picture headers and slice tables; Matroska strips the 8-byte frame atom.
func checkProRes(b []byte) error {
	odd := func(s string) error { return oddErr{"ProRes " + s, 1} }
	if len(b) >= 8 && string(b[4:8]) == "icpf" {
		n := uint64(be.Uint32(b))
		if n < 8 || n > uint64(len(b)) {
			return odd("frame overruns its sample")
		}
		b = b[8:n]
	}
	if len(b) < 20 || int(be.Uint16(b)) < 20 || int(be.Uint16(b)) > len(b) {
		return odd("frame header is broken")
	}
	mbw, h := (int(be.Uint16(b[8:]))+15)/16, int(be.Uint16(b[10:]))
	pictures, mbh := 1, (h+15)/16
	if b[12]>>2&3 != 0 {
		pictures, mbh = 2, (h+31)/32
	}
	b = b[be.Uint16(b):]
	for range pictures {
		if len(b) < 8 {
			return odd("picture is missing")
		}
		head, size := int(b[0]>>3), uint64(be.Uint32(b[1:]))
		if head < 8 || size > uint64(len(b)) {
			return odd("picture header is broken")
		}
		pic := b[:size]
		b = b[size:]
		perSlice := 1 << (pic0(pic, 7) >> 4 & 3)
		perRow := mbw / perSlice
		for rest := mbw % perSlice; rest > 0; rest &= rest - 1 {
			perRow++
		}
		slices := perRow * mbh
		data := head + slices*2
		if data > len(pic) {
			return odd("slice table is broken")
		}
		for i := range slices {
			n := int(be.Uint16(pic[head+i*2:]))
			if n < 6 || n > len(pic)-data {
				return odd("slice table is broken")
			}
			s := pic[data : data+n]
			if hs := int(s[0] >> 3); hs < 6 || s[1] == 0 || s[1] > 224 || hs+int(be.Uint16(s[2:]))+int(be.Uint16(s[4:])) > n {
				return odd("slice header is broken")
			}
			data += n
		}
	}
	return nil
}

// pic0 reads a byte, 0 when the slice is too short.
func pic0(b []byte, i int) byte {
	if i < len(b) {
		return b[i]
	}
	return 0
}

// checkDV verifies the section type of each 80-byte DIF block; audio blocks are skipped.
func checkDV(b []byte) error {
	if len(b) < 12000 {
		return nil
	}
	for i := 0; (i+1)*80 <= len(b); i++ {
		n, want := i%150, byte(4)
		switch {
		case n == 0:
			want = 0
		case n < 3:
			want = 1
		case n < 6:
			want = 2
		case (n-6)%16 == 0:
			continue
		}
		if b[i*80]>>5 != want {
			return oddErr{"DV block has the wrong type", 3}
		}
	}
	return nil
}

func checkDNxHD(b []byte) error {
	if len(b) < 640 || b[0] != 0 || b[1] != 0 || be.Uint16(b[2:]) < 0x280 || be.Uint16(b[2:]) > 0x2170 || b[4] < 1 || b[4] > 3 {
		return oddErr{"DNxHD frame header is missing", 3}
	}
	return nil
}

// notBlank rejects all-zero frames, which no codec it is used for can produce; empty frames are legal repeats.
func notBlank(next func([]byte) error) func([]byte) error {
	return func(b []byte) error {
		if len(b) > minHole && allZero(b) {
			return fmt.Errorf("%d zero bytes where picture data should be", len(b))
		}
		if next == nil || len(b) == 0 {
			return nil
		}
		return next(b)
	}
}

// hintZeros mentions long zero runs in arithmetic-coded data, which are improbable but legal.
func hintZeros(next func([]byte) error) func([]byte) error {
	return func(b []byte) error {
		if err := next(b); err != nil {
			return err
		}
		if n := zeroRun(b, 1024, func(_, to int) bool { return to < len(b) }); n > 0 {
			return hintErr(holeErr(n).Error())
		}
		return nil
	}
}

// frameChecker returns the per-frame structure test for a codec, or nil when there is none.
func frameChecker(codec string, private []byte) func([]byte) error {
	switch codec {
	case "h264", "hevc":
		slice := func(h byte) bool { return isSlice(codec, h) }
		starts := startCodes(slice, false)
		if w := nalLengthSize(codec, private); w > 0 {
			return func(b []byte) error {
				err := checkNALs(b, w, slice)
				if err != nil && bytes.HasPrefix(b, []byte{0, 0, 0, 1}) && starts(b) == nil {
					return nil // some muxers keep start codes, and players cope
				}
				return err
			}
		}
		return notBlank(func(b []byte) error {
			err := starts(b)
			if err == nil {
				return nil
			}
			var hint hintErr // lengths of 256 to 511 read like start codes, so both layouts are tried
			if other := checkNALs(b, 4, slice); other == nil || errors.As(other, &hint) {
				return other
			}
			return err
		})
	case "av1":
		return hintZeros(checkOBUs)
	case "vp8":
		return notBlank(hintZeros(checkVP8))
	case "vp9":
		return notBlank(hintZeros(checkVP9))
	case "mpeg1video", "mpeg2video":
		return notBlank(startCodes(func(c byte) bool { return c <= 0xaf }, false))
	case "mpeg4", "h263":
		return notBlank(startCodes(func(c byte) bool { return c == 0xb6 }, false))
	case "vc1": // frames copied from ASF have no start code
		return notBlank(startCodes(func(c byte) bool { return c >= 0x0b && c <= 0x0d }, true))
	case "msmpeg4v2", "msmpeg4v3", "wmv1", "wmv2", "wmv3":
		return notBlank(nil)
	case "mjpeg":
		return notBlank(checkJPEG)
	case "prores":
		return notBlank(checkProRes)
	case "dvvideo":
		return notBlank(checkDV)
	case "dnxhd":
		return notBlank(checkDNxHD)
	}
	return nil
}

// fourccCodec names the codec behind an AVI, VFW or QuickTime code, or returns the code itself.
func fourccCodec(code string) string {
	switch up := strings.ToUpper(code); up {
	case "DVSD", "DV25", "DV50", "DVC ", "DVCP", "DVCS", "DVPP", "DV5N", "DV5P", "DVH2", "DVH3", "DVH5", "DVH6", "DVHP", "DVHQ":
		return "dvvideo"
	case "JPEG", "MJPA", "MJPG":
		return "mjpeg"
	case "APCH", "APCN", "APCS", "APCO", "AP4H", "AP4X":
		return "prores"
	case "AVDN", "AVDH":
		return "dnxhd"
	case "MP2V", "M2V1", "MPG2":
		return "mpeg2video"
	case "MP1V", "M1V ", "MPG1":
		return "mpeg1video"
	case "HEVC", "H265", "X265":
		return "hevc"
	case "WMV3":
		return "wmv3"
	case "VP08":
		return "vp8"
	case "VP09":
		return "vp9"
	default:
		if strings.HasPrefix(up, "HDV") || strings.HasPrefix(up, "XDV") || strings.HasPrefix(up, "MX5") || strings.HasPrefix(up, "MX4") || strings.HasPrefix(up, "MX3") {
			return "mpeg2video"
		}
		name := mkv.Track{Codec: "vfw", CodecPrivate: append(make([]byte, 16), code...)}.FFprobeCodecName()
		if strings.HasPrefix(name, "V_") {
			return code
		}
		return name
	}
}
