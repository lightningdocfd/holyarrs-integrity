package check

import (
	"bytes"
	"errors"
	"fmt"
)

// nalLengthSize reads the NAL length field width from an avcC or hvcC record, 0 when absent.
func nalLengthSize(codec string, private []byte) int {
	switch {
	case codec == "h264" && len(private) >= 7 && private[0] == 1:
		return int(private[4]&3) + 1
	case codec == "hevc" && len(private) >= 23 && private[0] == 1:
		return int(private[21]&3) + 1
	}
	return 0
}

func allZero(b []byte) bool {
	for _, c := range b {
		if c != 0 {
			return false
		}
	}
	return true
}

// checkNALs verifies that length-prefixed NAL units fill the sample exactly and that slices have no holes.
func checkNALs(b []byte, width int, slice func(header byte) bool) error {
	picture, tail := false, 0 // whether a slice came by, and the zeros that end the last unit
	var gap error
	for p := 0; p < len(b); {
		zeros := len(b) - p - len(bytes.TrimLeft(b[p:], "\x00"))
		if zeros == len(b)-p {
			if len(b)-p <= 64 {
				return gap // padding
			}
			if picture && tail < minHole { // a hole would rarely start exactly where a unit ends
				return hintErr(fmt.Sprintf("%d zero bytes after the last unit", len(b)-p))
			}
			return fmt.Errorf("%d zero bytes where picture data should be", len(b)-p)
		}
		if zeros >= width { // empty units, passed in one step
			if zeros >= minHole && tail >= minHole {
				return holeErr(tail + zeros)
			}
			if zeros >= minHole {
				gap = hintErr(fmt.Sprintf("%d zero bytes between units", zeros))
			}
			p, tail = p+zeros/width*width, 0
			continue
		}
		if len(b)-p < width && picture {
			return hintErr("stray bytes after the last NAL unit")
		}
		if len(b)-p < width {
			return errors.New("stray bytes after the last NAL unit")
		}
		var size uint64 // wider than a 32-bit int, which a damaged length would overflow
		for _, c := range b[p : p+width] {
			size = size<<8 | uint64(c)
		}
		p += width
		if size > uint64(len(b)-p) {
			return fmt.Errorf("NAL unit of %d bytes overruns the frame", size)
		}
		n := int(size)
		if n > 0 && b[p]&0x80 != 0 {
			return errors.New("NAL header has the forbidden bit set")
		}
		tail = n - len(bytes.TrimRight(b[p:p+n], "\x00"))
		if n > 0 && slice(b[p]) {
			picture = true
			if err := sliceHole(b[p : p+n]); err != nil {
				return err
			}
		}
		p += n
	}
	return gap
}

// checkOBUs verifies that AV1 open bitstream units fill the temporal unit exactly.
func checkOBUs(b []byte) error {
	picture := false
	for p := 0; p < len(b); {
		h := b[p]
		if h == 0 && allZero(b[p:]) {
			if len(b)-p <= 64 {
				return nil // padding
			}
			if picture {
				return hintErr(fmt.Sprintf("%d zero bytes after the last unit", len(b)-p))
			}
			return fmt.Errorf("%d zero bytes where picture data should be", len(b)-p)
		}
		if h&0x80 != 0 {
			return errors.New("OBU header has the forbidden bit set")
		}
		if t := h >> 3 & 15; t == 3 || t == 4 || t == 6 { // frame header, tile group, frame
			picture = true
		}
		p++
		if h&0x04 != 0 {
			p++
		}
		if h&0x02 == 0 {
			return nil // the last OBU may omit its size and run to the end
		}
		var n uint64
		for i := 0; ; i++ {
			if p >= len(b) || i == 8 {
				return errors.New("OBU size is cut off")
			}
			c := b[p]
			p++
			n |= uint64(c&0x7f) << (7 * i)
			if c&0x80 == 0 {
				break
			}
		}
		if p > len(b) || n > uint64(len(b)-p) {
			return fmt.Errorf("OBU of %d bytes overruns the frame", n)
		}
		p += int(n)
	}
	return nil
}
