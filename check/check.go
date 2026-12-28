// Package check judges a video file's structure without decoding its pictures.
package check

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// Status is a verdict; Unknown means the file could not be judged and must not be treated as bad.
type Status string

const (
	OK      Status = "ok"
	Bad     Status = "bad"
	Unknown Status = "unknown"
)

// Result is the verdict for one file.
type Result struct {
	Path    string   `json:"path"`
	Size    int64    `json:"size"`
	Format  string   `json:"format"`
	Codec   string   `json:"codec,omitempty"`
	Status  Status   `json:"status"`
	Reasons []string `json:"reasons,omitempty"`
	Notes   []string `json:"notes,omitempty"`
}

// clip shortens text taken from a file, which may be of any length.
func clip(s string) string {
	if len(s) > 500 {
		return strings.ToValidUTF8(s[:500], "") + "…"
	}
	return s
}

func (r *Result) bad(format string, a ...any) {
	r.Status = Bad
	if len(r.Reasons) < 8 {
		r.Reasons = append(r.Reasons, clip(fmt.Sprintf(format, a...)))
	}
}

func (r *Result) note(format string, a ...any) {
	if len(r.Notes) < 8 {
		r.Notes = append(r.Notes, clip(fmt.Sprintf(format, a...)))
	}
}

func (r *Result) unknown(format string, a ...any) {
	if r.Status != Bad {
		r.Status = Unknown
	}
	r.note(format, a...)
}

// ioFailure reports whether err is the disk or mount failing rather than the file being wrong.
func ioFailure(err error) bool {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		// A file that points outside itself fails a seek too: EINVAL, or on macOS EOVERFLOW
		// when a relative offset passes the largest one.
		return pe.Op != "seek" || !errors.Is(pe.Err, syscall.EINVAL) && !errors.Is(pe.Err, syscall.EOVERFLOW)
	}
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// recovered turns a checker crash into a note and keeps a verdict already reached.
func (r *Result) recovered() {
	if p := recover(); p != nil {
		r.unknown("checker failed: %v", p)
	}
}

// otherFormat names a playable format that sometimes carries the wrong file extension.
func otherFormat(b []byte) string {
	at := func(i int, s string) bool { return len(b) >= i+len(s) && string(b[i:i+len(s)]) == s }
	switch {
	case at(0, "G") && at(188, "G") && at(376, "G"), at(4, "G") && at(196, "G") && at(388, "G"):
		return "MPEG transport stream"
	case at(0, "\x00\x00\x01\xba"), at(0, "\x00\x00\x01\xb3"):
		return "MPEG"
	case at(0, "\x00\x00\x01\xb0"), at(0, "\x00\x00\x01\x00"), at(0, "\x00\x00\x01\x20"):
		return "raw MPEG-4"
	case at(0, "\x30\x26\xb2\x75\x8e\x66\xcf\x11"):
		return "WMV"
	case at(0, "FLV\x01"):
		return "FLV"
	case at(0, "OggS"):
		return "Ogg"
	case at(0, ".RMF"):
		return "RealMedia"
	}
	return ""
}

// isMP4Box reports whether name can open an MP4 or QuickTime file.
func isMP4Box(name string) bool {
	switch name {
	case "ftyp", "moov", "mdat", "wide", "free", "skip", "pnot", "PICT", "prfl", "junk", "uuid", "pdin", "meta",
		"styp", "moof", "sidx", "ssix", "emsg", "prft":
		return true
	}
	return false
}

// File checks one file.
func File(ctx context.Context, path string) (res Result) {
	res = Result{Path: path, Status: OK}
	defer res.recovered()
	defer func() { res.Codec = clip(res.Codec) }()
	f, err := os.Open(path)
	if err != nil {
		res.unknown("open: %v", err)
		return res
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		res.unknown("not a readable regular file")
		return res
	}
	res.Size = st.Size()
	head := make([]byte, 400)
	n, err := f.ReadAt(head, 0)
	if err != nil && !errors.Is(err, io.EOF) {
		res.unknown("read: %v", err)
		return res
	}
	head = head[:n]
	ext := strings.ToLower(filepath.Ext(path))
	switch {
	case bytes.HasPrefix(head, []byte{0x1A, 0x45, 0xDF, 0xA3}):
		res.Format = "matroska"
		checkMKV(ctx, f, &res)
	case n >= 12 && isMP4Box(string(head[4:8])):
		res.Format = "mp4"
		checkMP4(ctx, f, &res)
	case n >= 12 && string(head[:4]) == "RIFF" && string(head[8:12]) == "AVI ":
		res.Format = "avi"
		checkAVI(ctx, f, &res)
	case bytes.HasPrefix(head, []byte("DKIF")):
		res.Format = "ivf"
		checkIVF(ctx, f, &res)
	case ext == ".264" || ext == ".h264" || ext == ".avc":
		res.Format, res.Codec = "annexb", "h264"
		checkAnnexB(ctx, f, &res)
	case ext == ".265" || ext == ".h265" || ext == ".hevc":
		res.Format, res.Codec = "annexb", "hevc"
		checkAnnexB(ctx, f, &res)
	case ext == ".mkv" || ext == ".webm" || ext == ".mp4" || ext == ".m4v" || ext == ".mov" || ext == ".avi" || ext == ".ivf":
		if other := otherFormat(head); other != "" {
			res.unknown("this is a %s file named %s, which is not checked", other, ext)
			return res
		}
		res.bad("the header is not that of a %s file", ext[1:])
	default:
		res.unknown("unsupported format")
	}
	return res
}
