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
	restore := failReads(t, "")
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
	restore()
	s.saveAll(ctx)
	if s.stuck || s.unloaded {
		t.Errorf("once read: stuck %v, unloaded %v", s.stuck, s.unloaded)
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
	s.found = map[string]fs.FileInfo{"/read/\xff.mkv": nil}
	s.keyGone = forgets(nil, []string{"/read"}, []string{"/away"}, true)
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
	data, host, shows := t.TempDir(), newRecorder(t), t.TempDir()
	film := filepath.Join(media, "am\xe9lie.h264")
	// Each pass starts afresh, reading the alert list and the stored results as a restart does.
	folders := map[string]string{"movies": link, "tv": shows}
	start := func() *scanner {
		return testScanner(t, map[string]string{"HOLYARRS_PLUGIN_DATA": data, "HOLYARRS_PLUGIN_TARGET": host.url}, folders)
	}
	pass := func(alerts int, when string) {
		t.Helper()
		s := start()
		if _, err := s.pass(context.Background()); err != nil {
			t.Fatal(err)
		}
		if _, got := host.sent(); len(got) != alerts {
			t.Fatalf("%s: %d alerts, want %d: %q", when, len(got), alerts, got)
		}
	}
	// The list is only written for a new alert, so most steps bring one along in the other folder.
	another := func(name string) { write(t, filepath.Join(shows, name), "not a video") }
	stamp := time.Now().Add(-time.Hour).Truncate(time.Second)
	put := func(content string, at time.Time) {
		t.Helper()
		write(t, film, content)
		if err := os.Chtimes(film, at, at); err != nil {
			t.Fatal(err)
		}
	}
	put("not a video", stamp)
	pass(1, "found")
	away := filepath.Join(base, "away")
	if err := os.Rename(film, away); err != nil { // as an unmounted drive leaves it: there, and empty
		t.Fatal(err)
	}
	another("a.mkv")
	pass(2, "folder away")
	if err := os.Rename(away, film); err != nil {
		t.Fatal(err)
	}
	pass(2, "folder back")
	put("not a video", time.Now()) // too new to check
	another("b.mkv")
	pass(3, "being written")
	put("not a video", stamp)
	pass(3, "as before")
	// With the stored results lost, only the alert list still knows the file.
	lose := func() {
		t.Helper()
		if err := os.Remove(filepath.Join(data, resultsName)); err != nil {
			t.Fatal(err)
		}
	}
	lose()
	s := start()
	s.records[filepath.Join(shows, "new.mkv")] = badRecord(filepath.Join(shows, "new.mkv"))
	s.publish(context.Background())            // before any scan, so nothing can be called gone
	pass(4, "announced before the first scan") // new.mkv
	lose()
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	another("link.mkv")
	pass(5, "link missing")
	if err := os.Symlink(media, link); err != nil {
		t.Fatal(err)
	}
	pass(5, "link back")

	lose()
	folders["gone"] = filepath.Join(base, "nowhere") // a folder that cannot be located speaks for no other
	if err := os.Remove(film); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(media, "stays.h264"), goodStream) // so the folder is not taken to be away
	another("c.mkv")
	pass(6, "deleted")
	delete(folders, "gone")
	put("not a video", stamp)
	pass(7, "the same copy is back")
	put(goodStream, stamp.Add(time.Minute))
	another("d.mkv")
	pass(8, "replaced by a good copy")
	put("not a video", stamp)
	pass(9, "the damaged copy is back over the good one")

	lose()
	delete(folders, "tv")
	write(t, filepath.Join(media, "e.mkv"), "not a video")
	pass(10, "folder no longer approved")
	folders["tv"] = shows
	pass(11, "approved again")
}

// Names that differ only in bytes that are not UTF-8 share a place in the alert list, which must last
// until each of the files has been judged.
func TestAlertListKeepsSharedNameUntilAllAreChecked(t *testing.T) {
	host := newRecorder(t)
	data := t.TempDir()
	s := testScanner(t, map[string]string{"HOLYARRS_PLUGIN_DATA": data, "HOLYARRS_PLUGIN_TARGET": host.url}, map[string]string{"movies": t.TempDir()})
	healthy, waiting := "/m/\xe8.mkv", "/m/\xe9.mkv"
	if err := saveAlerted(filepath.Join(data, alertedName), map[string]int64{alertKey(waiting): 1}); err != nil {
		t.Fatal(err)
	}
	s.found = map[string]fs.FileInfo{healthy: nil, waiting: nil}
	s.keyGone = func(string) bool { return false }
	s.records[healthy] = record{Result: check.Result{Path: healthy, Status: check.OK}}
	s.records["/m/new.mkv"] = badRecord("/m/new.mkv")
	s.publish(context.Background())
	s.records[waiting] = badRecord(waiting)
	s.publish(context.Background())
	if _, alerts := host.sent(); len(alerts) != 1 {
		t.Errorf("%d alerts, want 1: %q", len(alerts), alerts)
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

// move renames a folder, to take it away or bring it back.
func move(t *testing.T, from, to string) {
	t.Helper()
	if err := os.Rename(from, to); err != nil {
		t.Fatal(err)
	}
}

// storedFiles fails the test unless the results file still has both of the files scanned.
func storedFiles(t *testing.T, media, data string) {
	t.Helper()
	got, err := os.ReadFile(filepath.Join(data, resultsName))
	for _, name := range []string{"a.mkv", "b.mkv"} {
		if !strings.Contains(string(got), filepath.Join(media, name)) {
			t.Errorf("stored results lost %s: %q %v", name, got, err)
		}
	}
}

// A data folder that is away is not one without results, and no reason to rename them.
func TestAwayDataFolderKeepsResults(t *testing.T) {
	for _, when := range []string{"at start", "while unreadable"} {
		t.Run(when, func(t *testing.T) {
			media, data, _, env := scannedTwice(t)
			away := data + ".away"
			var s *scanner
			if when == "at start" {
				move(t, data, away)
				s = env()
			} else {
				restore := failReads(t, "")
				s = env()
				move(t, data, away)
				restore()
			}
			s.retry = 0
			for range readTries + 2 {
				s.saveAll(context.Background())
			}
			if !s.unloaded || s.stuck || s.setAside != "" || s.resultsErr == nil {
				t.Errorf("unloaded %v, stuck %v, set aside %q, error %v", s.unloaded, s.stuck, s.setAside, s.resultsErr)
			}
			move(t, away, data)
			s.saveAll(context.Background())
			if s.unloaded || s.resultsErr != nil || len(s.records) != 2 {
				t.Errorf("after return: unloaded %v, error %v, %d records", s.unloaded, s.resultsErr, len(s.records))
			}
			storedFiles(t, media, data)
		})
	}
}

// A disk mounted over the empty folder seen until then has its results read, not replaced. So does one that
// drops and comes back.
func TestDataFolderThatChangesIsReadAgain(t *testing.T) {
	media, data, _, env := scannedTwice(t)
	disk := data + ".disk"
	move(t, data, disk)
	if err := os.Mkdir(data, 0o700); err != nil {
		t.Fatal(err)
	}
	s := env() // the empty mount point looks like a first run
	c := filepath.Join(media, "c.mkv")
	s.records[c] = record{Result: check.Result{Path: c, Status: check.Bad}}
	ctx := context.Background()
	s.saveAll(ctx)
	if got, err := os.ReadFile(filepath.Join(data, resultsName)); !strings.Contains(string(got), c) {
		t.Fatalf("first run not saved: %q %v", got, err)
	}
	empty := data + ".empty"
	for range 2 {
		move(t, data, empty) // mounted
		move(t, disk, data)
		s.saveAll(ctx)
		storedFiles(t, media, data)
		if got, _ := os.ReadFile(filepath.Join(data, resultsName)); !strings.Contains(string(got), c) || s.resultsErr != nil {
			t.Errorf("check made meanwhile lost: %q %v", got, s.resultsErr)
		}
		move(t, data, disk) // dropped
		move(t, empty, data)
		s.saveAll(ctx)
	}
}

// otherFolder puts an empty folder where the data folder was and returns where that one went.
func otherFolder(t *testing.T, data, as string) (away string) {
	t.Helper()
	away = data + as
	move(t, data, away)
	if err := os.Mkdir(data, 0o700); err != nil {
		t.Fatal(err)
	}
	return away
}

// Tries at one folder's file say nothing about another's, nor do tries while the folder goes away.
func TestFailedReadsBelongToOneFolder(t *testing.T) {
	_, data, _, env := scannedTwice(t)
	failReads(t, "")
	s := env()
	s.retry = 0
	ctx := context.Background()
	for range readTries - 1 {
		s.saveAll(ctx)
	}
	real := openResults
	openResults = func(path string) (io.ReadCloser, error) { // gone during the read
		move(t, data, data+".gone")
		defer func() { openResults = real }()
		return real(path)
	}
	s.saveAll(ctx)
	if s.readFails != readTries-1 || s.stuck {
		t.Errorf("a folder that went away counted: %d tries, stuck %v", s.readFails, s.stuck)
	}
	move(t, data+".gone", data)
	otherFolder(t, data, ".first")
	s.saveAll(ctx)
	if s.readFails != 1 || s.setAside != "" {
		t.Errorf("another folder: %d tries, set aside %q", s.readFails, s.setAside)
	}
}

// A folder that appears after the results were set aside is read like any other, not saved over.
func TestSetAsideThenAnotherFolder(t *testing.T) {
	media, data, _, env := scannedTwice(t)
	disk := data + ".disk"
	move(t, data, disk)
	if err := os.Mkdir(data, 0o700); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(data, resultsName), "")
	restore := failReads(t, "")
	s := env()
	s.retry = 0
	ctx := context.Background()
	for range readTries {
		s.saveAll(ctx)
	}
	if s.setAside == "" {
		t.Fatal("not set aside")
	}
	restore()
	move(t, data, data+".empty")
	move(t, disk, data)
	s.saveAll(ctx)
	storedFiles(t, media, data)
}

// What the folder that appears holds wins over an older check of the same file.
func TestNewerStoredResultWins(t *testing.T) {
	media, data, _, env := scannedTwice(t)
	s := env() // read from a folder with results
	a := filepath.Join(media, "a.mkv")
	old := s.records[a]
	old.ModTime, old.Checked = 1, old.Checked.Add(-time.Hour)
	s.records[a] = old
	stored, err := os.ReadFile(filepath.Join(data, resultsName))
	if err != nil {
		t.Fatal(err)
	}
	otherFolder(t, data, ".old")
	write(t, filepath.Join(data, resultsName), string(stored))
	s.saveAll(context.Background())
	if s.records[a].ModTime == 1 {
		t.Error("an older check replaced the stored one")
	}
	storedFiles(t, media, data)
}

// The widget says the folder is what is missing, not that the file will be renamed.
func TestAwayDataFolderWidget(t *testing.T) {
	_, data, host, env := scannedTwice(t)
	move(t, data, data+".away")
	env().saveAll(context.Background())
	if w := host.lastWidget(); !strings.Contains(w, "data folder cannot be reached") || strings.Contains(w, "renamed") {
		t.Errorf("widget: %s", w)
	}
}

// onRead runs f once, when the results file has just been opened.
func onRead(t *testing.T, f func()) {
	t.Helper()
	real := openResults
	t.Cleanup(func() { openResults = real })
	openResults = func(path string) (io.ReadCloser, error) {
		openResults = real
		r, err := real(path)
		f()
		return r, err
	}
}

// A disk mounted while the results are read is not saved over with what came from the folder beneath.
func TestFolderChangedDuringReadIsNotSavedOver(t *testing.T) {
	media, data, _, env := scannedTwice(t)
	disk := data + ".disk"
	move(t, data, disk)
	if err := os.Mkdir(data, 0o700); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(data, resultsName), "")
	restore := failReads(t, "")
	s := env()
	restore()
	onRead(t, func() {
		move(t, data, data+".empty")
		move(t, disk, data)
	})
	ctx := context.Background()
	s.saveAll(ctx)
	storedFiles(t, media, data)
	if !s.unloaded || s.readFails != 0 {
		t.Errorf("unloaded %v, %d tries", s.unloaded, s.readFails)
	}
	s.saveAll(ctx)
	storedFiles(t, media, data)
	if s.unloaded || len(s.records) != 2 {
		t.Errorf("then: unloaded %v, %d records", s.unloaded, len(s.records))
	}
}

// While a changed folder is read, the page says the results are not read, whatever was wrong before.
func TestPageSaysChangedFolderIsNotRead(t *testing.T) {
	for _, before := range []string{"nothing wrong", "folder away", "report not saved"} {
		t.Run(before, func(t *testing.T) {
			_, data, _, env := scannedTwice(t)
			s := env()
			ctx := context.Background()
			switch before {
			case "folder away":
				move(t, data, data+".away")
				s.saveAll(ctx)
				if err := os.Mkdir(data, 0o700); err != nil {
					t.Fatal(err)
				}
			case "report not saved":
				if err := os.Mkdir(filepath.Join(data, reportName+".new"), 0o700); err != nil {
					t.Fatal(err)
				}
				s.saveAll(ctx)
				otherFolder(t, data, ".old")
			default:
				otherFolder(t, data, ".old")
			}
			var page string
			onRead(t, func() { page = string(s.pageFile("index.html").Body) })
			s.saveAll(ctx)
			if !strings.Contains(page, "not read yet") {
				t.Errorf("page during the read: %s", page)
			}
		})
	}
}

// A read that finishes while the page is made does not leave it with neither the files nor the note.
func TestPageListAndNoteAreFromOneMoment(t *testing.T) {
	_, data, _, env := scannedTwice(t)
	restore := failReads(t, "")
	s := env()
	restore()
	known := filepath.Join(data, "known.mkv")
	s.records[known] = record{Result: check.Result{Path: known, Status: check.Bad}, Rules: rulesVersion}
	real := statFile
	t.Cleanup(func() { statFile = real })
	statFile = func(path string) (fs.FileInfo, error) { // the page looks at its files after taking the list
		statFile = real
		if err := s.reload(); err != nil {
			t.Error(err)
		}
		return real(path)
	}
	if page := string(s.pageFile("index.html").Body); !strings.Contains(page, "a.mkv") && !strings.Contains(page, "not read yet") {
		t.Errorf("page: %s", page)
	}
}

// The warning follows what is wrong now, though saving has failed all along.
func TestWarningFollowsTheCause(t *testing.T) {
	const gone, unread, unsaved = "data folder cannot be reached", "Stored results cannot be read", "Results cannot be saved"
	ctx := context.Background()
	warns := func(t *testing.T, host *recorder, want string) {
		t.Helper()
		if w := host.lastWidget(); !strings.Contains(w, want) {
			t.Errorf("want %q in widget: %s", want, w)
		}
	}
	// a folder where the new report goes stops saving, even for root
	block := func(t *testing.T, data string) {
		t.Helper()
		if err := os.Mkdir(filepath.Join(data, reportName+".new"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("unreadable, then away", func(t *testing.T) {
		_, data, host, env := scannedTwice(t)
		failReads(t, "")
		s := env()
		s.saveAll(ctx)
		warns(t, host, unread)
		move(t, data, data+".away")
		s.saveAll(ctx)
		warns(t, host, gone)
	})
	t.Run("not saved, then away, then back", func(t *testing.T) {
		_, data, host, env := scannedTwice(t)
		s := env()
		block(t, data)
		s.saveAll(ctx)
		warns(t, host, unsaved)
		move(t, data, data+".away")
		s.saveAll(ctx)
		warns(t, host, gone)
		move(t, data+".away", data)
		s.saveAll(ctx)
		warns(t, host, unsaved)
	})
}

// That one folder's file could not be renamed says nothing about another's.
func TestStuckBelongsToOneFolder(t *testing.T) {
	_, data, _, env := scannedTwice(t)
	failReads(t, "")
	real := renameResults
	t.Cleanup(func() { renameResults = real })
	renameResults = func(string, string) error { return errors.New("refused") }
	s := env()
	s.retry = 0
	ctx := context.Background()
	for range readTries {
		s.saveAll(ctx)
	}
	if !s.stuck {
		t.Fatal("not stuck")
	}
	otherFolder(t, data, ".first")
	write(t, filepath.Join(data, resultsName), "")
	s.saveAll(ctx)
	if s.stuck {
		t.Error("still stuck in another folder")
	}
}

// The tries that set a file aside do not count against the one started after it.
func TestTriesStartAnewAfterSetAside(t *testing.T) {
	_, data, _, env := scannedTwice(t)
	restore := failReads(t, "")
	s := env()
	s.retry = 0
	ctx := context.Background()
	for range readTries {
		s.saveAll(ctx)
	}
	restore()
	away := otherFolder(t, data, ".first")
	onRead(t, func() { // the first folder returns while the other is read
		move(t, data, data+".empty")
		move(t, away, data)
	})
	s.saveAll(ctx)
	failReads(t, "")
	s.saveAll(ctx)
	if _, err := os.Stat(filepath.Join(data, "results.unreadable-2.jsonl")); err == nil || s.readFails != 1 {
		t.Errorf("set aside again after %d tries", s.readFails)
	}
}
