package check

import (
	"bytes"
	"strings"
	"testing"
	"time"
)

var (
	vp8Good = []byte{0x11, 0, 0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17}
	vp8Odd  = append([]byte{0xf1, 0xff, 0xff}, make([]byte, 17)...) // its partition overruns the frame
	empties = el(0xA3, []byte{0x81, 0, 0, 0x84, 0xff})              // 256 empty frames in one fixed-size lace

	// an H.264 track with four-byte NAL lengths
	avcC     = el(0x63A2, []byte{1, 0x64, 0, 0x1f, 0xff, 0xe0, 0})
	avcTrack = el(0xAE, u(0xD7, 1), u(0x73C5, 1), u(0x83, 1), el(0x86, []byte("V_MPEG4/ISO/AVC")), avcC)
)

func videoMKV(codec string, blocks ...[]byte) []byte {
	return cat(el(0x1A45DFA3, el(0x4282, []byte("matroska"))), el(0x18538067,
		el(0x1654AE6B, el(0xAE, u(0xD7, 1), u(0x73C5, 1), u(0x83, 1), el(0x86, []byte(codec)))),
		el(0x1F43B675, u(0xE7, 0), cat(blocks...))))
}

func frameBlocks(n int, frame []byte) []byte {
	return bytes.Repeat(el(0xA3, cat([]byte{0x81, 0, 0, 0x80}, frame)), n)
}

func lowerMaxEmpty(t *testing.T, n int64) {
	old := maxEmpty
	maxEmpty = n
	t.Cleanup(func() { maxEmpty = old })
}

// A broken frame behind a flood of empty ones must still be found.
func TestMKVBrokenFrameAfterManyEmpties(t *testing.T) {
	// An H.264 frame whose NAL length overruns it, after just over 1,048,576 empty frames.
	broken := frameBlocks(1, []byte{0, 0, 1, 0, 0x65, 1, 2, 3})
	data := cat(el(0x1A45DFA3, el(0x4282, []byte("matroska"))), el(0x18538067,
		el(0x1654AE6B, avcTrack), el(0x1F43B675, u(0xE7, 0), bytes.Repeat(empties, 1<<12+1), broken)))
	if got := mkvReasons(t, data); !strings.HasPrefix(got, string(Bad)) || !strings.Contains(got, "video frames are broken") {
		t.Errorf("broken frame after the empty frames: %s", got)
	}
}

// Frames past the empty ones count towards the "odd frames" majority.
func TestMKVOddFramesAroundManyEmpties(t *testing.T) {
	data := videoMKV("V_VP8", frameBlocks(5, vp8Good), frameBlocks(3, vp8Odd),
		bytes.Repeat(empties, 1<<12+1), frameBlocks(100, vp8Odd))
	if got := mkvReasons(t, data); !strings.HasPrefix(got, string(OK)) {
		t.Errorf("odd majority: %s", got)
	}
}

// A walk that gives up has not seen enough to judge odd frames.
func TestMKVEarlyExitReportsOnlyBrokenFrames(t *testing.T) {
	start := cat(frameBlocks(5, vp8Good), frameBlocks(3, vp8Odd))

	t.Run("too many empty frames", func(t *testing.T) {
		lowerMaxEmpty(t, 256)
		got := mkvReasons(t, videoMKV("V_VP8", start, bytes.Repeat(empties, 2), frameBlocks(100, vp8Odd)))
		if !strings.HasPrefix(got, string(Bad)) || !strings.Contains(got, "empty frames") || strings.Contains(got, "look like") {
			t.Errorf("%s", got)
		}
	})

	t.Run("read error", func(t *testing.T) {
		var strays []byte // blocks of more unknown tracks than the walk allows
		for i := range maxTracks + 1 {
			n := 2 + i
			strays = append(strays, el(0xA3, []byte{0x40 | byte(n>>8), byte(n), 0, 0, 0x80, 1})...)
		}
		// Enough of them that the reader's read-ahead has to fetch again.
		strays = append(strays, bytes.Repeat(el(0xA3, []byte{0x82, 0, 0, 0x80, 1}), 1<<18)...)
		got := mkvReasons(t, videoMKV("V_VP8", start, strays))
		if !strings.HasPrefix(got, string(Unknown)) || strings.Contains(got, "look") {
			t.Errorf("%s", got)
		}
	})
}

// Empty frames of a header-stripped track are checked as the header alone, once, and each one counts.
func TestMKVStrippedEmptyFrames(t *testing.T) {
	header := []byte{0, 0, 1, 0, 0x65} // a NAL length that overruns
	track := el(0xAE, u(0xD7, 1), u(0x73C5, 1), u(0x83, 1), el(0x86, []byte("V_MPEG4/ISO/AVC")), avcC,
		el(0x6D80, el(0x6240, el(0x5034, u(0x4254, 3), el(0x4255, header)))))
	got := mkvReasons(t, cat(el(0x1A45DFA3, el(0x4282, []byte("matroska"))), el(0x18538067,
		el(0x1654AE6B, track), el(0x1F43B675, u(0xE7, 0), empties))))
	if !strings.Contains(got, "256 of 256 video frames are broken") {
		t.Errorf("%s", got)
	}
}

// A long stripped header must not be checked again for every empty frame.
func TestMKVLongStrippedHeaderIsCheckedOnce(t *testing.T) {
	header := bytes.Repeat([]byte{0x12, 0}, 250_000) // empty AV1 units
	track := el(0xAE, u(0xD7, 1), u(0x73C5, 1), u(0x83, 1), el(0x86, []byte("V_AV1")),
		el(0x6D80, el(0x6240, el(0x5034, u(0x4254, 3), el(0x4255, header)))))
	start := time.Now()
	got := mkvReasons(t, cat(el(0x1A45DFA3, el(0x4282, []byte("matroska"))), el(0x18538067,
		el(0x1654AE6B, track), el(0x1F43B675, u(0xE7, 0), bytes.Repeat(empties, 32)))))
	if took := time.Since(start); !strings.HasPrefix(got, string(OK)) || took > 5*time.Second {
		t.Errorf("%s after %s", got, took)
	}
}
