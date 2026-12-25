package check

import (
	"context"
	"errors"
	"io"
	"os"

	"github.com/gravity-zero/mkvgo/mkv"
	"github.com/gravity-zero/mkvgo/mkv/reader"
)

func checkMKV(ctx context.Context, f *os.File, r *Result) {
	c, err := reader.OpenWithFS(ctx, f.Name(), mkv.FSFrom(nil), reader.WithoutAttachmentData())
	if err != nil {
		if ioFailure(err) {
			r.unknown("read: %v", err)
		} else {
			r.bad("cannot parse: %v", err)
		}
		return
	}
	if c.ResyncedBytes > 0 {
		r.bad("%d unreadable bytes between elements", c.ResyncedBytes)
	}
	br, err := reader.NewBlockReader(f, c.Info.TimecodeScale)
	if err != nil {
		if ioFailure(err) {
			r.unknown("read: %v", err)
		} else {
			r.bad("clusters unreadable: %v", err)
		}
		return
	}
	br.SetKnownTracks(c.Tracks)

	type video struct {
		check  func([]byte) error
		prefix []byte
	}
	videos := map[uint64]video{}
	for _, t := range c.Tracks {
		if t.Type != mkv.VideoTrack {
			continue
		}
		r.Codec = t.Codec
		v := video{check: frameChecker(t.Codec, t.CodecPrivate)}
		switch t.Compression {
		case mkv.CompressionNone:
		case mkv.CompressionHeaderStrip:
			v.prefix = t.HeaderStripping
		default:
			v.check = nil
		}
		if v.check == nil {
			r.note("no frame check for %s on track %d", t.Codec, t.ID)
		}
		videos[t.ID] = v
	}
	if len(videos) == 0 {
		r.bad("no video track")
		return
	}

	var lastMs, badFrames, frames int64
	var firstErr error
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
			if ioFailure(err) {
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
		lastMs = max(lastMs, blk.Timecode+blk.Duration)
		v, ok := videos[blk.TrackNumber]
		if !ok {
			continue
		}
		frames++
		if v.check == nil {
			continue
		}
		data := blk.Data
		if len(v.prefix) > 0 {
			buf = append(append(buf[:0], v.prefix...), data...)
			data = buf
		}
		if err := v.check(data); err != nil {
			badFrames++
			if firstErr == nil {
				firstErr = err
				r.note("first broken frame at %d s", blk.Timecode/1000)
			}
		}
	}
	if badFrames > 0 {
		r.bad("%d of %d video frames are broken: %v", badFrames, frames, firstErr)
	}
	if frames == 0 {
		r.bad("no video frames")
	}
	if reachedEnd {
		checkDuration(r, float64(lastMs)/1000, float64(c.DurationMs)/1000)
	}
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
