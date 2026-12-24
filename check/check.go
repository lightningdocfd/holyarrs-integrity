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

func (r *Result) bad(format string, a ...any) {
	r.Status = Bad
	if len(r.Reasons) < 8 {
		r.Reasons = append(r.Reasons, fmt.Sprintf(format, a...))
	}
}

func (r *Result) note(format string, a ...any) {
	if len(r.Notes) < 8 {
		r.Notes = append(r.Notes, fmt.Sprintf(format, a...))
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
	return errors.As(err, &pe) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// isMP4Box reports whether name can open an MP4 or QuickTime file.
func isMP4Box(name string) bool {
	switch name {
	case "ftyp", "moov", "mdat", "wide", "free", "skip":
		return true
	}
	return false
}

// File checks one file.
func File(ctx context.Context, path string) (res Result) {
	res = Result{Path: path, Status: OK}
	defer func() {
		if p := recover(); p != nil {
			res.Status = Unknown
			res.note("checker failed: %v", p)
		}
	}()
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
	head := make([]byte, 12)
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
	case n == 12 && isMP4Box(string(head[4:8])):
		res.Format = "mp4"
		checkMP4(ctx, f, &res)
	case n == 12 && string(head[:4]) == "RIFF" && string(head[8:]) == "AVI ":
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
		res.bad("the header is not that of a %s file", ext[1:])
	default:
		res.unknown("unsupported format")
	}
	return res
}
