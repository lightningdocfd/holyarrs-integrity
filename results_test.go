package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/lightningdocfd/holyarrs-integrity/check"
)

// scannedTwice leaves two damaged files, scanned, alerted and saved.
func scannedTwice(t *testing.T) (media, data string, host *recorder, env func() *scanner) {
	t.Helper()
	media, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	data, host = t.TempDir(), newRecorder(t)
	write(t, filepath.Join(media, "a.mkv"), "not a video")
	write(t, filepath.Join(media, "b.mkv"), "not a video")
	env = func() *scanner {
		return testScanner(t, map[string]string{"HOLYARRS_PLUGIN_DATA": data, "HOLYARRS_PLUGIN_TARGET": host.url}, map[string]string{"movies": media})
	}
	if _, err := env().pass(context.Background()); err != nil {
		t.Fatal(err)
	}
	return media, data, host, env
}

// failReads makes reading the results file fail, after giving what it is told to, until the returned call.
func failReads(t *testing.T, before string) (restore func()) {
	t.Helper()
	real := openResults
	restore = func() { openResults = real }
	t.Cleanup(restore)
	openResults = func(string) (io.ReadCloser, error) {
		return io.NopCloser(io.MultiReader(strings.NewReader(before), iotest.ErrReader(errors.New("bad sector")))), nil
	}
	return restore
}

// Results that stay unreadable are renamed, never replaced, and only after tries spread over time.
func TestResultsThatStayUnreadableAreSetAside(t *testing.T) {
	media, data, host, env := scannedTwice(t)
	results, first := filepath.Join(data, resultsName), filepath.Join(data, "results.unreadable.jsonl")
	stored, err := os.ReadFile(results)
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(os.WriteFile(first, []byte("from an earlier time"), 0o600), os.Remove(filepath.Join(data, alertedName))); err != nil {
		t.Fatal(err)
	}
	failReads(t, "")
	ctx := context.Background()
	s := env()
	for range 20 { // tries close together count as one
		s.saveAll(ctx)
	}
	s.readFailed = time.Now().Add(-s.retry * 3 / 4) // nor does one a little early
	s.saveAll(ctx)
	if s.readFails != 1 {
		t.Fatalf("%d tries counted, want 1", s.readFails)
	}
	if got, _ := os.ReadFile(results); string(got) != string(stored) || s.setAside != "" {
		t.Fatalf("set aside too early: %q %q", s.setAside, got)
	}
	if !strings.Contains(host.lastWidget(), "Stored results cannot be read") || strings.Contains(host.lastWidget(), unsavedNote) {
		t.Errorf("widget while unreadable: %s", host.lastWidget())
	}
	s.retry = 0
	for range 4 {
		s.saveAll(ctx)
	}
	if s.setAside != "" {
		t.Fatal("set aside after five tries")
	}
	if _, err := s.pass(ctx); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(data, "results.unreadable-2.jsonl")); string(got) != string(stored) {
		t.Errorf("set aside file: %q %v", got, err)
	}
	if got, _ := os.ReadFile(first); string(got) != "from an earlier time" {
		t.Errorf("an earlier file was overwritten: %q", got)
	}
	if got, _ := os.ReadFile(results); !strings.Contains(string(got), filepath.Join(media, "a.mkv")) {
		t.Errorf("new results: %q", got)
	}
	if _, alerts := host.sent(); len(alerts) != 2 {
		t.Errorf("%d alerts, want 2: %q", len(alerts), alerts)
	}
	if w := host.lastWidget(); !strings.Contains(w, "results.unreadable-2.jsonl") || strings.Contains(w, "cannot be read") || strings.Contains(w, unsavedNote) {
		t.Errorf("widget after: %s", w)
	}
}

// Once set aside, a disk that will not take the new file is what the widget says.
func TestSetAsideThenUnsavable(t *testing.T) {
	_, data, host, env := scannedTwice(t)
	failReads(t, "")
	ctx := context.Background()
	s := env()
	for range readTries - 1 {
		s.readFailed = s.readFailed.Add(-s.retry)
		s.saveAll(ctx)
	}
	blockWrites(t, data, resultsName)
	s.readFailed = s.readFailed.Add(-s.retry)
	s.saveAll(ctx)
	if w := host.lastWidget(); !strings.Contains(w, "results.unreadable.jsonl") || !strings.Contains(w, unsavedNote) || strings.Contains(w, "cannot be read") {
		t.Errorf("widget: %s", w)
	}
}

// A rename that is refused leaves the stored results alone and the alert held, and the widget says why.
func TestResultsThatCannotBeRenamed(t *testing.T) {
	_, data, host, env := scannedTwice(t)
	results := filepath.Join(data, resultsName)
	stored, err := os.ReadFile(results)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(data, alertedName)); err != nil {
		t.Fatal(err)
	}
	failReads(t, "")
	rename := renameResults
	t.Cleanup(func() { renameResults = rename })
	renameResults = func(string, string) error { return os.ErrPermission }
	ctx := context.Background()
	s := env()
	s.retry = 0
	for range 8 {
		s.saveAll(ctx)
		s.publish(ctx)
	}
	if got, _ := os.ReadFile(results); !strings.HasPrefix(string(got), string(stored)) {
		t.Errorf("stored results lost: %q", got)
	}
	if _, alerts := host.sent(); len(alerts) != 1 {
		t.Errorf("alerted: %q", alerts)
	}
	if w := host.lastWidget(); !strings.Contains(w, "cannot be read or renamed") {
		t.Errorf("widget: %s", w)
	}
}

// A file reported before is not reported again while it has not been checked since a fresh start, not even
// when its folder is away or its name is not UTF-8. One deleted from a folder that was read is forgotten.
func TestFreshStartDoesNotRepeatAlerts(t *testing.T) {
	host := newRecorder(t)
	data := t.TempDir()
	s := testScanner(t, map[string]string{"HOLYARRS_PLUGIN_DATA": data, "HOLYARRS_PLUGIN_TARGET": host.url}, map[string]string{"movies": t.TempDir()})
	seen := map[string]int64{"/away/a.mkv": 1, "/read/\uFFFD.mkv": 2, "/read/deleted.mkv": 3}
	if err := saveAlerted(filepath.Join(data, alertedName), seen); err != nil {
		t.Fatal(err)
	}
	s.gone = func(p string) bool { return strings.HasPrefix(p, "/read/") }
	s.records["/read/new.mkv"] = record{Result: check.Result{Path: "/read/new.mkv", Status: check.Bad}}
	s.publish(context.Background()) // a new file, so the alert list is written again
	b, err := os.ReadFile(filepath.Join(data, alertedName))
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]int64{}
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	want := map[string]int64{"/away/a.mkv": 1, "/read/\uFFFD.mkv": 2, "/read/new.mkv": 0}
	if !maps.Equal(got, want) {
		t.Errorf("alert list %v, want %v", got, want)
	}
}

// Lines read before a failure may be older than the stored ones, so they must not replace them.
func TestPartlyReadResultsDoNotCountAsNewer(t *testing.T) {
	media, _, _, env := scannedTwice(t)
	a := filepath.Join(media, "a.mkv")
	want := env().records[a].ModTime
	restore := failReads(t, `{"path":"`+a+`","mtime":1}`+"\n")
	s := env()
	if err := s.reload(); err == nil {
		t.Fatal("the failing read went unnoticed")
	}
	restore()
	if err := s.reload(); err != nil {
		t.Fatal(err)
	}
	if got := s.records[a].ModTime; got != want {
		t.Errorf("modification time %d, want the stored %d", got, want)
	}
}

// hungRead gives its text, then answers nothing until release is closed.
type hungRead struct {
	text    io.Reader
	hung    chan<- struct{}
	release <-chan struct{}
}

func (h *hungRead) Read(p []byte) (int, error) {
	if n, _ := h.text.Read(p); n > 0 {
		return n, nil
	}
	h.hung <- struct{}{}
	<-h.release
	return 0, io.EOF
}

// A read that hangs keeps neither the page waiting nor a second reload running beside it, and what is
// judged or deleted meanwhile is not undone by the stored results.
func TestHungReadDoesNotBlockThePage(t *testing.T) {
	restore := failReads(t, "")
	s := testScanner(t, map[string]string{}, map[string]string{"movies": t.TempDir()})
	restore()
	s.records["/known"] = record{Result: check.Result{Path: "/known", Status: check.Bad}, ModTime: 3, Rules: rulesVersion}

	line := func(p string) string { return `{"path":"` + p + `","mtime":1}` + "\n" }
	hung, release := make(chan struct{}, 2), make(chan struct{})
	var opened atomic.Int32
	openResults = func(string) (io.ReadCloser, error) {
		opened.Add(1)
		text := strings.NewReader(line("/stored") + line("/judged") + line("/deleted"))
		return io.NopCloser(&hungRead{text, hung, release}), nil
	}
	s.gone = func(p string) bool { return p == "/deleted" }

	done := make(chan error, 2)
	free := sync.OnceFunc(func() { close(release) })
	t.Cleanup(free)
	reload := func() { // as saveAll does, with s.mu held
		s.mu.Lock()
		defer s.mu.Unlock()
		done <- s.reload()
	}
	go reload()
	<-hung

	const unread = "not read yet"
	page := func() string {
		body := make(chan string, 1)
		go func() { body <- string(s.pageFile("index.html").Body) }()
		select {
		case b := <-body:
			return b
		case <-time.After(2 * time.Second):
			t.Fatal("the page is blocked by the read")
			return ""
		}
	}
	if b := page(); !strings.Contains(b, "/known") || !strings.Contains(b, unread) || strings.Contains(b, "/stored") {
		t.Errorf("page during the read: %s", b)
	}
	if !s.recMu.TryLock() {
		t.Fatal("the read holds the records' lock")
	}
	s.records["/judged"] = record{ModTime: 2}
	s.recMu.Unlock()

	go func() { done <- s.reload() }() // without s.mu, so only reload's own lock holds it back
	select {
	case <-hung:
		t.Error("a second reload read beside the first")
	case <-time.After(100 * time.Millisecond): // time for it to get as far as it can
	}

	s.recMu.RLock() // the page is reading, so the merge must wait
	free()
	select {
	case err := <-done:
		done <- err
		t.Error("merged while the page was reading")
	case <-time.After(100 * time.Millisecond):
	}
	if _, early := s.records["/stored"]; early {
		t.Error("the records changed under the page's lock")
	}
	s.recMu.RUnlock()
	for range 2 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	got := map[string]int64{}
	for p, r := range s.records {
		got[p] = r.ModTime
	}
	if want := map[string]int64{"/stored": 1, "/judged": 2, "/known": 3}; !maps.Equal(got, want) || s.unloaded || opened.Load() != 1 {
		t.Errorf("records %v, want %v; unloaded %v; %d reads", got, want, s.unloaded, opened.Load())
	}
	if strings.Contains(page(), unread) {
		t.Error("the page still says the results are not read")
	}
}
