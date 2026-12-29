package main

import (
	"context"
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
	"time"

	"github.com/lightningdocfd/holyarrs-integrity/check"
)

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

// A folder swapped after the results were last read is not saved over, however late the swap.
func TestSaveKeepsToTheFolderRead(t *testing.T) {
	for _, other := range []string{"another folder", "no folder", "a file"} {
		t.Run(other, func(t *testing.T) {
			media, data, _, env := scannedTwice(t)
			s := env()
			move(t, data, data+".read")
			if other == "another folder" {
				if err := os.Mkdir(data, 0o700); err != nil {
					t.Fatal(err)
				}
				write(t, filepath.Join(data, resultsName), "kept\n")
			}
			if other == "a file" {
				write(t, data, "")
				if err := s.reload(); !errors.Is(err, errNoFolder) {
					t.Errorf("reload: %v", err)
				}
			}
			s.records = map[string]record{}
			if err := s.save(); !errors.Is(err, errNoFolder) {
				t.Errorf("error %v", err)
			}
			if got, _ := os.ReadFile(filepath.Join(data, resultsName)); other == "another folder" && string(got) != "kept\n" {
				t.Errorf("saved over: %q", got)
			}
			storedFiles(t, media, data+".read")
		})
	}
}

// A check that could not be stored while the folder was away does not leave its warning behind.
func TestAwayWarningClearsAfterFailedKeep(t *testing.T) {
	_, data, host, env := scannedTwice(t)
	s := env()
	ctx := context.Background()
	move(t, data, data+".away")
	s.saveAll(ctx)
	s.keep(ctx, record{Result: check.Result{Path: "/x", Status: check.OK}})
	move(t, data+".away", data)
	if err := os.Mkdir(filepath.Join(data, reportName+".new"), 0o700); err != nil {
		t.Fatal(err)
	}
	s.saveAll(ctx)
	if w := host.lastWidget(); strings.Contains(w, "cannot be reached") {
		t.Errorf("widget: %s", w)
	}
}

// So does a read that was waiting for the folder to return.
func TestPageSaysNotReadAfterAwayAtStart(t *testing.T) {
	_, data, _, env := scannedTwice(t)
	move(t, data, data+".away")
	s := env()
	ctx := context.Background()
	s.saveAll(ctx)
	move(t, data+".away", data)
	var page string
	onRead(t, func() { page = string(s.pageFile("index.html").Body) })
	s.saveAll(ctx)
	if !strings.Contains(page, "not read yet") || strings.Contains(page, "cannot be reached") {
		t.Errorf("page during the read: %s", page)
	}
}

// A second folder whose results cannot be read gets the warning that says so, not the one for a read under way.
func TestWarningAfterAnotherUnreadableFolder(t *testing.T) {
	_, data, host, env := scannedTwice(t)
	failReads(t, "")
	s := env()
	ctx := context.Background()
	s.saveAll(ctx)
	otherFolder(t, data, ".first")
	write(t, filepath.Join(data, resultsName), "")
	s.saveAll(ctx)
	const want = "Stored results cannot be read, so alerts wait"
	if w := host.lastWidget(); !strings.Contains(w, want) {
		t.Errorf("widget: %s", w)
	}
	if page := string(s.pageFile("index.html").Body); !strings.Contains(page, want) {
		t.Errorf("page: %s", page)
	}
}

// While another folder is read, the page does not say what was wrong with the one before.
func TestPageDuringReadOfAnotherUnreadableFolder(t *testing.T) {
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
	otherFolder(t, data, ".first")
	var page string
	onRead(t, func() { page = string(s.pageFile("index.html").Body) })
	s.saveAll(ctx)
	if !strings.Contains(page, "not read yet") || strings.Contains(page, "renamed") {
		t.Errorf("page during the read: %s", page)
	}
}
