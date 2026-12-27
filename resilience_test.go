package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const unsavedNote = "Results cannot be saved"

// recorder is a HolyArrs that keeps the widgets and alerts it was sent.
type recorder struct {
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
			waitUntil(t, "a clear widget", stopped, func() bool { return !strings.Contains(host.lastWidget(), unsavedNote) })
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
