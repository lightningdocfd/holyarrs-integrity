package check

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func h264Slice(h byte) bool { return isSlice("h264", h) }

func judge(codec string, frames ...[]byte) Status {
	r := &Result{Status: OK}
	var t tally
	check := frameChecker(codec, nil)
	for _, f := range frames {
		t.add(check(f))
	}
	t.report(r)
	return r.Status
}

func fill(n int) []byte { return bytes.Repeat([]byte{0x5a}, n) }

func repeat(n int, f []byte) [][]byte {
	var out [][]byte
	for range n {
		out = append(out, f)
	}
	return out
}

// jpegFrame has optimal tables (a zero bit is a flat block) when flat is set, standard tables otherwise.
func jpegFrame(flat bool, scan []byte) []byte {
	seg := func(m byte, d []byte) []byte {
		return cat([]byte{0xff, m}, binary.BigEndian.AppendUint16(nil, uint16(len(d)+2)), d)
	}
	b := cat([]byte{0xff, 0xd8}, seg(0xc0, []byte{8, 4, 0, 4, 0, 1, 1, 0x11, 0}))
	if flat {
		one := cat([]byte{1}, make([]byte, 15), []byte{0})
		b = cat(b, seg(0xc4, cat([]byte{0}, one, []byte{0x10}, one)))
	}
	return cat(b, seg(0xda, []byte{1, 1, 0, 0, 63, 0}), scan, []byte{0xff, 0xd9})
}

// proresFrame is a 32x16 picture of two slices.
func proresFrame() []byte {
	head := make([]byte, 20)
	copy(head, []byte{0, 20, 0, 0, 'a', 'p', 'l', '0', 0, 32, 0, 16, 0x80})
	slice := cat([]byte{6 << 3, 4, 0, 10, 0, 10}, fill(30))
	pic := cat([]byte{8 << 3, 0, 0, 0, 0, 0, 2, 0}, []byte{0, 36, 0, 36}, slice, slice)
	binary.BigEndian.PutUint32(pic[1:], uint32(len(pic)))
	b := cat([]byte("\x00\x00\x00\x00icpf"), head, pic)
	binary.BigEndian.PutUint32(b, uint32(len(b)))
	return b
}

func dvFrame() []byte {
	b := make([]byte, 12000)
	for i := range 150 {
		sct := byte(4)
		switch {
		case i == 0:
			sct = 0
		case i < 3:
			sct = 1
		case i < 6:
			sct = 2
		case (i-6)%16 == 0:
			sct = 0 // audio blocks are not judged
		}
		b[i*80] = sct<<5 | 0x1f
	}
	return b
}

func TestCodecs(t *testing.T) {
	zeros, junk := make([]byte, 5000), cat([]byte{0x31, 0x7f, 0x42}, fill(5000))
	vop := func(code byte, body ...[]byte) []byte { return cat([]byte{0, 0, 1, code}, cat(body...)) }
	vp8 := cat([]byte{0x10, 2, 0, 0x9d, 1, 0x2a}, fill(100))
	vp9 := cat([]byte{0x82, 0x49, 0x83, 0x42}, fill(100))
	inter := cat([]byte{0x86}, fill(100))
	super := cat(vp9, inter, []byte{0xc1, byte(len(vp9)), byte(len(inter)), 0xc1})
	badSuper := cat(vp9, junk[:100], []byte{0xc1, byte(len(vp9)), 100, 0xc1})
	dnx := cat([]byte{0, 0, 2, 0x80, 1}, make([]byte, 5000))
	swap := func(b []byte, at int, with []byte) []byte {
		b = bytes.Clone(b)
		copy(b[at:], with)
		return b
	}
	for _, c := range []struct {
		codec, name string
		frame       []byte
	}{
		{"mpeg2video", "stuffing before a start code", vop(0, fill(50), zeros, vop(1, fill(50)))},
		{"mpeg2video", "stuffing at the end", vop(1, fill(50), zeros)},
		{"mpeg2video", "leading zeros", cat(zeros, vop(1, fill(50)))},
		{"mpeg2video", "zeros in user data", vop(0xb2, fill(50), zeros, fill(9))},
		{"mpeg4", "drop frame", []byte{0x7f}},
		{"mpeg4", "empty frame", nil},
		{"mpeg4", "packed frames", vop(0xb6, fill(50), vop(0xb6, fill(50)))},
		{"mpeg4", "H.263 header", cat([]byte{0, 0, 0x80, 2}, fill(50))},
		{"vc1", "no start code", fill(200)},
		{"h264", "zeros in SEI", vop(6, fill(9), zeros, fill(9))},
		{"vp8", "key frame", vp8},
		{"vp8", "dropped frame", nil},
		{"vp9", "key frame", vp9},
		{"vp9", "show existing frame", []byte{0x88}},
		{"vp9", "superframe", super},
		{"vp9", "last byte looks like an index", cat(inter, []byte{0xc1})},
		{"vp9", "zeros", cat(inter, zeros, fill(9))},
		{"mjpeg", "plain", jpegFrame(false, fill(500))},
		{"mjpeg", "flat picture", jpegFrame(true, cat(fill(9), make([]byte, 4000), fill(9)))},
		{"mjpeg", "two fields", cat(jpegFrame(false, fill(500)), make([]byte, 9), jpegFrame(false, fill(500)))},
		{"mjpeg", "padding", cat(jpegFrame(false, fill(500)), zeros)},
		{"mjpeg", "private data", cat(jpegFrame(false, fill(500)), junk)},
		{"mjpeg", "cut off by the camera", jpegFrame(false, fill(500))[:300]},
		{"mjpeg", "restart and fill bytes", jpegFrame(false, cat(fill(9), []byte{0xff, 0xd0}, fill(9), []byte{0xff, 0, 0xff}))},
		{"prores", "frame atom", proresFrame()},
		{"prores", "stripped atom", proresFrame()[8:]},
		{"prores", "padding", cat(proresFrame(), zeros)},
		{"dvvideo", "plain", dvFrame()},
		{"dnxhd", "padding", dnx},
	} {
		var hint hintErr
		if err := frameChecker(c.codec, nil)(c.frame); err != nil && !errors.As(err, &hint) {
			t.Errorf("good %s, %s: %v", c.codec, c.name, err)
		}
		if got := judge(c.codec, repeat(9, c.frame)...); got != OK {
			t.Errorf("good %s, %s: %s", c.codec, c.name, got)
		}
	}

	for _, c := range []struct {
		codec, name string
		good, bad   []byte
		need        int // damaged frames that make the file bad
	}{
		{"mpeg1video", "hole", vop(1, fill(50)), vop(1, fill(50), zeros, fill(9)), 1},
		{"mpeg2video", "junk", vop(1, fill(50)), junk, 3},
		{"mpeg2video", "leading hole", vop(1, fill(50)), cat(zeros, fill(50)), 1},
		{"mpeg4", "hole", vop(0xb6, fill(50)), vop(0xb6, fill(50), zeros, fill(9)), 1},
		{"mpeg4", "blank", vop(0xb6, fill(50)), zeros, 1},
		{"mpeg4", "junk", vop(0xb6, fill(50)), junk, 3},
		{"vc1", "hole", vop(0x0d, fill(50)), vop(0x0d, fill(50), zeros, fill(9)), 1},
		{"vc1", "hole without start code", fill(200), cat(fill(50), zeros, fill(9)), 1},
		{"h264", "hole", vop(0x65, fill(50)), vop(0x65, fill(50), zeros, fill(9)), 1},
		{"hevc", "hole", vop(0x26, fill(50)), vop(0x26, fill(50), zeros, fill(9)), 1},
		{"wmv3", "blank", fill(200), zeros, 1},
		{"vp8", "blank", vp8, zeros, 1},
		{"vp8", "partition overrun", vp8, cat([]byte{0xf1, 0xff, 0xff}, fill(100)), 3},
		{"vp8", "no sync code", vp8, cat([]byte{0x10, 2, 0}, fill(100)), 3},
		{"vp9", "blank", vp9, zeros, 1},
		{"vp9", "junk", vp9, junk, 3},
		{"vp9", "no sync code", vp9, cat([]byte{0x82}, fill(100)), 3},
		{"vp9", "junk in a superframe", super, badSuper, 3},
		{"mjpeg", "blank", jpegFrame(false, fill(500)), zeros, 1},
		{"mjpeg", "leading hole", jpegFrame(false, fill(500)), cat(zeros, fill(9)), 1},
		{"mjpeg", "hole", jpegFrame(false, fill(500)), jpegFrame(false, cat(fill(50), zeros, fill(9))), 1},
		{"mjpeg", "hole with flat tables", jpegFrame(true, fill(500)), jpegFrame(true, cat(fill(50), zeros, fill(9))), 1},
		{"mjpeg", "forbidden marker", jpegFrame(false, fill(500)), jpegFrame(false, cat(fill(50), []byte{0xff, 0x33}, fill(9))), 3},
		{"mjpeg", "junk", jpegFrame(false, fill(500)), junk, 3},
		{"prores", "hole", proresFrame(), swap(proresFrame(), 70, make([]byte, 20)), 1},
		{"prores", "slice table", proresFrame(), swap(proresFrame(), 36, []byte{0x7f, 0xff}), 1},
		{"prores", "junk", proresFrame(), junk, 1},
		{"dvvideo", "hole", dvFrame(), swap(dvFrame(), 6000, zeros), 3},
		{"dnxhd", "junk", dnx, junk, 3},
	} {
		check := frameChecker(c.codec, nil)
		if err := check(c.good); err != nil {
			t.Errorf("%s, %s: reference frame: %v", c.codec, c.name, err)
		}
		if check(c.bad) == nil {
			t.Errorf("bad %s, %s: accepted", c.codec, c.name)
			continue
		}
		file := func(n int) Status { return judge(c.codec, append(repeat(9, c.good), repeat(n, c.bad)...)...) }
		if got := file(c.need); got != Bad {
			t.Errorf("%s, %s: %d damaged frames: %s", c.codec, c.name, c.need, got)
		}
		if c.need > 1 && file(c.need-1) != OK {
			t.Errorf("%s, %s: %d odd frames reported bad", c.codec, c.name, c.need-1)
		}
	}
	for _, codec := range []string{"mpeg4", "mjpeg", "prores", "dvvideo", "dnxhd", "vp9"} {
		if err := frameChecker(codec, nil)(nil); err != nil {
			t.Errorf("empty %s frame: %v", codec, err)
		}
	}
	// A whole file that differs is a mislabelled codec, not damage.
	if got := judge("mpeg4", repeat(9, junk)...); got != OK {
		t.Errorf("unfamiliar layout: %s", got)
	}
}

func TestLengthPrefixedHole(t *testing.T) {
	nal := func(body ...[]byte) []byte {
		d := cat(body...)
		return cat(binary.BigEndian.AppendUint32(nil, uint32(len(d))), d)
	}
	hole := cat(fill(9), make([]byte, 500), fill(9))
	if checkNALs(nal([]byte{0x65}, hole), 4, h264Slice) == nil {
		t.Error("hole in a slice accepted")
	}
	for name, b := range map[string][]byte{
		"SEI":            nal([]byte{6}, hole),
		"trailing zeros": nal([]byte{0x65}, fill(9), make([]byte, 500)),
		"short run":      nal([]byte{0x65}, fill(9), make([]byte, 20), fill(9)),
		"start code":     nal([]byte{0x65}, fill(9), make([]byte, 500), []byte{1, 0x65}, fill(9)),
	} {
		if err := checkNALs(b, 4, h264Slice); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestRawStreams(t *testing.T) {
	code := []byte{0, 0, 0, 1}
	sps, vps := cat(code, []byte{0x67, 1, 2}), cat(code, []byte{0x42, 1, 2})
	h264 := func(body ...[]byte) []byte {
		return cat(sps, code, []byte{0x65}, cat(body...), code, []byte{0x41}, fill(50))
	}
	hevc := func(body ...[]byte) []byte {
		return cat(vps, code, []byte{0x26, 1}, cat(body...), code, []byte{2, 1}, fill(50))
	}
	zeros := make([]byte, 5000)
	verdict(t, "hole.h264", h264(fill(9), zeros, fill(9)), Bad)
	verdict(t, "hole.hevc", hevc(fill(9), zeros, fill(9)), Bad)
	forbidden := cat([]byte{0, 0, 2}, fill(9), []byte{0, 0, 0, 7}, fill(9), []byte{0, 0, 3, 9})
	verdict(t, "forbidden.h264", h264(forbidden), Bad)
	verdict(t, "forbidden.hevc", hevc(forbidden), Bad)
	verdict(t, "once.h264", h264(fill(9), []byte{0, 0, 2}, fill(9)), OK)
	verdict(t, "escaped.h264", h264(bytes.Repeat([]byte{0, 0, 3, 0, 0, 3, 1, 0, 0, 3, 3, 9}, 9)), OK)
	verdict(t, "cabaczero.h264", h264(fill(9), bytes.Repeat([]byte{0, 0, 3}, 500)), OK)
	verdict(t, "padding.h264", h264(fill(9), zeros), OK)
	verdict(t, "sei.h264", cat(sps, code, []byte{6}, fill(9), zeros, bytes.Repeat([]byte{0, 0, 2}, 9), code, []byte{0x65}, fill(9)), OK)
}

func ivf(frames ...[]byte) []byte {
	b := cat([]byte("DKIF\x00\x00\x20\x00VP90"), make([]byte, 20))
	for _, f := range frames {
		b = cat(b, binary.LittleEndian.AppendUint32(nil, uint32(len(f))), make([]byte, 8), f)
	}
	return b
}

func TestContainersUseCodecChecks(t *testing.T) {
	good := cat([]byte{0, 0, 1, 0xb6}, fill(100))
	bad := cat(good, make([]byte, 500), fill(9))
	frames := func(last []byte) [][]byte { return append(repeat(9, good), last) }

	inter := cat([]byte{0x86}, fill(100))
	verdict(t, "good.ivf", ivf(repeat(9, inter)...), OK)
	verdict(t, "blank.ivf", ivf(append(repeat(9, inter), make([]byte, 100))...), Bad)

	avi := func(last []byte) []byte {
		strh, strf := make([]byte, 56), make([]byte, 40)
		copy(strh, "vidsxvid")
		copy(strf[16:], "xvid")
		var movi [][]byte
		for _, f := range frames(last) {
			movi = append(movi, chunk("00dc", f))
		}
		return chunk("RIFF", cat([]byte("AVI "), list("hdrl", list("strl", chunk("strh", strh), chunk("strf", strf))), list("movi", movi...)))
	}
	verdict(t, "good.avi", avi(good), OK)
	verdict(t, "drop.avi", avi(nil), OK)
	verdict(t, "hole.avi", avi(bad), Bad)

	dv := func(frame []byte) []byte {
		strh := make([]byte, 56)
		copy(strh, "iavsdvsd")
		return chunk("RIFF", cat([]byte("AVI "), list("hdrl", list("strl", chunk("strh", strh), chunk("strf", make([]byte, 32)))),
			list("movi", cat(repeat(9, chunk("00__", dvFrame()))...), cat(repeat(3, chunk("00__", frame))...))))
	}
	verdict(t, "type1.avi", dv(dvFrame()), OK)
	verdict(t, "type1blank.avi", dv(make([]byte, 12000)), Bad)

	mkv := func(codec string, private, strip, last []byte) []byte {
		entry := cat(u(0xD7, 1), u(0x73C5, 1), u(0x83, 1), el(0x86, []byte(codec)), el(0x63A2, private))
		if codec == "encrypted" {
			entry = cat(u(0xD7, 1), u(0x73C5, 1), u(0x83, 1), el(0x86, []byte("V_MPEG4/ISO/ASP")),
				el(0x6D80, el(0x6240, u(0x5033, 1), el(0x5035, u(0x47E1, 5)))))
		}
		if strip != nil {
			entry = cat(entry, el(0x6D80, el(0x6240, el(0x5034, u(0x4254, 3), el(0x4255, strip)))))
		}
		var blocks []byte
		for i, f := range frames(last) {
			blocks = cat(blocks, el(0xA3, []byte{0x81, 0, byte(i), 0x80}, f[len(strip):]))
		}
		return cat(el(0x1A45DFA3, el(0x4282, []byte("matroska"))), el(0x18538067,
			el(0x1549A966, u(0x2AD7B1, 1_000_000)), el(0x1654AE6B, el(0xAE, entry)), el(0x1F43B675, u(0xE7, 0), blocks)))
	}
	vfw := cat(make([]byte, 16), []byte("XVID"), make([]byte, 20))
	verdict(t, "good.mkv", mkv("V_MPEG4/ISO/ASP", nil, nil, good), OK)
	verdict(t, "strip.mkv", mkv("V_MPEG4/ISO/ASP", nil, []byte{0, 0, 1}, good), OK)
	verdict(t, "hole.mkv", mkv("V_MPEG4/ISO/ASP", nil, nil, bad), Bad)
	verdict(t, "encrypted.mkv", mkv("encrypted", nil, nil, bad), OK)
	verdict(t, "quicktime.mkv", mkv("V_QUICKTIME", []byte("\x00\x00\x00\x56XVID"), nil, bad), Bad)
	verdict(t, "vfw.mkv", mkv("V_MS/VFW/FOURCC", vfw, nil, good), OK)
	verdict(t, "vfwhole.mkv", mkv("V_MS/VFW/FOURCC", vfw, nil, bad), Bad)
}

// fragMP4 builds ten one-second fragments of five MPEG-4 frames; edit changes the finished parts.
func fragMP4(flags uint32, seconds uint32, last []byte, edits ...[]byte) (init []byte, frags [][]byte) {
	good := cat([]byte{0, 0, 1, 0xb6}, fill(100))
	esds := box("esds", w(0), []byte{3, 0x80, 0x80, 0x80, 21, 0, 1, 0, 4, 13, 0x20})
	stsd := box("stsd", w(0, 1), box("mp4v", make([]byte, 78), esds))
	stbl := box("stbl", stsd, box("stsz", w(0, 0, 0)), box("stsc", w(0, 0)), box("stco", w(0, 0)))
	trak := box("trak", box("tkhd", w(0, 0, 0, 1)), cat(edits...),
		box("mdia", box("mdhd", w(0, 0, 0, 5, 0)), box("hdlr", w(0, 0), []byte("vide"), w(0, 0, 0)), box("minf", stbl)))
	init = cat(box("ftyp", []byte("isom"), w(0)), box("moov", box("mvhd", w(0, 0, 0, 1, 0)), trak,
		box("mvex", box("mehd", w(0, seconds)), box("trex", w(0, 1, 1, 1, uint32(len(good)), 0)))))
	pos := len(init)
	for i := range 10 {
		data := cat(repeat(5, good)...)
		if i == 5 {
			data = cat(cat(repeat(4, good)...), last)
		}
		build := func(off uint32) []byte {
			tfhd := w(flags, 1)
			if flags&1 != 0 {
				tfhd = cat(tfhd, w(0, uint32(pos)))
			}
			return box("moof", box("mfhd", w(0, uint32(i))), box("traf", box("tfhd", tfhd), box("tfdt", w(0, uint32(i*5))),
				box("trun", w(0x201, 5, off, 104, 104, 104, 104, uint32(len(data)-416)))))
		}
		f := cat(build(uint32(len(build(0))+8)), box("mdat", data))
		pos += len(f)
		frags = append(frags, f)
	}
	return init, frags
}

func TestFragmentedMP4(t *testing.T) {
	good := cat([]byte{0, 0, 1, 0xb6}, fill(100))
	hole := cat(good, make([]byte, 500), fill(9))
	for _, flags := range []uint32{0, 1, 0x20000} {
		init, f := fragMP4(flags, 10, good)
		file := cat(init, cat(f...))
		verdict(t, "good.mp4", file, OK)
		verdict(t, "padded.mp4", cat(file, make([]byte, 5000)), OK)
		verdict(t, "tagged.mp4", cat(file, []byte("TAG"), fill(125)), OK)
		verdict(t, "cut.mp4", file[:len(file)-50], Bad)
		init, f = fragMP4(flags, 10, hole)
		verdict(t, "hole.mp4", cat(init, cat(f...)), Bad)
	}
	init, f := fragMP4(0, 100, good)
	verdict(t, "short.mp4", cat(init, cat(f...)), Bad)
	init, f = fragMP4(0, 100, good, box("edts", box("elst", w(0, 2, 90, 1<<32-1, 1<<16, 0, 0, 1<<16))))
	verdict(t, "delayed.mp4", cat(init, cat(f...)), OK)
	init, f = fragMP4(0, 0, good)
	verdict(t, "undeclared.mp4", cat(init, cat(f[:4]...)), OK)
	verdict(t, "empty.mp4", init, Bad)

	init, f = fragMP4(0, 10, good)
	for name, at := range map[string]int{"moof header": 0, "moof body": 60, "mdat header": len(f[4]) - 8 - 520} {
		g := bytes.Clone(f[4])
		clear(g[at : at+30])
		verdict(t, name+".mp4", cat(init, cat(f[:4]...), g, cat(f[5:]...)), Bad)
	}

	sidx := box("sidx", w(0, 1, 5, 0, 0, 1, 1000, 500, 0))
	init, f = fragMP4(0, 0, good)
	verdict(t, "sidx.mp4", cat(init, sidx, cat(f...)), Bad)
}

func TestMP4TracksAndDescriptions(t *testing.T) {
	good := cat([]byte{0, 0, 1, 0xb6}, fill(100))
	jpeg := jpegFrame(false, fill(200))
	entry := func(name string, kids ...[]byte) []byte { return box(name, make([]byte, 78), cat(kids...)) }
	esds := box("esds", w(0), []byte{3, 21, 0, 1, 0, 4, 13, 0x20})
	build := func(second []byte, extra ...[]byte) []byte {
		ft := box("ftyp", []byte("isom"), w(0))
		stbl := box("stbl", box("stsd", w(0, 2), entry("mp4v", esds), entry("jpeg")),
			box("stsz", w(0, 0, 2, uint32(len(good)), uint32(len(second)))), box("stsc", w(0, 2, 1, 1, 1, 2, 1, 2)),
			box("stco", w(0, 2, uint32(len(ft)+8), uint32(len(ft)+8+len(good)))))
		trak := box("trak", box("mdia", box("hdlr", w(0, 0), []byte("vide"), w(0, 0, 0)), box("minf", stbl)))
		return cat(ft, box("mdat", good, second), box("moov", trak, cat(extra...)))
	}
	empty := box("trak", box("mdia", box("hdlr", w(0, 0), []byte("soun"), w(0, 0, 0)), box("minf",
		box("stbl", box("stsz", w(0, 0, 0)), box("stsc", w(0, 0)), box("stco", w(0, 0))))))
	verdict(t, "two.mp4", build(jpeg), OK)
	verdict(t, "emptytrack.mp4", build(jpeg, empty), OK)
	verdict(t, "blank.mp4", build(make([]byte, 300)), Bad)
	verdict(t, "hole.mp4", build(jpegFrame(false, cat(fill(9), make([]byte, 2000), fill(9)))), Bad)
}

func TestDroppedFolderIsNotDamage(t *testing.T) {
	if _, err := nextMoof(context.Background(), openClosed(t), 0, 100); !ioFailure(err) {
		t.Errorf("read failure: %v", err)
	}
}

func openClosed(t *testing.T) *os.File {
	t.Helper()
	p := filepath.Join(t.TempDir(), "x")
	if err := os.WriteFile(p, make([]byte, 100), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	return f
}

// An index the checker cannot fully read must not stop it reading the fragments.
func TestFragmentsAreReadWhenAlreadyUnknown(t *testing.T) {
	good := cat([]byte{0, 0, 1, 0xb6}, fill(100))
	for name, last := range map[string][]byte{"good": good, "broken": make([]byte, 104)} {
		want := Unknown
		if name == "broken" {
			want = Bad
		}
		init, f := fragMP4(0x20000, 0, last)
		// The video track has no chunk offset table, which makes the result unknown before any fragment.
		i := bytes.Index(init, []byte("stco"))
		copy(init[i:], "free")
		verdict(t, name+".mp4", cat(init, cat(f...)), want)
	}
}

// stopAfter is a context that is cancelled once it has been asked a number of times.
type stopAfter struct {
	context.Context
	left int
}

func (c *stopAfter) Err() error {
	if c.left--; c.left < 0 {
		return context.Canceled
	}
	return nil
}

// A check stopped part way through the fragments has not seen the whole file, so must not call it short.
func TestStoppedFragmentCheckIsNotDamage(t *testing.T) {
	// One fragment of five 20 s samples, so stopping in it leaves far more unread than the duration check forgives.
	init, f := fragMP4(0x20000, 100, nil)
	binary.BigEndian.PutUint32(init[bytes.Index(init, []byte("trex"))+16:], 100) // sample duration, at 5 units a second
	p := filepath.Join(t.TempDir(), "a.mp4")
	if err := os.WriteFile(p, cat(init, f[0]), 0o600); err != nil {
		t.Fatal(err)
	}
	for n := range 100 {
		if r := File(&stopAfter{context.Background(), n}, p); r.Status == Bad {
			t.Fatalf("stopped after %d: %v", n, r.Reasons)
		}
	}
}
