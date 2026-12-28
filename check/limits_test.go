package check

import (
	"bytes"
	"context"
	"io"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// quickly fails when a crafted file keeps the checker busy.
func quickly(t *testing.T, name string, data []byte) Result {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, data, 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan Result, 1)
	go func() { done <- File(context.Background(), p) }()
	select {
	case r := <-done:
		return r
	case <-time.After(60 * time.Second):
		t.Fatalf("%s: still checking", name)
		return Result{}
	}
}

func TestEndlessSampleTable(t *testing.T) {
	frame := cat([]byte{0, 0, 1, 0xb6}, fill(1<<20))
	entry := box("XVID", make([]byte, 78))
	stbl := box("stbl", box("stsd", w(0, 1), entry), box("stsz", w(0, uint32(len(frame)), 1<<25)),
		box("stsc", w(0, 1, 1, 1, 1)), box("stco", w(0, 1<<16), bytes.Repeat(w(16), 1<<16)))
	moov := box("moov", box("trak", box("mdia", box("hdlr", w(0, 0), []byte("vide"), w(0, 0, 0)), box("minf", stbl))))
	if r := quickly(t, "loop.mp4", cat(box("wide"), box("mdat", frame), moov)); r.Status != Unknown {
		t.Errorf("%s %v %v", r.Status, r.Reasons, r.Notes)
	}
}

func TestCountlessBoxes(t *testing.T) {
	if m, ok := boxes(bytes.Repeat(box("free"), 1<<21)); ok || len(m["free"]) > 1<<20 {
		t.Errorf("%d boxes kept", len(m["free"]))
	}
	if r := quickly(t, "mdats.mp4", bytes.Repeat(box("mdat"), 3<<20)); r.Status != Unknown {
		t.Errorf("%s %v %v", r.Status, r.Reasons, r.Notes)
	}
}

func TestLongCodecName(t *testing.T) {
	long := bytes.Repeat([]byte("V"), 2<<20)
	body := cat(el(0x1549A966, u(0x2AD7B1, 1_000_000)),
		el(0x1654AE6B, el(0xAE, u(0xD7, 1), u(0x73C5, 1), u(0x83, 1), el(0x86, long))),
		el(0x1F43B675, u(0xE7, 0), el(0xA3, []byte{0x81, 0, 0, 0x80, 1, 2, 3})))
	r := quickly(t, "codec.mkv", cat(el(0x1A45DFA3, el(0x4282, []byte("matroska"))), el(0x18538067, body)))
	if len(r.Codec) > 1000 {
		t.Errorf("codec of %d bytes, %s", len(r.Codec), r.Status)
	}
	for _, n := range append(r.Notes, r.Reasons...) {
		if len(n) > 1000 {
			t.Errorf("note of %d bytes", len(n))
		}
	}
}

// A tag or index of hundreds of MB would use up the plugin's memory, and HolyArrs does not restart it.
func TestHugeMKVIndex(t *testing.T) {
	tag := func(size int) []byte {
		return el(0x1254C367, el(0x7373, el(0x63C0), el(0x67C8, el(0x45A3, []byte("X")), el(0x4487, bytes.Repeat([]byte("a"), size)))))
	}
	for name, tags := range map[string][]byte{"ordinary": tag(1 << 20), "one": tag(80 << 20), "many": bytes.Repeat(tag(1<<20), 80)} {
		for _, c := range []struct {
			data []byte
			want Status
		}{{testMKVWith(tags), OK}, {testMKVWith(tags)[:40_000], Bad}} {
			p := filepath.Join(t.TempDir(), name+".mkv")
			if err := os.WriteFile(p, c.data, 0o600); err != nil {
				t.Fatal(err)
			}
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			r := File(context.Background(), p)
			runtime.ReadMemStats(&after)
			if r.Status != c.want {
				t.Errorf("%s: %s %v %v", name, r.Status, r.Reasons, r.Notes)
			}
			if used := (after.TotalAlloc - before.TotalAlloc) >> 20; used > 40 {
				t.Errorf("%s: used %d MB", name, used)
			}
		}
	}
	if r := quickly(t, "first.mkv", cat(el(0x1A45DFA3, el(0x4282, []byte("matroska"))), el(0x18538067, tag(80<<20), testMKV()))); r.Status != Unknown {
		t.Errorf("tags before the tracks: %s %v %v", r.Status, r.Reasons, r.Notes)
	}
}

// A few bytes can stand for a whole track, an unknown track or 256 empty frames.
func TestCountlessMKVParts(t *testing.T) {
	good := testMKV()
	head, info := el(0x1A45DFA3, el(0x4282, []byte("matroska"))), el(0x1549A966, u(0x2AD7B1, 1_000_000))
	track := el(0xAE, u(0xD7, 1), u(0x73C5, 1), u(0x83, 1), el(0x86, []byte("V_TEST")))
	block := el(0x1F43B675, u(0xE7, 0), el(0xA3, []byte{0x81, 0, 0, 0x80, 1, 2, 3}))
	var strays []byte
	for i := range uint32(200_000) {
		strays = append(strays, el(0xA3, cat(w(0x10000000+i), []byte{0, 0, 0x80, 0}))...)
	}
	for name, body := range map[string][]byte{
		"tracks": cat(info, el(0x1654AE6B, track, bytes.Repeat(el(0xAE, u(0xD7, 2)), 50_000)), good[len(head):], block),
		"strays": cat(info, el(0x1654AE6B, track), block, el(0x1F43B675, strays), block),
		"laced":  cat(info, el(0x1654AE6B, track), block, el(0x1F43B675, bytes.Repeat(el(0xA3, []byte{0x81, 0, 0, 0x84, 0xff}), 1<<20))),
	} {
		start := time.Now()
		want := Unknown
		if name == "laced" {
			want = Bad // or damage behind the empty frames would pass
		}
		if r := quickly(t, name+".mkv", cat(head, el(0x18538067, body))); r.Status != want {
			t.Errorf("%s: %s %v %v", name, r.Status, r.Reasons, r.Notes)
		}
		if took := time.Since(start); took > 5*time.Second {
			t.Errorf("%s took %s", name, took)
		}
	}
}

// Wherever the limit falls, even inside an element's header, it must not look like damage.
func TestMKVIndexLimitInsideAHeader(t *testing.T) {
	head, info := el(0x1A45DFA3, el(0x4282, []byte("matroska"))), el(0x1549A966, u(0x2AD7B1, 1_000_000))
	tracks := el(0x1654AE6B, el(0xAE, u(0xD7, 1), u(0x73C5, 1), u(0x83, 1), el(0x86, []byte("V_TEST"))))
	cluster := el(0x1F43B675, u(0xE7, 0), el(0xA3, bytes.Repeat([]byte{0x81}, 24)))
	clusters := bytes.Repeat(cluster, 2*indexLimit/12)
	for width := 1; width <= 8; width++ { // of one cluster's size, which moves the limit along
		size := be.AppendUint64(nil, uint64(len(cluster)-12)|1<<(7*width))[8-width:]
		short := cat(cluster[:4], size, cluster[12:])
		if r := quickly(t, "a.mkv", cat(head, el(0x18538067, info, tracks, clusters[:5000*len(cluster)], short, clusters))); r.Status != OK {
			t.Errorf("width %d: %s %v %v", width, r.Status, r.Reasons, r.Notes)
		}
	}
	if r := quickly(t, "late.mkv", cat(head, el(0x18538067, info, clusters, tracks))); r.Status == Bad {
		t.Errorf("tracks at the end: %v", r.Reasons)
	}
}

// Live recordings name no cluster sizes and hold no index, so finding their tracks reads past the limit.
func TestMKVWithoutIndex(t *testing.T) {
	const n, size = 200, 60_000
	open := func(id uint32, body ...[]byte) []byte { // an element of unknown size
		return cat(el(id)[:4], []byte{1, 255, 255, 255, 255, 255, 255, 255}, cat(body...))
	}
	dur := be.AppendUint64(nil, math.Float64bits(n*1000))
	body := cat(el(0x1549A966, u(0x2AD7B1, 1_000_000), el(0x4489, dur)),
		el(0x1654AE6B, el(0xAE, u(0xD7, 1), u(0x73C5, 1), u(0x83, 1), el(0x86, []byte("V_TEST")))))
	for i := range uint64(n) {
		body = cat(body, open(0x1F43B675, u(0xE7, i*1000), el(0xA3, []byte{0x81, 0, 0, 0x80}, bytes.Repeat([]byte("x"), size))))
	}
	good := cat(el(0x1A45DFA3, el(0x4282, []byte("matroska"))), open(0x18538067, body))
	if len(good) < 2*indexLimit {
		t.Fatal("too small to reach the limit")
	}
	holed := bytes.Clone(good)
	clear(holed[len(good)*3/4 : len(good)*4/5])
	early := bytes.Clone(good)
	clear(early[len(good)/20 : len(good)/10])
	for name, c := range map[string]struct {
		data []byte
		want Status
	}{"good": {good, OK}, "cut": {good[:len(good)*3/4], Bad}, "holed": {holed, Bad}, "early": {early, Bad}} {
		if r := quickly(t, name+".mkv", c.data); r.Status != c.want {
			t.Errorf("%s: %s %v %v", name, r.Status, r.Reasons, r.Notes)
		}
	}
}

// Each false fragment header costs a search of the rest of the file, and downloads are checked one at a time.
func TestEndlessFalseFragments(t *testing.T) {
	init, frags := fragMP4(0x20000, 0, nil)
	junk := bytes.Repeat(cat(w(0x7fffffff), []byte("moof"), w(16), []byte("mfhd")), 100_000)
	start := time.Now()
	r := quickly(t, "loop.mp4", cat(init, frags[0], junk))
	if r.Status != Bad {
		t.Errorf("%s %v %v", r.Status, r.Reasons, r.Notes)
	}
	if took := time.Since(start); took > 10*time.Second {
		t.Errorf("took %s", took)
	}
}

// A damaged file can point outside itself. That is no fault of the disk.
func TestSeekOutsideTheFileIsDamage(t *testing.T) {
	f, err := os.Create(filepath.Join(t.TempDir(), "a"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Seek(-1, io.SeekStart); err == nil || ioFailure(err) {
		t.Errorf("seek: %v", err)
	}
	f.Close()
	if _, err := f.Read(make([]byte, 1)); !ioFailure(err) {
		t.Errorf("read: %v", err)
	}
}

// Giving up on a flood of empty blocks must keep the broken frames counted before it.
func TestMKVEmptyBlocksKeepDamage(t *testing.T) {
	track := el(0xAE, u(0xD7, 1), u(0x73C5, 1), u(0x83, 1), el(0x86, []byte("V_VP8")))
	broken := el(0xA3, cat([]byte{0x81, 0, 0, 0x80}, make([]byte, 128)))
	lowerMaxEmpty(t, 256)
	got := mkvReasons(t, cat(el(0x1A45DFA3, el(0x4282, []byte("matroska"))), el(0x18538067,
		el(0x1549A966, u(0x2AD7B1, 1_000_000)),
		el(0x1654AE6B, track),
		el(0x1F43B675, u(0xE7, 0), broken, bytes.Repeat(empties, 2)),
	)))
	if !strings.HasPrefix(got, string(Bad)) || !strings.Contains(got, "video frames are broken") {
		t.Errorf("broken frame before the empty blocks: %s", got)
	}
}
