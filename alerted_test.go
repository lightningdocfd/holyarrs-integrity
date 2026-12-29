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

// refusingHost turns the first alert down, after running meanwhile, and keeps those it takes.
func refusingHost(t *testing.T, meanwhile func()) (url string, taken *[]string) {
	t.Helper()
	taken = new([]string)
	tries := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != hookBase+"notify" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if tries++; tries == 1 {
			meanwhile()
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
	if err := saveAlerted(filepath.Join(disk, alertedName), map[string]int64{old: info.ModTime().UnixNano()}); err != nil {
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
