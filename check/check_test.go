package check

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func cat(b ...[]byte) []byte {
	var o []byte
	for _, x := range b {
		o = append(o, x...)
	}
	return o
}
func el(id uint32, body ...[]byte) []byte {
	var i []byte
	for s := 24; s >= 0; s -= 8 {
		if c := byte(id >> s); c != 0 || len(i) > 0 {
			i = append(i, c)
		}
	}
	d := cat(body...)
	n := make([]byte, 8)
	binary.BigEndian.PutUint64(n, uint64(len(d))|1<<56)
	return cat(i, n, d)
}
func u(id uint32, v uint64) []byte {
	b := make([]byte, 8)
	binary.BigEndian.PutUint64(b, v)
	return el(id, b)
}
func verdict(t *testing.T, name string, data []byte, want Status) {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if r := File(context.Background(), p); r.Status != want {
		t.Errorf("%s: got %s %v %v, want %s", name, r.Status, r.Reasons, r.Notes, want)
	}
}

func box(n string, body ...[]byte) []byte {
	d := cat(body...)
	return cat(binary.BigEndian.AppendUint32(nil, uint32(len(d)+8)), []byte(n), d)
}
func w(v ...uint32) []byte {
	var o []byte
	for _, x := range v {
		o = binary.BigEndian.AppendUint32(o, x)
	}
	return o
}
func chunk(id string, d []byte) []byte {
	o := cat([]byte(id), binary.LittleEndian.AppendUint32(nil, uint32(len(d))), d)
	if len(d)&1 == 1 {
		o = append(o, 0)
	}
	return o
}
func list(t string, c ...[]byte) []byte { return chunk("LIST", cat([]byte(t), cat(c...))) }

func TestValidVariants(t *testing.T) {
	run := func(name string, data []byte) { t.Helper(); verdict(t, name, data, OK) }
	// MKV: 60 s video+audio, subtitle runs to 120 s
	hdr := el(0x1A45DFA3, el(0x4282, []byte("matroska")))
	track := func(n, typ uint64, codec string) []byte {
		return el(0xAE, u(0xD7, n), u(0x73C5, n), u(0x83, typ), el(0x86, []byte(codec)))
	}
	blk := func(tr byte, rel int) []byte {
		return el(0xA3, []byte{0x80 | tr, byte(rel >> 8), byte(rel), 0x80, 1, 2, 3})
	}
	cl := func(ts uint64, b ...[]byte) []byte { return el(0x1F43B675, u(0xE7, ts), cat(b...)) }
	dur := []byte{0x40, 0xFD, 0x4C, 0, 0, 0, 0, 0} // 120000.0
	info := el(0x1549A966, u(0x2AD7B1, 1000000), el(0x4489, dur))
	tr := el(0x1654AE6B, track(1, 1, "V_VP9"), track(2, 17, "S_TEXT/UTF8"))
	run("subtail.mkv", cat(hdr, el(0x18538067, info, tr, cl(0, blk(1, 0)), cl(60000, blk(1, 0)), cl(120000, blk(2, 0)))))

	// classic QuickTime without ftyp
	vstbl := box("stbl", box("stsz", w(0, 6, 1)), box("stsc", w(0, 1, 1, 1, 1)), box("stco", w(0, 1, 16)))
	vmoov := box("moov", box("trak", box("mdia", box("hdlr", w(0, 0), []byte("vide"), w(0, 0, 0)), box("minf", vstbl))))
	run("noftyp.mov", cat(box("wide"), box("mdat", make([]byte, 16)), vmoov))

	// MP4 with a trailing ID3v1 tag
	mp4 := func(tail []byte) []byte {
		ft := box("ftyp", []byte("isom"), w(0))
		md := box("mdat", []byte{0, 0, 0, 2, 0x65, 0x88})
		stbl := box("stbl",
			box("stsz", w(0, 6, 1)), box("stsc", w(0, 1, 1, 1, 1)), box("stco", w(0, 1, uint32(len(ft)+8))))
		moov := box("moov", box("trak", box("mdia", box("hdlr", w(0, 0), []byte("vide"), w(0, 0, 0)), box("minf", stbl))))
		return cat(ft, md, moov, tail)
	}
	run("clean.mp4", mp4(nil))
	run("id3.mp4", mp4(cat([]byte("TAG"), make([]byte, 125))))

	// AVI: AVC1 length-prefixed; trailing zeros in movi
	avi := func(fcc string, frame []byte, tail []byte) []byte {
		strh := make([]byte, 56)
		copy(strh, "vids")
		copy(strh[4:], fcc)
		binary.LittleEndian.PutUint32(strh[32:], 10)
		strf := make([]byte, 40)
		copy(strf[16:], fcc)
		var fr [][]byte
		for range 10 {
			fr = append(fr, chunk("00dc", frame))
		}
		body := cat([]byte("AVI "), list("hdrl", list("strl", chunk("strh", strh), chunk("strf", strf))), list("movi", cat(fr...), tail))
		return chunk("RIFF", body)
	}
	run("avc1.avi", avi("avc1", []byte{0, 0, 2, 0, 0x65, 1, 2, 3}, nil))
	run("zeropad.avi", avi("XVID", []byte{0, 0, 1, 0xB6, 1, 2}, make([]byte, 16)))
	long := avi("XVID", []byte{0, 0, 1, 0xB6, 1, 2}, nil)
	binary.LittleEndian.PutUint32(long[4:], uint32(len(long))) // size off by 8
	run("riffsize.avi", long)

	sps := []byte{0, 0, 0, 1, 0x67, 1, 2, 0, 0, 0, 1, 0x65, 0x88}
	run("zeros.h264", cat(sps, make([]byte, 70000)))
	// NAL padding
	if err := checkNALs([]byte{0, 0, 0, 2, 0x65, 0x88, 0, 0}, 4, h264Slice); err != nil {
		t.Errorf("zero padding: %v", err)
	}

	// damage must still be reported
	if checkOBUs(make([]byte, 4096)) == nil || checkOBUs(cat([]byte{0x12, 0}, make([]byte, 4096))) == nil {
		t.Error("zero-filled AV1 frame accepted")
	}
	if err := checkOBUs([]byte{0x12, 0, 0, 0}); err != nil {
		t.Errorf("AV1 zero padding: %v", err)
	}
	if checkNALs(cat([]byte{0, 0, 0, 2, 0x65, 0x88}, make([]byte, 4096)), 4, h264Slice) == nil {
		t.Error("zero-filled gap accepted as padding")
	}
	head := avi("XVID", []byte{0, 0, 1, 0xB6, 1, 2}, nil)
	p := filepath.Join(t.TempDir(), "part.avi")
	if err := os.WriteFile(p, head[:len(head)-30], 0o600); err != nil {
		t.Fatal(err)
	}
	for _, reason := range File(context.Background(), p).Reasons {
		if reason == "no video frames" {
			t.Error("frames before the cut were not counted")
		}
	}
	verdict(t, "cut.mp4", mp4(nil)[:40], Bad)
	cut := avi("XVID", []byte{0, 0, 1, 0xB6, 1, 2}, nil)
	verdict(t, "cut.avi", cut[:len(cut)-9], Bad)
	verdict(t, "zerorun.h264", cat(sps, make([]byte, 70000), sps), OK) // zeros before a start code are legal padding
	if checkNALs([]byte{0, 0, 0, 9, 0x65, 0x88}, 4, h264Slice) == nil {
		t.Error("overrunning NAL accepted")
	}
}

// A seek also fails when the disk or mount does, which says nothing about the file.
func TestFailedSeek(t *testing.T) {
	for errno, want := range map[syscall.Errno]bool{
		syscall.EIO: true, syscall.ENOTCONN: true, syscall.ESTALE: true,
		syscall.EINVAL: false, syscall.EOVERFLOW: false,
	} {
		err := fmt.Errorf("segment: %w", &fs.PathError{Op: "seek", Path: "a.mkv", Err: errno})
		if ioFailure(err) != want {
			t.Errorf("%v: ioFailure is %v", errno, !want)
		}
	}
	// Offsets too large to add stay damage, whatever this system calls them.
	p := filepath.Join(t.TempDir(), "a")
	if err := os.WriteFile(p, []byte("ab"), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.Seek(1, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	for _, whence := range []int{io.SeekCurrent, io.SeekEnd} {
		if _, err := f.Seek(math.MaxInt64, whence); err == nil || ioFailure(err) {
			t.Errorf("whence %d: %v", whence, err)
		}
	}
}
