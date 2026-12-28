package main

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"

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
	for range 3 * readTries { // tries close together count as one
		s.saveAll(ctx)
	}
	if got, _ := os.ReadFile(results); string(got) != string(stored) || s.setAside != "" {
		t.Fatalf("set aside too early: %q %q", s.setAside, got)
	}
	if !strings.Contains(host.lastWidget(), "Stored results cannot be read") || strings.Contains(host.lastWidget(), unsavedNote) {
		t.Errorf("widget while unreadable: %s", host.lastWidget())
	}
	s.retry = 0
	for range readTries - 2 {
		s.saveAll(ctx)
	}
	if s.setAside != "" {
		t.Fatalf("set aside after %d tries", readTries-1)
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

// A file reported before is not reported again because it has not been checked since the fresh start.
func TestFreshStartDoesNotRepeatAlerts(t *testing.T) {
	media, _, host, env := scannedTwice(t)
	ctx := context.Background()
	s := env()
	b := filepath.Join(media, "b.mkv")
	later := s.records[b]
	delete(s.records, b)
	c := filepath.Join(media, "c.mkv")
	s.records[c] = record{Result: check.Result{Path: c, Status: check.Bad}}
	s.publish(ctx) // a new file, so the alert list is written again
	s.records[b] = later
	s.publish(ctx)
	if _, alerts := host.sent(); len(alerts) != 2 {
		t.Errorf("%d alerts, want 2: %q", len(alerts), alerts)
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
