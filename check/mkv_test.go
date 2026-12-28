package check

import (
	"bytes"
	"context"
	"encoding/binary"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// testMKV is 100 one-second clusters under a header declaring 100 s.
func testMKV() []byte { return testMKVWith(nil) }

// testMKVWith adds elements after the clusters.
func testMKVWith(extra []byte) []byte {
	dur := binary.BigEndian.AppendUint64(nil, math.Float64bits(100_000))
	body := cat(
		el(0x1549A966, u(0x2AD7B1, 1_000_000), el(0x4489, dur)),
		el(0x1654AE6B, el(0xAE, u(0xD7, 1), u(0x73C5, 1), u(0x83, 1), el(0x86, []byte("V_TEST")))),
	)
	for i := range uint64(100) {
		block := cat([]byte{0x81, 0, 0, 0x80}, []byte(strings.Repeat("x", 500)))
		body = cat(body, el(0x1F43B675, u(0xE7, i*1000), el(0xA3, block)))
	}
	return cat(el(0x1A45DFA3, el(0x4282, []byte("matroska"))), el(0x18538067, body, extra))
}

func mkvReasons(t *testing.T, data []byte) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "a.mkv")
	if err := os.WriteFile(p, data, 0o600); err != nil {
		t.Fatal(err)
	}
	r := File(context.Background(), p)
	return string(r.Status) + ": " + strings.Join(r.Reasons, "; ")
}

func TestMKVDamageMessages(t *testing.T) {
	good := testMKV()
	if got := mkvReasons(t, good); !strings.HasPrefix(got, string(OK)) {
		t.Fatalf("good file: %s", got)
	}

	holed := testMKV()
	clear(holed[len(holed)*40/100 : len(holed)*45/100])
	got := mkvReasons(t, holed)
	if !strings.HasPrefix(got, string(Bad)) || !strings.Contains(got, "carries on") {
		t.Errorf("damage in the middle: %s", got)
	}
	if strings.Contains(got, "media ends") || strings.Contains(got, "reindex") {
		t.Errorf("misleading wording: %s", got)
	}

	blank := testMKV()
	clear(blank[len(blank)/2:])
	got = mkvReasons(t, blank)
	if !strings.HasPrefix(got, string(Bad)) || !strings.Contains(got, "media ends at") {
		t.Errorf("blank second half: %s", got)
	}

	got = mkvReasons(t, good[:len(good)/2])
	if !strings.HasPrefix(got, string(Bad)) || !strings.Contains(got, "media ends at") {
		t.Errorf("cut-off file: %s", got)
	}
}

// Giving up on a flood of empty blocks must keep the broken frames counted before it.
func TestMKVEmptyBlocksKeepDamage(t *testing.T) {
	track := el(0xAE, u(0xD7, 1), u(0x73C5, 1), u(0x83, 1), el(0x86, []byte("V_VP8")))
	broken := el(0xA3, cat([]byte{0x81, 0, 0, 0x80}, make([]byte, 128)))
	empties := el(0xA3, []byte{0x81, 0, 0, 0x84, 0xff}) // 256 empty frames in one fixed-size lace
	got := mkvReasons(t, cat(el(0x1A45DFA3, el(0x4282, []byte("matroska"))), el(0x18538067,
		el(0x1549A966, u(0x2AD7B1, 1_000_000)),
		el(0x1654AE6B, track),
		el(0x1F43B675, u(0xE7, 0), broken, bytes.Repeat(empties, maxEmpty/256+1)),
	)))
	if !strings.HasPrefix(got, string(Bad)) || !strings.Contains(got, "video frames are broken") {
		t.Errorf("broken frame before the empty blocks: %s", got)
	}
}
