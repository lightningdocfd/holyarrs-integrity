package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const unsavedNote = "Results cannot be saved"

// recorder is a HolyArrs that keeps the widgets and alerts it was sent.
type recorder struct {
	refuse  func(widget string) bool // turns a widget down
	mu      sync.Mutex
	widgets []string
	alerts  []string
	url     string
}

func newRecorder(t *testing.T) *recorder {
	r := &recorder{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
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
			go func() { s.scan(ctx, time.Hour, time.Millisecond); stopped <- nil }()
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
	go func() { s.scan(ctx, time.Hour, time.Millisecond); stopped <- nil }()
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
	media, data, host := t.TempDir(), t.TempDir(), newRecorder(t)
	for i := range 350 {
		write(t, filepath.Join(media, fmt.Sprintf("%03d.mkv", i)), "not a video")
	}
	unblock, n := func() {}, 0
	host.refuse = func(string) bool { // before the report is written at 100 files, and before all is saved again at 200
		switch n++; n {
		case 1:
			unblock = blockWrites(t, data, reportName)
		case 3:
			unblock()
		}
		return false
	}
	s := testScanner(t, map[string]string{"HOLYARRS_PLUGIN_DATA": data, "HOLYARRS_PLUGIN_TARGET": host.url}, map[string]string{"movies": media})
	if n, err := s.pass(context.Background()); n != 350 || err != nil {
		t.Fatalf("pass: %d %v", n, err)
	}
	widgets, _ := host.sent()
	for i, warned := range []bool{false, true, true, false, false, false} {
		if i >= len(widgets) || strings.Contains(widgets[i], unsavedNote) != warned {
			t.Fatalf("widget %d of %d: %.300q", i, len(widgets), widgets)
		}
	}
	b, err := os.ReadFile(filepath.Join(data, resultsName))
	if lines := strings.Count(string(b), "\n"); lines != 350 || err != nil {
		t.Errorf("%d results saved: %v", lines, err)
	}
}

// Between scans only the saving is tried again: a file that cannot be judged is not read again each time.
func TestSavingIsTriedAgainWithoutAScan(t *testing.T) {
	media, data, host := t.TempDir(), t.TempDir(), newRecorder(t)
	unblock := blockWrites(t, data, resultsName)
	s := testScanner(t, map[string]string{"HOLYARRS_PLUGIN_DATA": data, "HOLYARRS_PLUGIN_TARGET": host.url}, map[string]string{"movies": media})
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan error, 1)
	go func() { s.scan(ctx, time.Hour, time.Millisecond); stopped <- nil }()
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
	s.unsaved = true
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
