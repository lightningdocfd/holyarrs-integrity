package check

import (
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

// checkNALs verifies that length-prefixed NAL units fill the sample exactly.
func checkNALs(b []byte, width int) error {
	for p := 0; p < len(b); {
		if allZero(b[p:]) {
			if len(b)-p <= 64 {
				return nil // padding
			}
			return fmt.Errorf("%d zero bytes where picture data should be", len(b)-p)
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
		p += n
	}
	return nil
}

// checkOBUs verifies that AV1 open bitstream units fill the temporal unit exactly.
func checkOBUs(b []byte) error {
	for p := 0; p < len(b); {
		h := b[p]
		if h&0x80 != 0 {
			return errors.New("OBU header has the forbidden bit set")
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

// frameChecker returns the per-frame structure test for a codec, or nil when there is none.
func frameChecker(codec string, private []byte) func([]byte) error {
	if codec == "av1" {
		return checkOBUs
	}
	w := nalLengthSize(codec, private)
	if w == 0 {
		return nil
	}
	return func(b []byte) error { return checkNALs(b, w) }
}
