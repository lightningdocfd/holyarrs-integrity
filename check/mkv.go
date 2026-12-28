package check

import (
	"context"
	"errors"
	"io"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/gravity-zero/mkvgo/mkv"
	"github.com/gravity-zero/mkvgo/mkv/reader"
)

var statedSize = regexp.MustCompile(`(?:invalid block data size|element size) (\d+)`)

// readerLimit reports whether the MKV reader refused an item that is over its own limits but fits in the file.
func readerLimit(err error, size int64) bool {
	m := statedSize.FindStringSubmatch(err.Error())
	if m == nil {
		return strings.Contains(err.Error(), "in-memory metadata exceeds")
	}
	n, bad := strconv.ParseInt(m[1], 10, 64)
	return bad == nil && n <= size
}

const (
	// indexLimit is the most index and tag data read from one MKV. Real files need far less before their
	// tracks are known, and nothing after them is used. Some of it takes 200 times its size once read, which
	// could use up the plugin's memory.
	indexLimit = 1 << 20

	maxTracks = 1000 // tracks one file may hold, and unknown ones its blocks may name

	// maxStuck is how many stalled index loads may give up their turn. Each still holds its memory, so
	// without a limit a row of crafted files on a dying disk could use it all up.
	maxStuck = 1
)

// maxEmpty is the most empty frames walked. Nine bytes can claim 256 of them, so a small file could take hours.
// This many take a second or two, and are three days of video at 30 frames a second. A test lowers it.
var maxEmpty int64 = 1 << 23

var (
	errIndexTooLarge = errors.New("index is too large to load")
	errStrays        = errors.New("blocks name too many tracks that do not exist")

	loading    = make(chan struct{}, 1)        // one index at a time unless one stalls, as a crafted one takes much memory
	stuck      = make(chan struct{}, maxStuck) // loads that gave up their turn and have not returned
	stallAfter = time.Minute                   // an index is at most indexLimit bytes, so longer means a hung or very slow disk
)

// mediaFile is what checkMKV reads; tests stand in one that fails.
type mediaFile interface {
	io.ReadSeeker
	io.ReaderAt
	Name() string
}

// source remembers the first real failure to read or seek. The MKV reader ignores some, reads on from the
// wrong place and reports damage the file does not have.
type source struct {
	f      mediaFile
	failed error
}

func (s *source) keep(err error) {
	if s.failed == nil && err != nil && !errors.Is(err, io.EOF) && ioFailure(err) {
		s.failed = err
	}
}

func (s *source) Read(p []byte) (int, error) {
	n, err := s.f.Read(p)
	s.keep(err)
	return n, err
}

func (s *source) ReadAt(p []byte, off int64) (int, error) {
	n, err := s.f.ReadAt(p, off)
	s.keep(err)
	return n, err
}

func (s *source) Seek(offset int64, whence int) (int64, error) {
	n, err := s.f.Seek(offset, whence)
	s.keep(err)
	return n, err
}

// verdict makes the result unknown after a failure, as nothing found by reading the file can be trusted.
// What was found is kept as notes.
func (s *source) verdict(r *Result) {
	if s.failed == nil {
		return
	}
	notes := append([]string{clip("read: " + s.failed.Error())}, append(r.Reasons, r.Notes...)...)
	r.Status, r.Reasons, r.Notes = Unknown, nil, notes[:min(len(notes), 8)]
}

// loadIndex runs load when it is its turn, and stops waiting for the turn when ctx ends. A blocked file
// read cannot be interrupted, so a load that stalls gives its turn to the next one instead.
func loadIndex(ctx context.Context, load func() (*mkv.Container, error)) (*mkv.Container, error) {
	select {
	case loading <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	done, released := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(released)
		select {
		case <-done:
		case <-time.After(stallAfter):
			select {
			case stuck <- struct{}{}:
				<-loading
				<-done
				<-stuck
				return
			case <-done:
			}
		}
		<-loading
	}()
	defer func() { // deferred, as File recovers a panic, which must not keep the turn
		close(done)
		<-released
	}()
	return load()
}

// indexReader shows the MKV reader the end of the file once it has read indexLimit bytes. The reader
// then returns what it has, and the walk over the blocks judges the rest.
type indexReader struct {
	f    *source // not embedded, as the reader goes around Read when it finds ReadAt
	left int
}

func (i *indexReader) Read(p []byte) (int, error) {
	if len(p) < 2 || len(p) > 7 { // else the rest of a number already begun, which must not look cut off
		if i.left <= 0 {
			return 0, io.EOF
		}
		p = p[:min(len(p), i.left)]
	}
	n, err := i.f.Read(p)
	i.left -= n
	return n, err
}

func (i *indexReader) Seek(offset int64, whence int) (int64, error) { return i.f.Seek(offset, whence) }

// walkReader ends a walk that was stopped, or that meets blocks of ever more unknown tracks, which the
// block reader counts one by one without returning.
type walkReader struct {
	ctx context.Context
	f   *source
	br  *reader.BlockReader
}

func (w *walkReader) Read(p []byte) (int, error) {
	if err := w.ctx.Err(); err != nil {
		return 0, err
	}
	if w.br != nil && len(w.br.UndeclaredBlocks()) > maxTracks {
		return 0, errStrays
	}
	return w.f.Read(p)
}

func (w *walkReader) Seek(offset int64, whence int) (int64, error) { return w.f.Seek(offset, whence) }

func checkMKV(ctx context.Context, f mediaFile, r *Result) {
	src := &source{f: f}
	defer src.verdict(r)
	in := &indexReader{f: src, left: indexLimit}
	c, err := loadIndex(ctx, func() (*mkv.Container, error) {
		return reader.Read(ctx, in, f.Name(), reader.WithoutAttachmentData())
	})
	if in.left <= 0 && (err != nil || len(c.Tracks) == 0) || err == nil && len(c.Tracks) > maxTracks {
		r.unknown("%v", errIndexTooLarge)
		return
	}
	if err != nil {
		if ioFailure(err) || readerLimit(err, r.Size) {
			r.unknown("read: %v", err)
		} else {
			r.bad("cannot parse: %v", err)
		}
		return
	}
	c.Cues, c.Tags, c.Chapters, c.Attachments = nil, nil, nil, nil // not used, and large in some files
	if c.ResyncedBytes > 0 {
		r.bad("%d unreadable bytes between elements", c.ResyncedBytes)
	}
	if _, err := src.Seek(0, io.SeekStart); err != nil {
		r.unknown("read: %v", err)
		return
	}
	walk := &walkReader{ctx: ctx, f: src}
	br, err := reader.NewBlockReader(walk, c.Info.TimecodeScale)
	if err != nil {
		if ioFailure(err) {
			r.unknown("read: %v", err)
		} else {
			r.bad("clusters unreadable: %v", err)
		}
		return
	}
	br.SetKnownTracks(c.Tracks)
	walk.br = br

	type video struct {
		check  func([]byte) error
		prefix []byte
		tally  tally

		blankSeen bool // whether blank holds the result for an empty frame
		blank     error
	}
	videos := map[uint64]*video{}
	for _, t := range c.Tracks {
		if t.Type != mkv.VideoTrack {
			continue
		}
		r.Codec = t.FFprobeCodecName()
		v := &video{}
		switch p := t.CodecPrivate; {
		case t.Codec == "vfw" && len(p) >= 20: // a BITMAPINFOHEADER, not the codec's own record
			r.Codec = fourccCodec(string(p[16:20]))
			v.check = frameChecker(r.Codec, nil)
		case t.Codec == "V_QUICKTIME" && len(p) >= 86 && int64(be.Uint32(p)) == int64(len(p)): // an MP4 sample entry
			r.Codec = ""
			if checks := mp4FrameCheckers(r, append(make([]byte, 8), p...)); len(checks) > 0 {
				v.check = checks[0]
			}
		case t.Codec == "V_QUICKTIME" && len(p) >= 8:
			r.Codec = fourccCodec(string(p[4:8]))
			v.check = frameChecker(r.Codec, nil)
		default:
			v.check = frameChecker(r.Codec, p)
		}
		switch t.Compression {
		case mkv.CompressionNone:
		case mkv.CompressionHeaderStrip:
			v.prefix = t.HeaderStripping
		default:
			v.check = nil
		}
		if t.Encryption != "" {
			v.check = nil
		}
		if v.check == nil {
			r.note("no frame check for %s on track %d", r.Codec, t.ID)
		}
		videos[t.ID] = v
	}
	if len(videos) == 0 {
		if len(c.Tracks) > 0 {
			r.unknown("no video track, so not judged")
		} else {
			r.bad("no tracks")
		}
		return
	}

	var lastMs, lastByte, frames, empty int64
	var buf []byte
	reachedEnd := true // false when the walk stopped with media still unread
	for {
		if ctx.Err() != nil {
			r.unknown("stopped")
			return
		}
		blk, err := br.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			if ioFailure(err) || readerLimit(err, r.Size) || errors.Is(err, errStrays) {
				for _, v := range videos {
					v.tally.reportBroken(r) // the other findings depend on the frames not read
				}
				r.unknown("read: %v", err)
				return
			}
			var damage *reader.DamageError
			switch {
			case errors.As(err, &damage): // readable media follows the damage
				reachedEnd = false
				r.bad("damaged from about %d s (byte %d): the file carries on past this point, so replace it", lastMs/1000, damage.Offset)
			case lastMs > 0 && errors.Is(err, io.ErrUnexpectedEOF):
				r.bad("file is cut off after %d s", lastMs/1000)
			default:
				r.bad("cannot read past %d s: %v", lastMs/1000, err)
			}
			break
		}
		if len(blk.Data) == 0 {
			if empty++; empty > maxEmpty {
				for _, v := range videos {
					v.tally.reportBroken(r)
				}
				// Not unknown, which would pass a file with damage hidden behind the empty frames.
				r.bad("over %d empty frames, so the rest of the file is not checked", maxEmpty)
				return
			}
		}
		lastMs, lastByte = max(lastMs, blk.Timecode+blk.Duration), max(lastByte, blk.DataOffset+blk.Size)
		v, ok := videos[blk.TrackNumber]
		if !ok {
			continue
		}
		frames++
		if v.check == nil {
			continue
		}
		data := blk.Data
		if len(v.prefix) > 0 && (len(data) > 0 || !v.blankSeen) {
			buf = append(append(buf[:0], v.prefix...), data...)
			data = buf
		}
		before := v.tally.broken
		if len(blk.Data) > 0 {
			v.tally.frame(v.check, data)
		} else { // all alike, and a long stripped header is slow to check millions of times
			if !v.blankSeen {
				v.blank, v.blankSeen = v.check(data), true
			}
			v.tally.count(v.blank, len(v.prefix))
		}
		if before == 0 && v.tally.broken == 1 {
			r.note("first broken frame at %d s", blk.Timecode/1000)
		}
	}
	for _, v := range videos {
		v.tally.report(r)
	}
	if frames == 0 {
		r.bad("no video frames")
	}
	if reachedEnd {
		if c.SegmentEnd == lastByte || c.SegmentEnd > lastByte && c.SegmentEnd <= r.Size && (c.SegmentEnd-lastByte <= 4096 || !blankAt(src, lastByte, c.SegmentEnd)) { // muxers may close with a few zeros
			if float64(c.DurationMs)*0.98 > float64(lastMs) {
				r.note("the declared length is %d s, but the file is complete at %d s", c.DurationMs/1000, lastMs/1000)
			}
			return
		}
		// Sizes over a terabyte were never filled in, and small mistakes are common.
		if missing := c.SegmentEnd - r.Size; missing > 1<<16 && missing < 1<<40 && (c.DurationMs <= 0 || float64(c.DurationMs-lastMs) > 2000) {
			r.bad("%d bytes are missing from the end (cut short)", missing)
			return
		}
		checkDuration(r, float64(lastMs)/1000, float64(c.DurationMs)/1000)
	}
}

// blankAt reports whether the bytes from off, up to 64 KB before end, are all zero.
func blankAt(f io.ReaderAt, off, end int64) bool {
	b := make([]byte, min(end-off, 1<<16))
	n, _ := f.ReadAt(b, off)
	return allZero(b[:n])
}

// checkDuration flags media that stops well before the length the header declares.
func checkDuration(r *Result, got, want float64) {
	if want <= 0 {
		r.note("no declared duration")
		return
	}
	if want-got > max(10, want*0.02) {
		r.bad("media ends at %.0f s of %.0f s", got, want)
	}
}
