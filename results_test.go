package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"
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
	found := map[string]fs.FileInfo{"/read/\xff.mkv": nil}
	s.keyGone = forgets(byAlertKey(found), []string{"/read"}, []string{"/away"}, true)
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

// A name that is not UTF-8 is forgotten once its file is deleted, so the same copy coming back is announced.
// Until then it is kept, also while its folder is away, and alert lists from before still match.
func TestAlertListForgetsDeletedNonUTF8Names(t *testing.T) {
	// The folder is a link to a name that is not UTF-8 either, so folders must be compared as the list keeps them.
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	media, link := filepath.Join(base, "films\xff"), filepath.Join(base, "movies")
	if err := os.Mkdir(media, 0o700); err != nil {
		t.Skipf("this filesystem takes only UTF-8 names: %v", err)
	}
	if err := os.Symlink(media, link); err != nil {
		t.Fatal(err)
	}
	data, host := t.TempDir(), newRecorder(t)
	film := filepath.Join(media, "am\xe9lie.mkv")
	// Each pass starts afresh, reading the alert list and the stored results as a restart does.
	pass := func(alerts int, when string) {
		t.Helper()
		s := testScanner(t, map[string]string{"HOLYARRS_PLUGIN_DATA": data, "HOLYARRS_PLUGIN_TARGET": host.url}, map[string]string{"movies": link})
		if _, err := s.pass(context.Background()); err != nil {
			t.Fatal(err)
		}
		if _, got := host.sent(); len(got) != alerts {
			t.Fatalf("%s: %d alerts, want %d: %q", when, len(got), alerts, got)
		}
	}
	write(t, film, "not a video")
	info, err := os.Stat(film)
	if err != nil {
		t.Fatal(err)
	}
	pass(1, "found")
	pass(1, "unchanged")
	away := filepath.Join(base, "away.mkv")
	if err := os.Rename(film, away); err != nil { // as an unmounted drive leaves it: there, and empty
		t.Fatal(err)
	}
	write(t, filepath.Join(base, "other.mkv"), "not a video")
	pass(1, "folder away")
	if err := os.Rename(away, film); err != nil {
		t.Fatal(err)
	}
	pass(1, "folder back")
	if err := os.Remove(film); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(media, "other.mkv"), "not a video") // a new alert writes the list again
	pass(2, "deleted")
	write(t, film, "not a video")
	if err := os.Chtimes(film, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	pass(3, "the same copy is back")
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
