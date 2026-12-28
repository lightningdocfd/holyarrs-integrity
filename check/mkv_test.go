package check

import (
	"context"
	"encoding/binary"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gravity-zero/mkvgo/mkv"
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

type panicContext struct{ context.Context }

func (panicContext) Err() error { panic("injected") }

func TestMKVPanicReleasesLoadingLock(t *testing.T) {
	p := filepath.Join(t.TempDir(), "a.mkv")
	if err := os.WriteFile(p, testMKV(), 0o600); err != nil {
		t.Fatal(err)
	}
	r := File(panicContext{context.Background()}, p)
	if r.Status != Unknown || !strings.Contains(strings.Join(r.Notes, "; "), "injected") {
		t.Fatalf("the panic was not recovered: %+v", r)
	}
	if len(loading) != 0 {
		<-loading // so later tests fail cleanly and do not hang
		t.Fatal("the loading turn is still held after a panic")
	}
}

// within fails the test when ch gives nothing in time.
func within[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(10 * time.Second):
		t.Fatal(what)
		panic("unreachable")
	}
}

// startLoad asks for a turn to run a load that lasts until release is called. started is closed once it
// has its turn.
func startLoad(t *testing.T) (started <-chan struct{}, release func()) {
	t.Helper()
	in, out, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		_, err := loadIndex(context.Background(), func() (*mkv.Container, error) {
			close(in)
			<-out // as a read from a dead mount
			return nil, nil
		})
		done <- err
	}()
	release = sync.OnceFunc(func() {
		close(out)
		within(t, done, "the load did not end")
	})
	t.Cleanup(release)
	return in, release
}

// checkTestMKV checks a good file in the background.
func checkTestMKV(ctx context.Context, t *testing.T) <-chan Result {
	t.Helper()
	p := filepath.Join(t.TempDir(), "a.mkv")
	if err := os.WriteFile(p, testMKV(), 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan Result, 1)
	go func() { done <- File(ctx, p) }()
	return done
}

func setStallAfter(t *testing.T, d time.Duration) {
	old := stallAfter
	stallAfter = d
	t.Cleanup(func() { stallAfter = old })
}

func noTurnsTaken(t *testing.T) {
	t.Helper()
	if len(loading) != 0 || len(stuck) != 0 {
		t.Errorf("%d turns and %d stuck loads left", len(loading), len(stuck))
	}
}

func TestMKVWaitForTurnIsCancellable(t *testing.T) {
	setStallAfter(t, time.Hour)
	started, release := startLoad(t)
	within(t, started, "no turn")
	ctx, cancel := context.WithCancel(context.Background())
	done := checkTestMKV(ctx, t)
	select {
	case r := <-done:
		t.Fatalf("did not wait for its turn: %+v", r)
	case <-time.After(50 * time.Millisecond):
	}
	cancel()
	r := within(t, done, "still waiting after cancellation")
	if r.Status != Unknown || !strings.Contains(strings.Join(r.Notes, "; "), "context canceled") {
		t.Errorf("%+v", r)
	}
	release()
	noTurnsTaken(t)
}

func TestMKVHungLoadGivesUpItsTurn(t *testing.T) {
	setStallAfter(t, 20*time.Millisecond)
	started, release := startLoad(t)
	within(t, started, "no turn")
	if r := within(t, checkTestMKV(context.Background(), t), "blocked behind a hung load"); r.Status != OK {
		t.Errorf("%+v", r)
	}
	release()
	noTurnsTaken(t)
}

func TestMKVStuckLoadsAreLimited(t *testing.T) {
	setStallAfter(t, 20*time.Millisecond)
	var releases []func()
	for range maxStuck + 1 {
		started, release := startLoad(t)
		within(t, started, "no turn")
		releases = append(releases, release)
	}
	done := checkTestMKV(context.Background(), t)
	select {
	case r := <-done:
		t.Fatalf("more than %d stuck loads gave up their turn: %+v", maxStuck, r)
	case <-time.After(300 * time.Millisecond):
	}
	releases[0]() // its place among the stuck goes to the other stalled load
	if r := within(t, done, "blocked after a stuck load returned"); r.Status != OK {
		t.Errorf("%+v", r)
	}
	for _, release := range releases {
		release()
	}
	noTurnsTaken(t)
}

func TestMKVLaterStalledLoadReturns(t *testing.T) {
	setStallAfter(t, 20*time.Millisecond)
	first, _ := startLoad(t)
	within(t, first, "no turn")
	second, release := startLoad(t)
	within(t, second, "no turn")
	time.Sleep(100 * time.Millisecond) // it stalls too, with no room among the stuck
	release()                          // must return while the first is still hung
}
