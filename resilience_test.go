package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lightningdocfd/holyarrs-integrity/check"
)

const unsavedNote = "Results cannot be saved"

// recorder is a HolyArrs that keeps the widgets and alerts it was sent.
type recorder struct {
	refuse  func(widget string) bool // turns a widget down
	hold    func(path, body string)  // keeps a call waiting, outside the lock
	mu      sync.Mutex
	widgets []string
	alerts  []string
	url     string
}

func newRecorder(t *testing.T) *recorder {
	r := &recorder{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		if r.hold != nil {
			r.hold(req.URL.Path, string(body))
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		switch req.URL.Path {
		case hookBase + "home-widget":
			if r.refuse != nil && r.refuse(string(body)) {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			r.widgets = append(r.widgets, string(body))
		case hookBase + "notify":
			r.alerts = append(r.alerts, string(body))
		case "/api/v1/titles":
			_, _ = io.WriteString(w, `{"titles":[]}`)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)
	r.url = srv.URL
	return r
}

func (r *recorder) sent() (widgets, alerts []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.widgets...), append([]string(nil), r.alerts...)
}

func (r *recorder) lastWidget() string {
	widgets, _ := r.sent()
	if len(widgets) == 0 {
		return ""
	}
	return widgets[len(widgets)-1]
}

// blockWrites makes saving the named file fail, even for root, until the returned call.
func blockWrites(t *testing.T, data, name string) (unblock func()) {
	t.Helper()
	p := filepath.Join(data, name+".new")
	if err := os.Mkdir(p, 0o700); err != nil {
		t.Fatal(err)
	}
	return func() {
		if err := os.Remove(p); err != nil {
			t.Error(err)
		}
	}
}

// waitUntil polls done and fails the test when stopped yields first.
func waitUntil(t *testing.T, what string, stopped <-chan error, done func() bool) {
	t.Helper()
	limit := time.After(10 * time.Second)
	for !done() {
		select {
		case err := <-stopped:
			t.Fatalf("the plugin ended before %s: %v", what, err)
		case <-limit:
			t.Fatalf("no sign of %s", what)
		case <-time.After(time.Millisecond):
		}
	}
}

// HolyArrs turns off a plugin that ends on its own, so a full disk must not end it.
func TestFailedWriteDoesNotEndThePlugin(t *testing.T) {
	media, data, host := t.TempDir(), t.TempDir(), newRecorder(t)
	write(t, filepath.Join(media, "a.mkv"), "not a video")
	folders, _ := json.Marshal(map[string]string{"movies": media})
	t.Setenv("HOLYARRS_PLUGIN_DATA", data)
	t.Setenv("HOLYARRS_PLUGIN_FOLDERS", string(folders))
	t.Setenv("HOLYARRS_PLUGIN_TARGET", host.url)
	blockWrites(t, data, resultsName)
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan error, 1)
	go func() { stopped <- runPlugin(ctx) }()
	waitUntil(t, "the warning", stopped, func() bool { return strings.Contains(host.lastWidget(), unsavedNote) })
	cancel()
	if err := <-stopped; err != nil {
		t.Errorf("stopping: %v", err)
	}
}

// Whichever file cannot be written, the scan carries on and clears its warning once it can.
func TestScanRecoversFromFailedWrites(t *testing.T) {
	for _, name := range []string{resultsName, reportName} {
		t.Run(name, func(t *testing.T) {
			media, data, host := t.TempDir(), t.TempDir(), newRecorder(t)
			write(t, filepath.Join(media, "a.mkv"), "not a video")
			unblock := blockWrites(t, data, name)
			s := testScanner(t, map[string]string{"HOLYARRS_PLUGIN_DATA": data, "HOLYARRS_PLUGIN_TARGET": host.url}, map[string]string{"movies": media})
			ctx, cancel := context.WithCancel(context.Background())
			stopped := make(chan error, 1)
			s.retry = time.Millisecond
			go func() { s.scan(ctx, time.Hour); stopped <- nil }()
			waitUntil(t, "the warning", stopped, func() bool { return strings.Contains(host.lastWidget(), unsavedNote) })
			unblock()
			waitUntil(t, "a clear widget and an alert", stopped, func() bool {
				_, alerts := host.sent()
				return !strings.Contains(host.lastWidget(), unsavedNote) && len(alerts) > 0
			})
			cancel()
			<-stopped
			if b, err := os.ReadFile(filepath.Join(data, reportName)); err != nil || !strings.Contains(string(b), "a.mkv") {
				t.Errorf("report after recovery: %q %v", b, err)
			}
			if _, alerts := host.sent(); len(alerts) != 1 {
				t.Errorf("%d alerts, want 1", len(alerts))
			}
		})
	}
}

// A first scan shows its progress on the widget, but sends one alert for all it found.
func TestOneAlertPerScan(t *testing.T) {
	media, host := t.TempDir(), newRecorder(t)
	for i := range 250 {
		write(t, filepath.Join(media, fmt.Sprintf("%03d.mkv", i)), "not a video")
	}
	s := testScanner(t, map[string]string{"HOLYARRS_PLUGIN_TARGET": host.url}, map[string]string{"movies": media})
	if n, err := s.pass(context.Background()); n != 250 || err != nil {
		t.Fatalf("pass: %d %v", n, err)
	}
	widgets, alerts := host.sent()
	if len(alerts) != 1 || !strings.Contains(alerts[0], "250 new") {
		t.Errorf("alerts: %q", alerts)
	}
	if len(widgets) != 3 {
		t.Errorf("%d widgets, want one per hundred files and one at the end", len(widgets))
	}
}

// A copy that could not be judged is no proof that the title downloads well now.
func TestUnjudgedDownloadKeepsRejections(t *testing.T) {
	c, _ := checker(t, map[string]string{})
	if v := final(t, c, job(1, "A", "bad.mkv")); v.Answer != "reject" {
		t.Fatalf("damaged: %+v", v)
	}
	for _, step := range []struct {
		file string
		left int
	}{{"odd.mp4", 1}, {"good.h264", 0}} {
		if v := final(t, c, job(int64(10+step.left), "A", step.file)); v.Answer != "pass" {
			t.Fatalf("%s: %+v", step.file, v)
		}
		if n := len(c.rejects()["movie|a"]); n != step.left {
			t.Errorf("after %s: %d rejections, want %d", step.file, n, step.left)
		}
	}
}

// The import check answers "wait", which HolyArrs takes from 1.4.2 on. Older ones import the download unchecked.
func TestManifestNeedsAHolyArrsThatWaits(t *testing.T) {
	b, err := os.ReadFile("holyarrs-plugin.json")
	if err != nil {
		t.Fatal(err)
	}
	var m struct {
		Min string `json:"min_app_version"`
	}
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	var major, minor, patch int
	if _, err := fmt.Sscanf(m.Min, "%d.%d.%d", &major, &minor, &patch); err != nil {
		t.Fatal(err)
	}
	if major*1_000_000+minor*1_000+patch < 1_004_002 {
		t.Errorf("min_app_version %s is older than 1.4.2", m.Min)
	}
}

// A widget HolyArrs did not take must not hide the warning for good.
func TestWarningIsSentAgain(t *testing.T) {
	media, data, host := t.TempDir(), t.TempDir(), newRecorder(t)
	write(t, filepath.Join(media, "a.mkv"), "not a video")
	blockWrites(t, data, resultsName)
	missed := 0
	host.refuse = func(widget string) bool {
		if !strings.Contains(widget, unsavedNote) || missed == 5 {
			return false
		}
		missed++
		return true
	}
	s := testScanner(t, map[string]string{"HOLYARRS_PLUGIN_DATA": data, "HOLYARRS_PLUGIN_TARGET": host.url}, map[string]string{"movies": media})
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan error, 1)
	s.retry = time.Millisecond
	go func() { s.scan(ctx, time.Hour); stopped <- nil }()
	waitUntil(t, "the warning", stopped, func() bool { return strings.Contains(host.lastWidget(), unsavedNote) })
	cancel()
	<-stopped
}

// A scan can take hours, so a disk that fills during one is reported before it ends.
func TestDiskFillingMidScanIsSaidAtOnce(t *testing.T) {
	media, data, host := t.TempDir(), t.TempDir(), newRecorder(t)
	for i := range 250 {
		write(t, filepath.Join(media, fmt.Sprintf("%03d.mkv", i)), "not a video")
	}
	var once sync.Once
	host.refuse = func(string) bool { // the first widget comes after a hundred files, just before the report is written
		once.Do(func() { blockWrites(t, data, reportName) })
		return false
	}
	s := testScanner(t, map[string]string{"HOLYARRS_PLUGIN_DATA": data, "HOLYARRS_PLUGIN_TARGET": host.url}, map[string]string{"movies": media})
	if n, err := s.pass(context.Background()); n != 250 || err == nil {
		t.Fatalf("pass: %d %v", n, err)
	}
	widgets, _ := host.sent()
	if len(widgets) != 4 || strings.Contains(widgets[0], unsavedNote) || !strings.Contains(widgets[1], unsavedNote) || strings.Contains(widgets[1], "250 files") {
		t.Errorf("%d widgets: %.300q", len(widgets), widgets)
	}
}

// A write that fails once is made good within the scan: every result is saved, and the warning goes.
func TestScanSavesWhatAFailedWriteMissed(t *testing.T) {
	for retry, want := range map[time.Duration]string{ // which of the widgets carry the warning
		time.Millisecond: "- w w - - -",
		time.Hour:        "- w w w - -",
	} {
		media, data, host := t.TempDir(), t.TempDir(), newRecorder(t)
		for i := range 350 {
			write(t, filepath.Join(media, fmt.Sprintf("%03d.mkv", i)), "not a video")
		}
		unblock, n := func() {}, 0
		host.refuse = func(string) bool {
			switch n++; n {
			case 1: // a hundred files are done, and the report is written next
				unblock = blockWrites(t, data, reportName)
			case 3: // two hundred
				unblock()
			}
			return false
		}
		s := testScanner(t, map[string]string{"HOLYARRS_PLUGIN_DATA": data, "HOLYARRS_PLUGIN_TARGET": host.url}, map[string]string{"movies": media})
		s.retry = retry
		if n, err := s.pass(context.Background()); n != 350 || err != nil {
			t.Fatalf("pass: %d %v", n, err)
		}
		widgets, _ := host.sent()
		var got []string
		for _, w := range widgets {
			if strings.Contains(w, unsavedNote) {
				got = append(got, "w")
			} else {
				got = append(got, "-")
			}
		}
		if strings.Join(got, " ") != want {
			t.Errorf("retry %s: warnings %q, want %q", retry, got, want)
		}
		b, err := os.ReadFile(filepath.Join(data, resultsName))
		if lines := strings.Count(string(b), "\n"); lines != 350 || err != nil {
			t.Errorf("%d results saved: %v", lines, err)
		}
	}
}

// Outside its hours the plugin checks nothing, but it still saves as soon as it can.
func TestSavesWhileWaitingForItsHours(t *testing.T) {
	media, data, host := t.TempDir(), t.TempDir(), newRecorder(t)
	write(t, filepath.Join(media, "a.mkv"), "not a video")
	unblock := blockWrites(t, data, resultsName)
	s := testScanner(t, map[string]string{"HOLYARRS_PLUGIN_DATA": data, "HOLYARRS_PLUGIN_TARGET": host.url}, map[string]string{"movies": media})
	s.retry = time.Millisecond
	s.from = (time.Now().Hour() + 3) % 24
	s.to = (s.from + 1) % 24
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan error, 1)
	go func() {
		n, _ := s.pass(ctx)
		if n != 0 {
			t.Errorf("%d files checked outside the hours", n)
		}
		stopped <- nil
	}()
	waitUntil(t, "the warning", stopped, func() bool { return strings.Contains(host.lastWidget(), unsavedNote) })
	unblock()
	waitUntil(t, "a clear widget", stopped, func() bool { return !strings.Contains(host.lastWidget(), unsavedNote) })
	cancel()
	<-stopped
}

// Between scans only the saving is tried again: a file that cannot be judged is not read again each time.
func TestSavingIsTriedAgainWithoutAScan(t *testing.T) {
	media, data, host := t.TempDir(), t.TempDir(), newRecorder(t)
	unblock := blockWrites(t, data, resultsName)
	s := testScanner(t, map[string]string{"HOLYARRS_PLUGIN_DATA": data, "HOLYARRS_PLUGIN_TARGET": host.url}, map[string]string{"movies": media})
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan error, 1)
	s.retry = time.Millisecond
	go func() { s.scan(ctx, time.Hour); stopped <- nil }()
	waitUntil(t, "the warning", stopped, func() bool { widgets, _ := host.sent(); return len(widgets) > 5 })
	write(t, filepath.Join(media, "late.mkv"), "not a video")
	unblock()
	waitUntil(t, "a clear widget", stopped, func() bool { return !strings.Contains(host.lastWidget(), unsavedNote) })
	cancel()
	<-stopped
	if strings.Contains(host.lastWidget(), "late.mkv") {
		t.Error("the library was scanned again")
	}
}

// The warning goes as soon as saving works again, not when the scan ends.
func TestWarningClearsBeforeTheScan(t *testing.T) {
	media, host := t.TempDir(), newRecorder(t)
	write(t, filepath.Join(media, "a.mkv"), "not a video")
	s := testScanner(t, map[string]string{"HOLYARRS_PLUGIN_TARGET": host.url}, map[string]string{"movies": media})
	s.saveErr = io.ErrShortWrite
	s.setNotes()
	if _, err := s.pass(context.Background()); err != nil {
		t.Fatal(err)
	}
	widgets, _ := host.sent()
	if len(widgets) != 2 || strings.Contains(widgets[0], unsavedNote) || !strings.Contains(widgets[0], "0 files checked") {
		t.Errorf("widgets: %q", widgets)
	}
}

// While nothing can be saved, files are still checked and shown.
func TestScansWithoutAPlaceToSave(t *testing.T) {
	media, data, host := t.TempDir(), t.TempDir(), newRecorder(t)
	write(t, filepath.Join(media, "a.mkv"), "not a video")
	blockWrites(t, data, resultsName)
	s := testScanner(t, map[string]string{"HOLYARRS_PLUGIN_DATA": data, "HOLYARRS_PLUGIN_TARGET": host.url}, map[string]string{"movies": media})
	if n, err := s.pass(context.Background()); n != 1 || err == nil {
		t.Fatalf("pass: %d %v", n, err)
	}
	if !strings.Contains(host.lastWidget(), "a.mkv") {
		t.Errorf("widget: %s", host.lastWidget())
	}
	if n, _ := s.pass(context.Background()); n != 0 {
		t.Errorf("%d files checked again", n)
	}
}

// Results that cannot be read are only a cache, and no reason to end.
func TestUnreadableResultsDoNotEndThePlugin(t *testing.T) {
	data := t.TempDir()
	if err := os.Mkdir(filepath.Join(data, resultsName), 0o700); err != nil {
		t.Fatal(err)
	}
	testScanner(t, map[string]string{"HOLYARRS_PLUGIN_DATA": data}, map[string]string{"movies": t.TempDir()}) // fails the test on an error
}

// The sandbox hides the system's time zones; without its own copy the plugin would run its hours in UTC.
func TestCarriesTimeZones(t *testing.T) {
	out, err := exec.Command("go", "list", "-deps", ".").CombinedOutput()
	if err != nil || !strings.Contains(string(out), "time/tzdata") {
		t.Errorf("the plugin does not hold time/tzdata: %v %s", err, out)
	}
}

// Alerts wait while results cannot be saved, across a restart too, and then go out once.
func TestAlertWaitsUntilResultsAreSaved(t *testing.T) {
	media, data, host := t.TempDir(), t.TempDir(), newRecorder(t)
	write(t, filepath.Join(media, "a.mkv"), "not a video")
	unblock := blockWrites(t, data, resultsName)
	env := func() *scanner {
		return testScanner(t, map[string]string{"HOLYARRS_PLUGIN_DATA": data, "HOLYARRS_PLUGIN_TARGET": host.url}, map[string]string{"movies": media})
	}
	noAlert := func(when string) {
		t.Helper()
		if _, alerts := host.sent(); len(alerts) != 0 {
			t.Fatalf("%s: alerted while results cannot be saved: %q", when, alerts)
		}
	}
	ctx := context.Background()
	s := env()
	if _, err := s.pass(ctx); err == nil {
		t.Fatal("the results were saved")
	}
	noAlert("after the scan")

	// The finished check was still appended to the results file, so a restart knows of it.
	s = env()
	if len(s.records) != 1 {
		t.Fatalf("%d records after a restart", len(s.records))
	}
	s.announce(ctx)
	noAlert("after a restart")

	unblock()
	s.retry = 0
	if !s.saveAgain(ctx) {
		t.Fatal("saving was not tried again")
	}
	s.publish(ctx)
	s.publish(ctx)
	env().announce(ctx)
	if _, alerts := host.sent(); len(alerts) != 1 {
		t.Errorf("%d alerts, want 1: %q", len(alerts), alerts)
	}
}

// A check that finishes during a pause may be what saves again; the held alert must not wait for the hours.
func TestHeldAlertGoesOutWhilePaused(t *testing.T) {
	media, data, host := t.TempDir(), t.TempDir(), newRecorder(t)
	write(t, filepath.Join(media, "a.mkv"), "not a video")
	unblock := blockWrites(t, data, resultsName)
	s := testScanner(t, map[string]string{"HOLYARRS_PLUGIN_DATA": data, "HOLYARRS_PLUGIN_TARGET": host.url}, map[string]string{"movies": media})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if _, err := s.pass(ctx); err == nil {
		t.Fatal("the results were saved")
	}
	unblock()
	s.retry = 0
	s.saveAgain(ctx) // as the running check does, without publishing
	s.retry = time.Millisecond
	s.from = (time.Now().Hour() + 3) % 24
	s.to = (s.from + 1) % 24
	stopped := make(chan error, 1)
	go func() { s.waitForHours(ctx); stopped <- nil }()
	waitUntil(t, "the held alert", stopped, func() bool { _, alerts := host.sent(); return len(alerts) > 0 })
	cancel()
	<-stopped
}

// Only the results file holds alerts back: a report that cannot be written does not.
func TestAlertDoesNotWaitForTheReport(t *testing.T) {
	media, data, host := t.TempDir(), t.TempDir(), newRecorder(t)
	write(t, filepath.Join(media, "a.mkv"), "not a video")
	blockWrites(t, data, reportName)
	s := testScanner(t, map[string]string{"HOLYARRS_PLUGIN_DATA": data, "HOLYARRS_PLUGIN_TARGET": host.url}, map[string]string{"movies": media})
	s.announce(context.Background())
	if _, err := s.pass(context.Background()); err == nil {
		t.Fatal("the report was written")
	}
	if _, alerts := host.sent(); len(alerts) != 1 {
		t.Errorf("%d alerts, want 1: %q", len(alerts), alerts)
	}
	if !strings.Contains(host.lastWidget(), unsavedNote) {
		t.Errorf("widget: %s", host.lastWidget())
	}
}

// hideResults makes the stored results unreadable, even for root, until the returned call. A link to
// itself cannot be opened, yet a save would replace it.
func hideResults(t *testing.T, data string) (restore func()) {
	t.Helper()
	results, keep := filepath.Join(data, resultsName), filepath.Join(data, "keep")
	if err := errors.Join(os.Rename(results, keep), os.Symlink(resultsName, results)); err != nil {
		t.Fatal(err)
	}
	return func() {
		if err := os.Rename(keep, results); err != nil {
			t.Fatal(err)
		}
	}
}

// Stored results that cannot be read for a while are neither overwritten nor alerted past.
func TestUnreadableResultsAreNotOverwritten(t *testing.T) {
	media, err := filepath.EvalSymlinks(t.TempDir()) // records are keyed by resolved paths
	if err != nil {
		t.Fatal(err)
	}
	data, host := t.TempDir(), newRecorder(t)
	write(t, filepath.Join(media, "a.mkv"), "not a video")
	env := func() *scanner {
		return testScanner(t, map[string]string{"HOLYARRS_PLUGIN_DATA": data, "HOLYARRS_PLUGIN_TARGET": host.url}, map[string]string{"movies": media})
	}
	ctx := context.Background()
	if _, err := env().pass(ctx); err != nil {
		t.Fatal(err)
	}
	results := filepath.Join(data, resultsName)
	restore := hideResults(t, data)
	if err := os.Remove(filepath.Join(data, alertedName)); err != nil { // an alert is due
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(data, reportName), []byte("from before"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := env()
	s.announce(ctx)
	// Checked again while the stored results are unreadable, so this is the newer verdict.
	movie, newer := filepath.Join(media, "a.mkv"), time.Now().Add(-time.Hour)
	if err := os.Chtimes(movie, newer, newer); err != nil {
		t.Fatal(err)
	}
	if n, err := s.pass(ctx); n != 1 || err == nil {
		t.Fatalf("pass while unreadable: %d %v", n, err)
	}
	if info, err := os.Lstat(results); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("the stored results were overwritten: %v", err)
	}
	if got, _ := os.ReadFile(filepath.Join(data, reportName)); string(got) != "from before" {
		t.Errorf("report: %q", got)
	}
	if _, alerts := host.sent(); len(alerts) != 1 { // the first scan's only
		t.Fatalf("alerted before saving is known to work: %q", alerts)
	}
	restore()
	s.retry = 0
	s.saveAgain(ctx)
	if len(s.records) != 1 || s.saveErr != nil {
		t.Fatalf("%d records after reading again: %v", len(s.records), s.saveErr)
	}
	if at := s.records[movie].ModTime; at != newer.UnixNano() {
		t.Error("the stored verdict replaced the newer one")
	}
	if got, _ := os.ReadFile(filepath.Join(data, reportName)); !strings.Contains(string(got), "a.mkv") {
		t.Errorf("report after reading again: %q", got)
	}
	s.publish(ctx)
	if _, alerts := host.sent(); len(alerts) != 2 {
		t.Errorf("%d alerts, want 2: %q", len(alerts), alerts)
	}
}

// A held alert goes out as soon as a check saves again, neither it nor the checks waiting for the other,
// and no file is named twice.
func TestHeldAlertGoesOutDuringAScan(t *testing.T) {
	media, data, host := t.TempDir(), t.TempDir(), newRecorder(t)
	write(t, filepath.Join(media, "a.mkv"), "not a video")
	s := testScanner(t, map[string]string{"HOLYARRS_PLUGIN_DATA": data, "HOLYARRS_PLUGIN_TARGET": host.url}, map[string]string{"movies": media})
	ctx := context.Background()
	unblock := blockWrites(t, data, resultsName)
	if _, err := s.pass(ctx); err == nil {
		t.Fatal("the results were saved")
	}
	for i := range 250 {
		write(t, filepath.Join(media, fmt.Sprintf("b%03d.mkv", i)), "not a video")
	}
	s.jobs, s.retry = 1, time.Hour
	alerted, further := make(chan struct{}), make(chan struct{})
	await := func(c chan struct{}, what string) {
		select {
		case <-c:
		case <-time.After(5 * time.Second):
			t.Error(what)
		}
	}
	var saving, first, last sync.Once
	var unblocked atomic.Bool
	host.hold = func(path, body string) {
		switch {
		case path == hookBase+"notify":
			if !unblocked.Load() {
				t.Error("alerted before saving worked")
			}
			first.Do(func() { // the alert service is slow: the checks carry on meanwhile
				close(alerted)
				await(further, "the checks waited for the alert")
			})
		case strings.Contains(body, "101 files checked"): // saving works again from the next file on
			saving.Do(func() {
				unblocked.Store(true)
				unblock()
				s.retry = 0 // the check that sends this widget reads it next
			})
		case strings.Contains(body, "201 files checked"):
			last.Do(func() {
				await(alerted, "the held alert waited for the scan to end")
				close(further)
			})
		}
	}
	if _, err := s.pass(ctx); err != nil {
		t.Fatal(err)
	}
	_, alerts := host.sent()
	if len(alerts) != 2 || !strings.Contains(alerts[0], "a.mkv") || strings.Contains(alerts[0], "b0") ||
		!strings.Contains(alerts[1], "250 new") || strings.Contains(alerts[1], "a.mkv") {
		t.Errorf("alerts: %q", alerts)
	}
}

// A held alert names neither a file replaced since it was judged nor one already reported.
func TestHeldAlertSkipsReplacedAndReportedFiles(t *testing.T) {
	media, data, host := t.TempDir(), t.TempDir(), newRecorder(t)
	s := testScanner(t, map[string]string{"HOLYARRS_PLUGIN_DATA": data, "HOLYARRS_PLUGIN_TARGET": host.url}, map[string]string{"movies": media})
	ctx := context.Background()
	s.held = map[string]int64{}
	add := func(name string) (path string) {
		path = filepath.Join(media, name)
		write(t, path, "not a video")
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		at := info.ModTime().UnixNano()
		s.records[path] = record{Result: check.Result{Path: path, Status: check.Bad}, ModTime: at}
		return path
	}
	old := add("old.mkv")
	s.publish(ctx) // reported before the hold
	s.held = map[string]int64{}
	held, replaced := add("held.mkv"), add("replaced.mkv")
	s.held[held], s.held[replaced] = s.records[held].ModTime, s.records[replaced].ModTime
	if err := os.Chtimes(replaced, time.Now(), time.Now().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	s.sendHeld(ctx)
	s.sending.Wait()
	s.publish(ctx)
	_, alerts := host.sent()
	if len(alerts) != 3 || !strings.Contains(alerts[0], filepath.Base(old)) ||
		!strings.Contains(alerts[1], `"text":"held.mkv"`) || !strings.Contains(alerts[2], `"text":"replaced.mkv"`) {
		t.Errorf("alerts: %q", alerts)
	}
}

// Only a full save makes up for one that failed; a check added meanwhile does not.
func TestAppendingDoesNotMakeUpForAFailedSave(t *testing.T) {
	media, data := t.TempDir(), t.TempDir()
	s := testScanner(t, map[string]string{"HOLYARRS_PLUGIN_DATA": data}, map[string]string{"movies": media})
	ctx := context.Background()
	r := record{Result: check.Result{Path: filepath.Join(media, "a.mkv")}}
	unblock := blockWrites(t, data, resultsName)
	s.saveAll(ctx)
	s.keep(ctx, r)
	if s.resultsErr == nil {
		t.Error("an added check cleared the failed save")
	}
	unblock()
	s.saveAll(ctx)
	if err := s.out.Close(); err != nil {
		t.Fatal(err)
	}
	s.keep(ctx, r)
	if s.saveErr == nil {
		t.Error("a check that was not added went unnoticed")
	}
}

// A check that cannot be added to the results file holds the alert too, even after the report failed first.
func TestAlertWaitsWhenAppendingFails(t *testing.T) {
	media, data, host := t.TempDir(), t.TempDir(), newRecorder(t)
	blockWrites(t, data, reportName)
	s := testScanner(t, map[string]string{"HOLYARRS_PLUGIN_DATA": data, "HOLYARRS_PLUGIN_TARGET": host.url}, map[string]string{"movies": media})
	ctx := context.Background()
	s.saveAll(ctx)
	if err := s.out.Close(); err != nil {
		t.Fatal(err)
	}
	r := record{Result: check.Result{Path: filepath.Join(media, "a.mkv"), Status: check.Bad}}
	s.keep(ctx, r)
	s.records[r.Path] = r
	s.publish(ctx)
	if _, alerts := host.sent(); len(alerts) != 0 {
		t.Errorf("alerted although the check was not saved: %q", alerts)
	}
}

// Stored results that can be read by the next scan are used by it, not checked for again.
func TestScanReadsResultsBeforeChecking(t *testing.T) {
	media, data := t.TempDir(), t.TempDir()
	write(t, filepath.Join(media, "a.mkv"), "not a video")
	env := func() *scanner {
		return testScanner(t, map[string]string{"HOLYARRS_PLUGIN_DATA": data}, map[string]string{"movies": media})
	}
	if _, err := env().pass(context.Background()); err != nil {
		t.Fatal(err)
	}
	restore := hideResults(t, data)
	s := env()
	restore()
	if n, err := s.pass(context.Background()); n != 0 || err != nil {
		t.Errorf("%d files checked again: %v", n, err)
	}
}

// Stored results read after a scan must not bring back, or alert about, files that are gone.
func TestLateResultsDoNotBringBackDeletedFiles(t *testing.T) {
	media, data, host := t.TempDir(), t.TempDir(), newRecorder(t)
	write(t, filepath.Join(media, "keep.mkv"), "not a video")
	write(t, filepath.Join(media, "gone.mkv"), "not a video")
	env := func() *scanner {
		return testScanner(t, map[string]string{"HOLYARRS_PLUGIN_DATA": data, "HOLYARRS_PLUGIN_TARGET": host.url}, map[string]string{"movies": media})
	}
	ctx := context.Background()
	if _, err := env().pass(ctx); err != nil {
		t.Fatal(err)
	}
	restore := hideResults(t, data)
	if err := errors.Join(os.Remove(filepath.Join(data, alertedName)), os.Remove(filepath.Join(media, "gone.mkv"))); err != nil {
		t.Fatal(err)
	}
	s := env()
	s.announce(ctx)
	if _, err := s.pass(ctx); err == nil {
		t.Fatal("the results were saved")
	}
	restore()
	s.retry = 0
	s.saveAgain(ctx)
	s.publish(ctx)
	_, alerts := host.sent()
	if len(alerts) != 2 || strings.Contains(alerts[1], "gone.mkv") || strings.Contains(host.lastWidget(), "gone.mkv") {
		t.Errorf("alerts: %q, widget: %s", alerts, host.lastWidget())
	}
}
