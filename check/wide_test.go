package check

import "testing"

// A NAL length above 2^31 must be reported, also where int is 32 bits.
func TestHugeNALLength(t *testing.T) {
	for _, n := range [][]byte{{0xff, 0xff, 0xff, 0xf0}, {0x80, 0, 0, 0}, {0xff, 0xff, 0xff, 0xff}} {
		if checkNALs(append(n, 0x65, 0x88), 4, h264Slice) == nil {
			t.Errorf("length %x accepted", n)
		}
	}
}
