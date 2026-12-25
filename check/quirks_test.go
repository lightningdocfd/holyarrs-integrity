package check

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// soundMP4 is one MPEG-4 frame plus a sound track of count samples of the given size, all in one chunk.
func soundMP4(first []byte, size, count uint32, sound []byte) []byte {
	frame := cat([]byte{0, 0, 1, 0xb6}, fill(100))
	at := uint32(len(first) + 8)
	track := func(kind string, stsz []byte, per, off uint32) []byte {
		stbl := box("stbl", box("stsz", stsz), box("stsc", w(0, 1, 1, per, 1)), box("stco", w(0, 1, off)))
		return box("trak", box("mdia", box("hdlr", w(0, 0), []byte(kind), w(0, 0, 0)), box("minf", stbl)))
	}
	return cat(first, box("mdat", frame, sound), box("moov",
		track("vide", w(0, uint32(len(frame)), 1), 1, at), track("soun", w(0, size, count), count, at+uint32(len(frame)))))
}

func TestSoundSampleCounts(t *testing.T) {
	ftyp := box("ftyp", []byte("isom"), w(0))
	// Uncompressed sound counts every sample: 24 minutes at 48 kHz, and more than 31 bits.
	verdict(t, "pcm.mov", soundMP4(ftyp, 2, 70_000_000, fill(2000)), OK)
	verdict(t, "long.mov", soundMP4(ftyp, 1, 3_000_000_000, fill(2000)), OK)
	// QuickTime IMA sound lists 64 one-byte samples for every 34 bytes.
	verdict(t, "ima4.mov", soundMP4(ftyp, 1, 6400, fill(3400)), OK)
	verdict(t, "nosound.mov", soundMP4(ftyp, 1, 6400, nil), Bad)

	init, f := fragMP4(0, 10, cat([]byte{0, 0, 1, 0xb6}, fill(100)))
	huge := cat(box("moof", box("mfhd", w(0, 99)), box("traf", box("tfhd", w(0x20010, 7, 1)), box("trun", w(1, 20_000_000, 100)))),
		box("mdat", fill(100)))
	verdict(t, "pcmfrag.mp4", cat(init, cat(f...), huge), OK)
}

func TestFirstBoxes(t *testing.T) {
	for _, name := range []string{"ftyp", "pnot", "styp", "uuid", "pdin", "PICT", "prfl"} {
		verdict(t, name+".mov", soundMP4(box(name, make([]byte, 12)), 2, 100, fill(200)), OK)
	}
	init, f := fragMP4(0x20000, 0, cat([]byte{0, 0, 1, 0xb6}, fill(100)))
	for _, name := range []string{"emsg", "prft", "sidx"} {
		verdict(t, name+".mp4", cat(box(name, make([]byte, 24)), init, cat(f...)), OK)
	}
	verdict(t, "cmov.mov", cat(box("mdat", fill(100)), box("moov", box("cmov", fill(100)))), Unknown)
	verdict(t, "rmra.mov", box("moov", box("rmra", fill(100))), Unknown)
}

func TestOtherFormatsAreNotDamage(t *testing.T) {
	ts := make([]byte, 188*5)
	for i := 0; i < len(ts); i += 188 {
		ts[i] = 0x47
	}
	for name, b := range map[string][]byte{
		"ts.mp4": ts, "m2ts.mkv": cat(make([]byte, 4), ts[:188], make([]byte, 4), ts[:188], make([]byte, 4), ts),
		"ps.avi": cat([]byte{0, 0, 1, 0xba}, fill(100)), "es.m4v": cat([]byte{0, 0, 1, 0xb0}, fill(100)),
		"asf.avi": cat([]byte{0x30, 0x26, 0xb2, 0x75, 0x8e, 0x66, 0xcf, 0x11}, fill(100)),
		"flv.mp4": cat([]byte("FLV\x01"), fill(100)), "ogg.mkv": cat([]byte("OggS"), fill(100)),
	} {
		verdict(t, name, b, Unknown)
	}
	for name, b := range map[string][]byte{
		"zeros.mp4": make([]byte, 1000), "junk.mkv": fill(1000), "g.mp4": cat([]byte{0x47}, fill(1000)), "text.avi": []byte("<html>not a video</html>"),
	} {
		verdict(t, name, b, Bad)
	}
}

func TestUnfinishedAVI(t *testing.T) {
	frame := cat([]byte{0, 0, 1, 0xb6}, fill(100))
	build := func(size uint32) []byte {
		strh, strf := make([]byte, 56), make([]byte, 40)
		copy(strh, "vidsxvid")
		binary.LittleEndian.PutUint32(strh[32:], 1<<30)
		copy(strf[16:], "xvid")
		movi := list("movi", cat(repeat(9, chunk("00dc", frame))...))
		binary.LittleEndian.PutUint32(movi[4:], size)
		b := chunk("RIFF", cat([]byte("AVI "), list("hdrl", list("strl", chunk("strh", strh), chunk("strf", strf))), movi))
		binary.LittleEndian.PutUint32(b[4:], size)
		return b
	}
	for _, size := range []uint32{0, 1<<32 - 1} { // a writer that could not go back to fill in the sizes
		b := build(size)
		verdict(t, "piped.avi", b, OK)
		verdict(t, "cut.avi", b[:len(b)-50], Bad)
		clear(b[len(b)-300 : len(b)-150])
		verdict(t, "hole.avi", b, Bad)
	}
}

func TestShortZeroFrames(t *testing.T) {
	good := cat([]byte{0, 0, 1, 0xb6}, fill(100))
	if got := judge("mpeg4", append(repeat(9, good), make([]byte, 32))...); got != OK {
		t.Errorf("one short blank frame: %s", got)
	}
	if got := judge("mpeg4", append(repeat(9, good), repeat(3, make([]byte, 32))...)...); got != Bad {
		t.Errorf("three short blank frames: %s", got)
	}
}

// No frame, however short or damaged, may crash a checker.
func TestCheckersNeverPanic(t *testing.T) {
	rnd := rand.New(rand.NewSource(1))
	avcC, hvcC := []byte{1, 0, 0, 0, 0xff, 0, 0}, append(make([]byte, 21), 3, 0)
	hvcC[0] = 1
	seeds := [][]byte{proresFrame(), proresFrame()[8:], jpegFrame(true, fill(90)), jpegFrame(false, fill(90)), dvFrame(),
		{0, 0, 1, 0xb6, 9, 9}, {0x82, 0x49, 0x83, 0x42, 1}, {0, 0, 0, 2, 0x65, 0x88}, {0x12, 0, 0x32, 2, 1, 1}}
	for codec, private := range map[string][]byte{"h264": nil, "hevc": nil, "h264 ": avcC, "hevc ": hvcC, "av1": nil, "vp8": nil, "vp9": nil,
		"mpeg2video": nil, "mpeg4": nil, "vc1": nil, "wmv3": nil, "mjpeg": nil, "prores": nil, "dvvideo": nil, "dnxhd": nil} {
		check := frameChecker(string(bytes.TrimSpace([]byte(codec))), private)
		try := func(b []byte) {
			defer func() {
				if p := recover(); p != nil {
					t.Fatalf("%s: %v on %d bytes %x", codec, p, len(b), b[:min(len(b), 80)])
				}
			}()
			_ = check(b)
		}
		for n := range 200 {
			try(make([]byte, n))
			try(bytes.Repeat([]byte{0xff}, n))
		}
		for range 4000 {
			b := bytes.Clone(seeds[rnd.Intn(len(seeds))])
			for range rnd.Intn(6) {
				b[rnd.Intn(len(b))] = byte(rnd.Intn(256))
			}
			try(b[:rnd.Intn(len(b)+1)])
		}
	}
}

func TestReaderLimits(t *testing.T) {
	big := errors.New("invalid block data size 70000000")
	if !readerLimit(big, 1<<30) || readerLimit(big, 1<<20) || readerLimit(errors.New("invalid block data size -4"), 1<<30) || readerLimit(errors.New("bad vint"), 1<<30) {
		t.Error("reader limits are confused with damage")
	}
}

func TestPanicKeepsBadVerdict(t *testing.T) {
	r := Result{Status: OK}
	func() {
		defer r.recovered()
		r.bad("damaged")
		panic("bug")
	}()
	if r.Status != Bad {
		t.Errorf("verdict lost: %s", r.Status)
	}
}

// lengthFrames are H.264 frames with 4-byte lengths, mostly of 256 to 511 bytes, which read like start codes.
func lengthFrames() [][]byte {
	nal := func(h byte, n int) []byte {
		return cat(binary.BigEndian.AppendUint32(nil, uint32(n)), []byte{h}, fill(n-1))
	}
	return append(repeat(6, nal(0x41, 256)), repeat(4, nal(0x65, 512))...)
}

func mkvFile(codec string, private []byte, seconds uint64, frames [][]byte) []byte {
	var blocks []byte
	for i, f := range frames {
		blocks = cat(blocks, el(0xA3, []byte{0x81, 0, byte(i), 0x80}, f))
	}
	dur := binary.BigEndian.AppendUint64(nil, math.Float64bits(float64(seconds)*1000))
	return cat(el(0x1A45DFA3, el(0x4282, []byte("matroska"))), el(0x18538067, el(0x1549A966, u(0x2AD7B1, 1_000_000), el(0x4489, dur)),
		el(0x1654AE6B, el(0xAE, u(0xD7, 1), u(0x73C5, 1), u(0x83, 1), el(0x86, []byte(codec)), el(0x63A2, private))),
		el(0x1F43B675, u(0xE7, 0), blocks), el(0x1254C367, el(0x7373, fill(200)))))
}

func TestH264Framing(t *testing.T) {
	avcC := []byte{1, 100, 0, 31, 0xff, 0xe0, 0}
	entry := func(kids []byte) []byte { return box("avc1", make([]byte, 78), kids) }
	vfw := cat(make([]byte, 16), []byte("H264"), make([]byte, 20))
	starts := append(repeat(9, cat([]byte{0, 0, 0, 1, 0x65}, fill(300))), cat([]byte{0, 0, 0, 1, 0x41}, fill(600)))
	for name, b := range map[string][]byte{
		"quicktime": mkvFile("V_QUICKTIME", entry(box("avcC", avcC)), 1, lengthFrames()),
		"noavcC":    mkvFile("V_QUICKTIME", entry(nil), 1, lengthFrames()),
		"vfw":       mkvFile("V_MS/VFW/FOURCC", vfw, 1, lengthFrames()),
		"vfwstart":  mkvFile("V_MS/VFW/FOURCC", vfw, 1, starts),
		"noprivate": mkvFile("V_MPEG4/ISO/AVC", nil, 1, lengthFrames()),
		"startiso":  mkvFile("V_MPEG4/ISO/AVC", avcC, 1, starts),
	} {
		verdict(t, name+".mkv", b, OK)
	}
	cut := append(lengthFrames(), cat([]byte{0, 0, 9, 0, 0x65}, fill(300)))
	verdict(t, "quicktimecut.mkv", mkvFile("V_QUICKTIME", entry(box("avcC", avcC)), 1, cut), Bad)
	verdict(t, "vfwhole.mkv", mkvFile("V_MS/VFW/FOURCC", vfw, 1, append(starts, cat([]byte{0, 0, 0, 1, 0x65}, fill(9), make([]byte, 500), fill(9)))), Bad)
}

func TestFramePadding(t *testing.T) {
	nal := cat([]byte{0, 0, 0, 101, 0x65}, fill(100))
	avcC := []byte{1, 100, 0, 31, 0xff, 0xe0, 0}
	frames := append(repeat(5, nal), repeat(4, cat(nal, make([]byte, 4096)))...)
	verdict(t, "padded.mkv", mkvFile("V_MPEG4/ISO/AVC", avcC, 1, frames), OK)
	verdict(t, "blank.mkv", mkvFile("V_MPEG4/ISO/AVC", avcC, 1, append(frames, make([]byte, 4096))), Bad)
	obu := cat([]byte{0x32, 100}, fill(100))
	verdict(t, "padded1.mkv", mkvFile("V_AV1", nil, 1, append(repeat(5, obu), repeat(4, cat(obu, make([]byte, 4096)))...)), OK)
}

func TestMKVWrongDuration(t *testing.T) {
	whole := mkvFile("V_TEST", nil, 500, repeat(9, fill(50)))
	verdict(t, "wrong.mkv", whole, OK) // the segment is complete, so only the declared length is wrong
	verdict(t, "cut.mkv", whole[:len(whole)-100], Bad)
}

func TestSoundOnlyFilesAreNotDamage(t *testing.T) {
	stbl := box("stbl", box("stsz", w(0, 10, 10)), box("stsc", w(0, 1, 1, 10, 1)), box("stco", w(0, 1, 24)))
	trak := box("trak", box("mdia", box("hdlr", w(0, 0), []byte("soun"), w(0, 0, 0)), box("minf", stbl)))
	verdict(t, "sound.mp4", cat(box("ftyp", w(0, 0)), box("mdat", fill(100)), box("moov", trak)), Unknown)
	verdict(t, "nothing.mp4", cat(box("ftyp", w(0, 0)), box("mdat", fill(100)), box("moov")), Bad)
	strh := make([]byte, 56)
	copy(strh, "auds")
	verdict(t, "sound.avi", chunk("RIFF", cat([]byte("AVI "), list("hdrl", list("strl", chunk("strh", strh))), list("movi", chunk("00wb", fill(9))))), Unknown)
	head := el(0x1A45DFA3, el(0x4282, []byte("matroska")))
	track := el(0x1654AE6B, el(0xAE, u(0xD7, 1), u(0x73C5, 1), u(0x83, 2), el(0x86, []byte("A_AAC"))))
	verdict(t, "sound.mkv", cat(head, el(0x18538067, el(0x1549A966, u(0x2AD7B1, 1_000_000)), track, el(0x1F43B675, u(0xE7, 0)))), Unknown)
}

func TestAVIWithoutPadding(t *testing.T) {
	strh, strf := make([]byte, 56), make([]byte, 40)
	copy(strh, "vidsxvid")
	copy(strf[16:], "xvid")
	raw := func(f []byte) []byte {
		return cat([]byte("00dc"), binary.LittleEndian.AppendUint32(nil, uint32(len(f))), f)
	}
	odd := raw(cat([]byte{0, 0, 1, 0xb6}, fill(101)))
	verdict(t, "unpadded.avi", chunk("RIFF", cat([]byte("AVI "), list("hdrl", list("strl", chunk("strh", strh), chunk("strf", strf))),
		list("movi", cat(repeat(10, odd)...)))), OK)
}

func TestIVFFrameCountIsOnlyAHint(t *testing.T) {
	b := ivf(repeat(9, cat([]byte{0x86}, fill(100)))...)
	for _, n := range []uint32{1<<32 - 1, 90_000} { // unknown, or a length in ticks
		binary.LittleEndian.PutUint32(b[24:], n)
		verdict(t, "count.ivf", b, OK)
	}
}

func TestMP4WithSpareParts(t *testing.T) {
	ftyp, frame := box("ftyp", []byte("isom"), w(0)), cat([]byte{0, 0, 1, 0xb6}, fill(100))
	track := func(kind string, off uint32, minf ...[]byte) []byte {
		stbl := box("stbl", box("stsz", w(0, 0, 1, uint32(len(frame)))), box("stsc", w(0, 1, 1, 1, 1)), box("stco", w(0, 1, off)))
		return box("trak", box("mdia", box("hdlr", w(0, 0), []byte(kind), w(0, 0, 0)), box("minf", stbl, cat(minf...))))
	}
	dref := func(flags uint32) []byte {
		return box("dinf", box("dref", w(0, 1), box("url ", w(flags), []byte("file:x\x00\x00"))))
	}
	at := uint32(len(ftyp) + 8)
	build := func(kind string, minf ...[]byte) []byte {
		return cat(ftyp, box("mdat", frame), box("moov", track("vide", at), track(kind, 1<<20, minf...)))
	}
	verdict(t, "text.mp4", build("text"), OK) // a leftover track without data does not hurt playback
	verdict(t, "lost.mp4", build("soun"), Bad)
	verdict(t, "elsewhere.mov", build("soun", dref(0)), Unknown)
	verdict(t, "inside.mov", build("soun", dref(1)), Bad)

	// An index first, then media data whose stated size is too large but which holds every sample.
	index := box("moov", track("vide", 0))
	index = box("moov", track("vide", uint32(len(ftyp)+len(index)+8)))
	b := cat(ftyp, index, box("mdat", frame, fill(5000)))
	verdict(t, "spare.mp4", b[:len(b)-4000], OK)
	verdict(t, "cut.mp4", b[:len(b)-5050], Bad)
}

func TestPaddingAfterUnitEndingInZeros(t *testing.T) {
	avcC := []byte{1, 100, 0, 31, 0xff, 0xe0, 0}
	nal := func(h byte, body ...[]byte) []byte {
		d := cat([]byte{h}, cat(body...))
		return cat(binary.BigEndian.AppendUint32(nil, uint32(len(d))), d)
	}
	pad := make([]byte, 100)
	h264 := func(last []byte) []byte {
		return mkvFile("V_MPEG4/ISO/AVC", avcC, 1, append(repeat(9, nal(0x65, fill(100))), last))
	}
	verdict(t, "zeroword.mkv", h264(cat(nal(0x65, fill(9), []byte{0, 0}), pad)), OK)
	verdict(t, "stray.mkv", h264(cat(nal(0x65, fill(9)), []byte{7})), OK)
	verdict(t, "hole.mkv", h264(cat(nal(0x65, fill(9), pad), pad)), Bad) // the hole runs over a unit boundary
	verdict(t, "nopicture.mkv", h264(cat(nal(9, []byte{0xf0}), pad)), Bad)

	obu := cat([]byte{0x32, 100}, fill(100))
	av1 := func(last []byte) []byte { return mkvFile("V_AV1", nil, 1, append(repeat(9, obu), last)) }
	verdict(t, "obupad.mkv", av1(cat(obu, []byte{0x7a, 2, 1, 0}, pad)), OK)
	verdict(t, "blank.mkv", av1(cat([]byte{0x12, 0}, pad)), Bad)
}

func TestVP9TailThatReadsLikeAnIndex(t *testing.T) {
	plain := cat([]byte{0x86}, fill(100))
	like := cat(plain, []byte{0xc1, 1, 1, 0xc1}) // the sizes do not add up to the frame
	verdict(t, "tail.ivf", ivf(append(repeat(7, plain), repeat(3, like)...)...), OK)
}

func TestCutLargeBoxHeader(t *testing.T) {
	good := soundMP4(box("ftyp", []byte("isom"), w(0)), 2, 100, fill(200))
	verdict(t, "tail.mp4", cat(good, []byte{0, 0, 0, 1, 'f', 'r', 'e', 'e', 0, 1}), OK)
	init, f := fragMP4(0, 0, cat([]byte{0, 0, 1, 0xb6}, fill(100)))
	for _, name := range []string{"moof", "mdat"} {
		p := filepath.Join(t.TempDir(), "cut.mp4")
		if err := os.WriteFile(p, cat(init, cat(f...), []byte{0, 0, 0, 1}, []byte(name), []byte{0, 1}), 0o600); err != nil {
			t.Fatal(err)
		}
		if r := File(context.Background(), p); r.Status != Bad || strings.Contains(strings.Join(r.Notes, " "), "checker failed") {
			t.Errorf("%s: %s %v %v", name, r.Status, r.Reasons, r.Notes)
		}
	}
}

func TestMKVSegmentSize(t *testing.T) {
	build := func(seconds uint64, declared uint64) []byte {
		b := mkvFile("V_TEST", nil, seconds, repeat(9, fill(50)))
		at := bytes.Index(b, []byte{0x18, 0x53, 0x80, 0x67}) + 4
		binary.BigEndian.PutUint64(b[at:], declared|1<<56)
		return b
	}
	verdict(t, "cut.mkv", build(9, 1_000_000), Bad)        // 9 s declared, none of the rest is there
	verdict(t, "complete.mkv", build(1, 1_000_000), OK)    // everything up to the declared length is there
	verdict(t, "undeclared.mkv", build(0, 1_000_000), Bad) // no length, but bytes are missing
	verdict(t, "placeholder.mkv", build(0, 1<<50), OK)     // a size no file has was never filled in
	verdict(t, "slightly.mkv", build(0, 20_000), OK)       // a small mistake
}

func TestIVFWithoutFrames(t *testing.T) { verdict(t, "empty.ivf", ivf(), Bad) }

func TestAVIMetadataQuirks(t *testing.T) {
	strh, strf := make([]byte, 56), make([]byte, 40)
	copy(strh, "vidsxvid")
	binary.LittleEndian.PutUint32(strh[32:], 9)
	copy(strf[16:], "xvid")
	raw := func(id, s string) []byte {
		return cat([]byte(id), binary.LittleEndian.AppendUint32(nil, uint32(len(s))), []byte(s))
	}
	movi := list("movi", repeat(9, chunk("00dc", cat([]byte{0, 0, 1, 0xb6}, fill(100))))...)
	build := func(name []byte, after ...[]byte) []byte {
		return chunk("RIFF", cat([]byte("AVI "), list("hdrl", list("strl", chunk("strh", strh), chunk("strf", strf), name)), cat(after...)))
	}
	odd := cat(raw("ISFT", "abc"), raw("ICMT", "x\x01\x02\x03")) // the pad byte is missing
	verdict(t, "info.avi", build(nil, list("INFO", odd), movi), OK)
	verdict(t, "strn.avi", build(cat(raw("strn", "abc"), raw("vprp", "\x01\x02\x03\x04")), movi), OK)
	verdict(t, "tail.avi", build(nil, movi, []byte("\x01\x02\x03\x04garbage!")), OK)
	verdict(t, "index.avi", build(nil, movi, []byte("idx1\x40\x00\x00\x00"), fill(40)), OK)
	cut := build(nil, movi, chunk("idx1", fill(144)))
	verdict(t, "cut.avi", cut[:len(cut)-50], Bad)
	longer := build(nil, movi)
	binary.LittleEndian.PutUint32(longer[4:], 200_000)
	verdict(t, "riffsize.avi", longer, OK)
	verdict(t, "riffcut.avi", func() []byte {
		b := build(nil, list("movi", chunk("00dc", cat([]byte{0, 0, 1, 0xb6}, fill(100)))))
		binary.LittleEndian.PutUint32(b[4:], 200_000)
		return b
	}(), Bad)
}

func TestMP4SpareTrackTables(t *testing.T) {
	ftyp, frame := box("ftyp", []byte("isom"), w(0)), cat([]byte{0, 0, 1, 0xb6}, fill(100))
	at := uint32(len(ftyp) + 8)
	track := func(kind string, enabled, count, off uint32) []byte {
		stbl := box("stbl", box("stsz", w(0, uint32(len(frame)), count)), box("stsc", w(0, 1, 1, 1, 1)), box("stco", w(0, 1, off)))
		return box("trak", box("tkhd", w(enabled, 0, 0, off)), box("mdia", box("hdlr", w(0, 0), []byte(kind), w(0, 0, 0)), box("minf", stbl)))
	}
	build := func(second []byte) []byte {
		return cat(ftyp, box("mdat", frame), box("moov", track("vide", 1, 1, at), second))
	}
	verdict(t, "text.mp4", build(track("text", 1, 5, at)), OK)
	verdict(t, "chapters.mp4", build(track("vide", 0, 1, 1<<20)), OK) // a disabled picture track left without its data
	verdict(t, "second.mp4", build(track("vide", 1, 1, 1<<20)), Bad)
}

// A large hole at a unit boundary must not be scanned again for every empty unit in it.
func TestHoleIsReadOnce(t *testing.T) {
	b := cat([]byte{0, 0, 0, 2, 0x65, 0x88}, make([]byte, 4<<20), []byte{0xff, 0xff, 0xff, 0xff, 1})
	start := time.Now()
	if checkNALs(b, 4, h264Slice) == nil {
		t.Error("hole accepted")
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("took %v", d)
	}
}

func TestMKVEndingWithItsLastBlock(t *testing.T) {
	b := mkvFile("V_TEST", nil, 500, repeat(9, fill(50)))
	tags := el(0x1254C367, el(0x7373, fill(200)))
	at := bytes.Index(b, []byte{0x18, 0x53, 0x80, 0x67}) + 4
	b = b[:len(b)-len(tags)]
	binary.BigEndian.PutUint64(b[at:], uint64(len(b)-at-8)|1<<56)
	verdict(t, "noindex.mkv", b, OK)
}

func TestAVIOtherVideoChunkNames(t *testing.T) {
	strh, strf := make([]byte, 56), make([]byte, 40)
	copy(strh, "vidsiv32")
	copy(strf[16:], "IV32")
	verdict(t, "indeo.avi", chunk("RIFF", cat([]byte("AVI "), list("hdrl", list("strl", chunk("strh", strh), chunk("strf", strf))),
		list("movi", cat(repeat(9, chunk("00iv", fill(99)))...)))), OK)
}

func TestIVFZeroTail(t *testing.T) {
	good := ivf(repeat(9, cat([]byte{0x86}, fill(100)))...)
	verdict(t, "tail.ivf", cat(good, make([]byte, 4096)), OK)
	binary.LittleEndian.PutUint32(good[24:], 9)
	verdict(t, "longtail.ivf", cat(good, make([]byte, 100_000)), OK)
	binary.LittleEndian.PutUint32(good[24:], 20)
	verdict(t, "blank.ivf", cat(good, make([]byte, 100_000)), Bad)
	verdict(t, "cut.ivf", cat(good, []byte{100, 0, 0, 0, 9}), Bad)
}

// Empty records say nothing about the layout, so they must not make an unfamiliar one look like damage.
func TestEmptyFramesDoNotVote(t *testing.T) {
	odd := cat([]byte{0}, fill(100))
	b := ivf(repeat(9, odd)...)
	verdict(t, "odd.ivf", b, OK)
	verdict(t, "oddtail.ivf", cat(b, make([]byte, 4096)), OK)

	strh, strf := make([]byte, 56), make([]byte, 40)
	copy(strh, "vidsdivx")
	copy(strf[16:], "DIVX")
	var movi [][]byte
	for range 9 { // a 120 fps file repeats each picture with empty chunks
		movi = append(movi, chunk("00dc", odd), chunk("00dc", nil), chunk("00dc", nil), chunk("00dc", nil))
	}
	verdict(t, "drops.avi", chunk("RIFF", cat([]byte("AVI "), list("hdrl", list("strl", chunk("strh", strh), chunk("strf", strf))), list("movi", movi...))), OK)
}

func TestMKVZerosAtTheEndOfTheLastCluster(t *testing.T) {
	b := mkvFile("V_TEST", nil, 500, repeat(9, fill(50)))
	b = b[:len(b)-len(el(0x1254C367, el(0x7373, fill(200))))]
	b = cat(b, make([]byte, 64))
	for _, id := range [][]byte{{0x18, 0x53, 0x80, 0x67}, {0x1F, 0x43, 0xB6, 0x75}} {
		at := bytes.Index(b, id) + 4
		binary.BigEndian.PutUint64(b[at:], uint64(len(b)-at-8)|1<<56)
	}
	verdict(t, "zeros.mkv", b, OK)
}

func TestMP4DisabledTrackFirst(t *testing.T) {
	ftyp, frame := box("ftyp", []byte("isom"), w(0)), cat([]byte{0, 0, 1, 0xb6}, fill(100))
	at := uint32(len(ftyp) + 8)
	esds := box("esds", w(0), []byte{3, 21, 0, 1, 0, 4, 13, 0x20})
	track := func(enabled, off, size uint32) []byte {
		stbl := box("stbl", box("stsd", w(0, 1), box("mp4v", make([]byte, 78), esds)), box("stsz", w(0, size, 1)), box("stsc", w(0, 1, 1, 1, 1)), box("stco", w(0, 1, off)))
		return box("trak", box("tkhd", w(enabled, 0, 0, off)), box("mdia", box("hdlr", w(0, 0), []byte("vide"), w(0, 0, 0)), box("minf", stbl)))
	}
	n := uint32(len(frame))
	file := func(tracks ...[]byte) []byte {
		return cat(ftyp, box("mdat", frame, make([]byte, 200)), box("moov", tracks...))
	}
	verdict(t, "first.mp4", file(track(0, 1<<20, n), track(1, at, n)), OK)
	verdict(t, "stale.mp4", file(track(0, at+n, 200), track(1, at, n)), OK) // points at bytes that are no longer its own
	verdict(t, "only.mp4", file(track(0, 1<<20, n)), Bad)
	verdict(t, "main.mp4", file(track(0, at, n), track(1, at+n, 200)), Bad)
}

func TestZerosBetweenUnits(t *testing.T) {
	unit := []byte{0, 0, 0, 2, 0x65, 0x88}
	var hint hintErr
	if err := checkNALs(cat(unit, make([]byte, 4096), unit), 4, h264Slice); !errors.As(err, &hint) {
		t.Errorf("gap between units: %v", err)
	}
	if err := checkNALs(cat(unit, make([]byte, 40), unit), 4, h264Slice); err != nil {
		t.Errorf("a few empty units: %v", err)
	}
	ends := cat([]byte{0, 0, 0, 102, 0x65, 0x88}, make([]byte, 100))
	for name, b := range map[string][]byte{
		"hole over a boundary": cat(ends, make([]byte, 4096), unit),
		"damage after the gap": cat(unit, make([]byte, 4096), []byte{0, 0, 9, 9, 0x65}),
	} {
		if err := checkNALs(b, 4, h264Slice); err == nil || errors.As(err, &hint) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// The same gap in a file whose layout has to be guessed.
	vfw := cat(make([]byte, 16), []byte("H264"), make([]byte, 20))
	verdict(t, "gap.mkv", mkvFile("V_MS/VFW/FOURCC", vfw, 1, append(repeat(6, lengthFrames()[0]), repeat(4, cat(lengthFrames()[9], make([]byte, 100)))...)), OK)
}
