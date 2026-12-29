package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lightningdocfd/holyarrs-integrity/check"
)

func alertCount(h *recorder) int {
	_, alerts := h.sent()
	return len(alerts)
}

// What was alerted about while the data folder was away, or on the folder in its place, outlasts a restart.
func TestAlertListFollowsTheFolder(t *testing.T) {
	ctx := context.Background()
	t.Run("restart on the folder in its place", func(t *testing.T) {
		_, data, host, env := scannedTwice(t)
		s := env()
		s.publish(ctx)
		otherFolder(t, data, ".disk")
		if _, err := s.pass(ctx); err != nil {
			t.Fatal(err)
		}
		env().publish(ctx)
		if n := alertCount(host); n != 1 {
			t.Errorf("%d alerts, want 1", n)
		}
	})
	t.Run("restart after the folder returns", func(t *testing.T) {
		media, data, host, env := scannedTwice(t)
		s := env()
		s.publish(ctx)
		disk := otherFolder(t, data, ".disk")
		write(t, filepath.Join(media, "c.mkv"), "not a video")
		if _, err := s.pass(ctx); err != nil {
			t.Fatal(err)
		}
		move(t, data, data+".empty")
		move(t, disk, data)
		if _, err := s.pass(ctx); err != nil {
			t.Fatal(err)
		}
		env().publish(ctx)
		if n := alertCount(host); n != 2 {
			t.Errorf("%d alerts, want 2", n)
		}
	})
}

// The list is read while alerts wait, so that a folder that drops before one goes out does not lose it.
func TestAlertListReadWhileAlertsWait(t *testing.T) {
	_, data, host, env := scannedTwice(t)
	unblock := blockWrites(t, data, resultsName)
	s := env()
	ctx := context.Background()
	s.saveAll(ctx)
	s.publish(ctx)
	if s.resultsErr == nil {
		t.Fatal("alerts do not wait")
	}
	unblock()
	otherFolder(t, data, ".disk")
	s.saveAll(ctx)
	s.publish(ctx)
	if n := alertCount(host); n != 1 {
		t.Errorf("%d alerts, want 1", n)
	}
}

// refusingHost turns the first alerts down, each after running one of meanwhile, and keeps those it takes.
func refusingHost(t *testing.T, meanwhile ...func()) (url string, taken *[]string) {
	t.Helper()
	taken = new([]string)
	tries := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != hookBase+"notify" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if tries++; tries <= len(meanwhile) {
			meanwhile[tries-1]()
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		body, _ := io.ReadAll(r.Body)
		*taken = append(*taken, string(body))
	}))
	t.Cleanup(srv.Close)
	return srv.URL, taken
}

// A refused alert goes again even when the list that noted it could not be put right at the time.
func TestRefusedAlertIsNotLost(t *testing.T) {
	for _, fault := range []string{"folder away", "list not writable"} {
		t.Run(fault, func(t *testing.T) {
			media, data := t.TempDir(), t.TempDir()
			write(t, filepath.Join(media, "a.mkv"), "not a video")
			var mend func()
			url, taken := refusingHost(t, func() {
				if fault == "folder away" {
					move(t, data, data+".away")
					mend = func() { move(t, data+".away", data) }
				} else {
					mend = blockWrites(t, data, alertedName)
				}
			})
			s := testScanner(t, map[string]string{"HOLYARRS_PLUGIN_DATA": data, "HOLYARRS_PLUGIN_TARGET": url}, map[string]string{"movies": media})
			ctx := context.Background()
			s.pass(ctx)
			mend()
			for range 3 {
				s.pass(ctx)
			}
			if len(*taken) != 1 {
				t.Errorf("taken: %q", *taken)
			}
		})
	}
}

// Taking back a refused alert keeps the list of a disk mounted while the message was on its way.
func TestRefusedAlertKeepsAnotherList(t *testing.T) {
	media, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	data := t.TempDir()
	disk := data + ".disk"
	old := filepath.Join(media, "old.mkv")
	write(t, old, "not a video")
	info, err := os.Stat(old)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(disk, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := saveAlerted(disk, map[string]int64{old: info.ModTime().UnixNano()}); err != nil {
		t.Fatal(err)
	}
	url, taken := refusingHost(t, func() {
		move(t, data, data+".empty")
		move(t, disk, data)
	})
	s := testScanner(t, map[string]string{"HOLYARRS_PLUGIN_DATA": data, "HOLYARRS_PLUGIN_TARGET": url}, map[string]string{"movies": media})
	ctx := context.Background()
	s.pass(ctx)
	got, err := os.ReadFile(filepath.Join(data, alertedName))
	if !strings.Contains(string(got), old) {
		t.Errorf("list: %q %v", got, err)
	}
	s.pass(ctx)
	if len(*taken) != 0 {
		t.Errorf("alerted again: %q", *taken)
	}
}

// A list that reads as null is an empty one.
func TestNullAlertList(t *testing.T) {
	_, data, host, env := scannedTwice(t)
	s := env()
	ctx := context.Background()
	s.publish(ctx)
	write(t, filepath.Join(data, alertedName), "null")
	s.publish(ctx)
	if n := alertCount(host); n != 1 {
		t.Errorf("%d alerts, want 1", n)
	}
}

// A file replaced and alerted about while the folder was away is not alerted about again for the folder's
// older entry.
func TestAlertListInMemoryWins(t *testing.T) {
	media, data, host, env := scannedTwice(t)
	s := env()
	ctx := context.Background()
	s.publish(ctx)
	disk := otherFolder(t, data, ".disk")
	a := filepath.Join(media, "a.mkv")
	write(t, a, "not a video either")
	at := time.Now().Add(-30 * time.Minute)
	if err := os.Chtimes(a, at, at); err != nil {
		t.Fatal(err)
	}
	if _, err := s.pass(ctx); err != nil {
		t.Fatal(err)
	}
	move(t, data, data+".empty")
	move(t, disk, data)
	if _, err := s.pass(ctx); err != nil {
		t.Fatal(err)
	}
	if n := alertCount(host); n != 2 {
		t.Errorf("%d alerts, want 2", n)
	}
}

// What could not be taken back from the list is written as soon as it can be, so that a restart sends it.
func TestRefusedAlertOutlastsARestart(t *testing.T) {
	for _, when := range []string{"while running", "on stopping"} {
		t.Run(when, func(t *testing.T) {
			media, data := t.TempDir(), t.TempDir()
			write(t, filepath.Join(media, "a.mkv"), "not a video")
			var mend func()
			url, taken := refusingHost(t, func() { mend = blockWrites(t, data, alertedName) })
			env := func() *scanner {
				return testScanner(t, map[string]string{"HOLYARRS_PLUGIN_DATA": data, "HOLYARRS_PLUGIN_TARGET": url}, map[string]string{"movies": media})
			}
			s := env()
			s.retry = 0
			ctx := context.Background()
			if _, err := s.pass(ctx); err != nil {
				t.Fatal(err)
			}
			s.saveAgain(ctx) // still not writable
			mend()
			if when == "while running" {
				s.saveAgain(ctx)
			} else {
				stopped, stop := context.WithCancel(ctx)
				stop()
				s.scan(stopped, time.Hour)
			}
			env().publish(ctx)
			if len(*taken) != 1 {
				t.Errorf("taken: %q", *taken)
			}
		})
	}
}

// A list that cannot be read or written neither lets an alert repeat nor lets one out unnoted.
func TestAlertListFaults(t *testing.T) {
	media, data, host, env := scannedTwice(t)
	s := env()
	ctx := context.Background()
	s.publish(ctx)
	want := func(n int, when string) {
		t.Helper()
		if got := alertCount(host); got != n {
			t.Fatalf("%s: %d alerts, want %d", when, got, n)
		}
	}
	write(t, filepath.Join(data, alertedName), "{not json")
	s.publish(ctx)
	want(1, "corrupt list")
	move(t, data, data+".away")
	s.publish(ctx)
	want(1, "folder away")
	move(t, data+".away", data)

	c := filepath.Join(media, "c.mkv")
	s.records[c] = record{Result: check.Result{Path: c, Status: check.Bad}, ModTime: 1}
	mend := blockWrites(t, data, alertedName)
	s.publish(ctx)
	want(1, "list not writable")
	mend()
	s.publish(ctx)
	want(2, "writable again")
}

// An entry taken back in one folder stays taken back there though the message is refused again in another.
func TestRefusedInTwoFolders(t *testing.T) {
	media, data := t.TempDir(), t.TempDir()
	write(t, filepath.Join(media, "a.mkv"), "not a video")
	var away string
	url, taken := refusingHost(t,
		func() { away = otherFolder(t, data, ".first") },
		func() {
			move(t, data, data+".second")
			move(t, away, data)
		})
	s := testScanner(t, map[string]string{"HOLYARRS_PLUGIN_DATA": data, "HOLYARRS_PLUGIN_TARGET": url}, map[string]string{"movies": media})
	for range 5 {
		s.pass(context.Background())
	}
	if len(*taken) != 1 {
		t.Errorf("taken: %q", *taken)
	}
}

// What was taken back while another folder was in place is written once its own returns.
func TestRefusedWrittenWhenItsFolderReturns(t *testing.T) {
	media, data := t.TempDir(), t.TempDir()
	write(t, filepath.Join(media, "a.mkv"), "not a video")
	var away string
	url, taken := refusingHost(t, func() { away = otherFolder(t, data, ".first") })
	env := func() *scanner {
		return testScanner(t, map[string]string{"HOLYARRS_PLUGIN_DATA": data, "HOLYARRS_PLUGIN_TARGET": url}, map[string]string{"movies": media})
	}
	s := env()
	s.retry = 0
	ctx := context.Background()
	s.pass(ctx)
	if !s.retryAlerted(0) {
		t.Error("nothing left to write")
	}
	move(t, data, data+".second")
	move(t, away, data)
	s.saveAgain(ctx)
	env().publish(ctx) // a restart before the next pass
	env().pass(ctx)
	if len(*taken) != 1 {
		t.Errorf("taken: %q", *taken)
	}
}

// A newer entry that a returning disk holds counts, though memory has an older one for the file.
func TestAlertListNewerEntryOnDisk(t *testing.T) {
	media, data, host, env := scannedTwice(t)
	s := env()
	ctx := context.Background()
	s.publish(ctx)
	disk := otherFolder(t, data, ".disk")
	if _, err := s.pass(ctx); err != nil {
		t.Fatal(err)
	}
	move(t, data, data+".mount")
	move(t, disk, data)
	a := filepath.Join(media, "a.mkv")
	write(t, a, "not a video either")
	at := time.Now().Add(-30 * time.Minute)
	if err := os.Chtimes(a, at, at); err != nil {
		t.Fatal(err)
	}
	if _, err := s.pass(ctx); err != nil {
		t.Fatal(err)
	}
	move(t, data, disk) // restart with the disk away, which mounts before the first pass
	move(t, data+".mount", data)
	s = env()
	s.saveAll(ctx)
	s.publish(ctx)
	n := alertCount(host)
	move(t, data, data+".mount")
	move(t, disk, data)
	if _, err := s.pass(ctx); err != nil {
		t.Fatal(err)
	}
	if got := alertCount(host); got != n {
		t.Errorf("%d alerts, want %d", got, n)
	}
}

// A message taken after a refusal leaves nothing to pass over.
func TestRefusalForgottenOnceTaken(t *testing.T) {
	media, data := t.TempDir(), t.TempDir()
	a := filepath.Join(media, "a.mkv")
	write(t, a, "not a video")
	write(t, filepath.Join(media, "b.mkv"), "not a video")
	url, taken := refusingHost(t, func() {})
	s := testScanner(t, map[string]string{"HOLYARRS_PLUGIN_DATA": data, "HOLYARRS_PLUGIN_TARGET": url}, map[string]string{"movies": media})
	ctx := context.Background()
	s.pass(ctx)
	s.pass(ctx)
	disk := otherFolder(t, data, ".disk")
	move(t, a, a+".away")
	s.pass(ctx) // forgets the file
	n := len(*taken)
	move(t, data, data+".empty")
	move(t, disk, data)
	move(t, a+".away", a)
	s.pass(ctx)
	if len(*taken) != n {
		t.Errorf("alerted again: %q", (*taken)[n:])
	}
}

// A list that could not be written to a new folder is written once it can be.
func TestAlertListCatchUpRetried(t *testing.T) {
	_, data, host, env := scannedTwice(t)
	s := env()
	s.retry = 0
	ctx := context.Background()
	s.publish(ctx)
	otherFolder(t, data, ".disk")
	mend := blockWrites(t, data, alertedName)
	if _, err := s.pass(ctx); err != nil {
		t.Fatal(err)
	}
	mend()
	s.saveAgain(ctx)
	env().publish(ctx)
	if n := alertCount(host); n != 1 {
		t.Errorf("%d alerts, want 1", n)
	}
}

// A rewrite waits for its turn, and a refusal covers only the entry that was refused.
func TestAlertListRetryAndRefusal(t *testing.T) {
	data := t.TempDir()
	s := &scanner{data: data}
	folder, err := s.dataFolder()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.noteAlerted(map[string]int64{"/a": 2}); err != nil {
		t.Fatal(err)
	}
	mend := blockWrites(t, data, alertedName)
	s.takeBack(map[string]int64{"/a": 2}, map[string]int64{"/a": 1}, folder)
	if at := s.alerts.known["/a"]; at != 1 {
		t.Errorf("the entry from before is %d, want 1", at)
	}
	s.delivered(map[string]int64{"/a": 1})
	if len(s.alerts.refused["/a"]) != 1 {
		t.Error("forgot the refusal of another entry")
	}
	mend()
	if !s.retryAlerted(time.Hour) {
		t.Error("written before its turn")
	}
	s.alerts.known = nil // another entry for the file is not the refused one
	if _, err := saveAlerted(data, map[string]int64{"/a": 3}); err != nil {
		t.Fatal(err)
	}
	if known, _ := s.readAlerted(); known["/a"] != 3 {
		t.Errorf("list %v", known)
	}
	if s.retryAlerted(0) {
		t.Error("still to be written")
	}
}

// Between passes the list is retried without waiting for the next one.
func TestAlertListRetriedBetweenPasses(t *testing.T) {
	media, data := t.TempDir(), t.TempDir()
	write(t, filepath.Join(media, "a.mkv"), "not a video")
	blocked := make(chan func(), 1)
	url, _ := refusingHost(t, func() { blocked <- blockWrites(t, data, alertedName) })
	s := testScanner(t, map[string]string{"HOLYARRS_PLUGIN_DATA": data, "HOLYARRS_PLUGIN_TARGET": url}, map[string]string{"movies": media})
	s.retry = 10 * time.Millisecond
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.scan(ctx, time.Hour)
	}()
	defer func() {
		stop()
		<-done
	}()
	mend := <-blocked
	waitFor := func(what string, ok func() bool) {
		t.Helper()
		for end := time.Now().Add(5 * time.Second); !ok(); time.Sleep(time.Millisecond) {
			if time.Now().After(end) {
				t.Fatal(what)
			}
		}
	}
	waitFor("not taken back", func() bool {
		s.alerts.mu.Lock()
		defer s.alerts.mu.Unlock()
		return s.alerts.unsaved
	})
	mend()
	waitFor("not rewritten", func() bool {
		got, err := os.ReadFile(filepath.Join(data, alertedName))
		return err == nil && string(got) == "{}"
	})
}

// A message refused on one folder and taken on another is not sent again when the first returns.
func TestRefusalForgottenWhenTakenElsewhere(t *testing.T) {
	media, data := t.TempDir(), t.TempDir()
	a := filepath.Join(media, "a.mkv")
	write(t, a, "not a video")
	write(t, filepath.Join(media, "b.mkv"), "not a video")
	var away string
	url, taken := refusingHost(t, func() { away = otherFolder(t, data, ".first") })
	s := testScanner(t, map[string]string{"HOLYARRS_PLUGIN_DATA": data, "HOLYARRS_PLUGIN_TARGET": url}, map[string]string{"movies": media})
	ctx := context.Background()
	s.pass(ctx)
	s.pass(ctx) // taken on the folder in its place
	move(t, a, a+".away")
	write(t, filepath.Join(media, "c.mkv"), "not a video")
	s.pass(ctx) // the alert about this one saves the list without the file that is away
	move(t, data, data+".second")
	move(t, away, data)
	move(t, a+".away", a)
	s.pass(ctx)
	if len(*taken) != 2 {
		t.Errorf("taken: %q", *taken)
	}
}

// Rewriting the list does not put an entry read earlier over a newer one a returning disk holds.
func TestAlertListRewriteKeepsNewerEntry(t *testing.T) {
	data := t.TempDir()
	list := filepath.Join(data, alertedName)
	write(t, list, `{"/a":1}`)
	s := &scanner{data: data}
	s.readAlerted() // the folder before holds an older entry
	write(t, list, `{"/a":2}`)
	mend := blockWrites(t, data, alertedName)
	if _, err := s.noteAlerted(map[string]int64{"/a": 1, "/c": 1}); err == nil {
		t.Fatal("written")
	}
	mend()
	s.retryAlerted(0)
	if got, err := os.ReadFile(list); string(got) != `{"/a":2}` {
		t.Errorf("list: %s %v", got, err)
	}
}

// What this run set wins over the file until it is taken back.
func TestAlertListEntrySetThisRun(t *testing.T) {
	data := t.TempDir()
	list := filepath.Join(data, alertedName)
	s := &scanner{data: data}
	folder, err := s.noteAlerted(map[string]int64{"/a": 1})
	if err != nil {
		t.Fatal(err)
	}
	write(t, list, `{"/a":2}`)
	if known, _ := s.readAlerted(); known["/a"] != 1 {
		t.Errorf("set this run: %v", known)
	}
	s.takeBack(map[string]int64{"/a": 1}, map[string]int64{"/a": 5}, folder)
	write(t, list, `{"/a":7}`)
	if known, _ := s.readAlerted(); known["/a"] != 7 {
		t.Errorf("taken back: %v", known)
	}
}
