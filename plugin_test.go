package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lightningdocfd/holyarrs-integrity/check"
)

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
}

func TestPass(t *testing.T) {
	media, data := t.TempDir(), t.TempDir()
	stream := "\x00\x00\x00\x01\x67\x01\x02\x00\x00\x00\x01\x65\x88"
	write(t, filepath.Join(media, "good.h264"), stream)
	write(t, filepath.Join(media, "broken.mkv"), "not a video")
	write(t, filepath.Join(media, "notes.txt"), "ignored")
	folders, _ := json.Marshal(map[string]string{"movies": media})
	env := map[string]string{"HOLYARRS_PLUGIN_DATA": data, "HOLYARRS_PLUGIN_FOLDERS": string(folders)}
	open := func() *scanner {
		t.Helper()
		s, err := newScanner(func(k string) string { return env[k] })
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	ctx := context.Background()

	stopped, cancel := context.WithCancel(ctx)
	cancel()
	if n, err := open().pass(stopped); n != 0 || err != nil {
		t.Fatalf("stopped pass: %d %v", n, err)
	}
	if n, err := open().pass(ctx); n != 2 || err != nil {
		t.Fatalf("first pass: %d %v", n, err)
	}
	report, _ := os.ReadFile(filepath.Join(data, reportName))
	if !strings.Contains(string(report), "1 ok, 1 bad") || !strings.Contains(string(report), "broken.mkv") {
		t.Fatalf("report: %s", report)
	}
	if n, _ := open().pass(ctx); n != 0 {
		t.Fatalf("unchanged files checked again: %d", n)
	}
	write(t, filepath.Join(media, "broken.mkv"), "still not a video file")
	if n, _ := open().pass(ctx); n != 1 {
		t.Fatalf("changed file: %d", n)
	}
	// a folder that suddenly reads empty keeps its results
	if err := os.Rename(media, media+".gone"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(media, 0o700); err != nil {
		t.Fatal(err)
	}
	s := open()
	if _, err := s.pass(ctx); err != nil || len(s.records) != 2 {
		t.Fatalf("results lost with the folder: %d %v", len(s.records), err)
	}
}

func TestHours(t *testing.T) {
	from, to, err := parseHours("22-6")
	if err != nil || !inWindow(23, from, to) || !inWindow(5, from, to) || inWindow(12, from, to) {
		t.Errorf("22-6: %d %d %v", from, to, err)
	}
	if f, u, err := parseHours("all"); err != nil || !inWindow(12, f, u) {
		t.Error("all")
	}
	if _, _, err := parseHours("night"); err == nil {
		t.Error("nonsense accepted")
	}
}

func TestFolders(t *testing.T) {
	movies, data, empty := t.TempDir(), t.TempDir(), t.TempDir()
	write(t, filepath.Join(movies, "a.mkv"), "not a video")
	write(t, filepath.Join(movies, "b.mkv"), "not a video")
	write(t, filepath.Join(movies, "c.xyz.mkv"), "not a video")
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(movies, link); err != nil {
		t.Fatal(err)
	}
	folders, _ := json.Marshal(map[string]string{"movies": link, "tv": empty})
	env := map[string]string{"HOLYARRS_PLUGIN_DATA": data, "HOLYARRS_PLUGIN_FOLDERS": string(folders)}
	s, err := newScanner(func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	if n, err := s.pass(context.Background()); n != 3 || err != nil {
		t.Fatalf("symlinked folder: %d %v", n, err)
	}
	if err := os.Remove(filepath.Join(movies, "a.mkv")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.pass(context.Background()); err != nil || len(s.records) != 2 {
		t.Fatalf("deleted file kept because another folder is empty: %d %v", len(s.records), err)
	}
	write(t, filepath.Join(movies, "odd.mkv"), "\x1a\x45\xdf\xa3")
	for p, r := range s.records {
		r.Status, r.Notes = "unknown", []string{"why not"}
		s.records[p] = r
		break
	}
	if s.report(context.Background()); s.saveErr != nil {
		t.Fatal(s.saveErr)
	}
	if b, _ := os.ReadFile(filepath.Join(data, reportName)); !strings.Contains(string(b), "why not") {
		t.Fatalf("unjudged files not listed: %s", b)
	}
}

func TestOldRulesRecheckEverything(t *testing.T) {
	p := filepath.Join(t.TempDir(), "a.mkv")
	if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	for rules := range rulesVersion + 1 {
		for _, status := range []check.Status{check.OK, check.Bad, check.Unknown} {
			r := record{Rules: rules, ModTime: info.ModTime().UnixNano()}
			r.Status, r.Size = status, info.Size()
			s := &scanner{records: map[string]record{p: r}}
			want := rules == rulesVersion && status != check.Unknown
			if got := s.current(p, info); got != want {
				t.Errorf("%s from rules %d: current=%v, want %v", status, rules, got, want)
			}
		}
	}
}

func TestFutureDatedFileIsChecked(t *testing.T) {
	media, data := t.TempDir(), t.TempDir()
	p := filepath.Join(media, "future.mkv")
	write(t, p, "not a video")
	later := time.Now().Add(48 * time.Hour)
	if err := os.Chtimes(p, later, later); err != nil {
		t.Fatal(err)
	}
	folders, _ := json.Marshal(map[string]string{"movies": media})
	env := map[string]string{"HOLYARRS_PLUGIN_DATA": data, "HOLYARRS_PLUGIN_FOLDERS": string(folders)}
	s, err := newScanner(func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	if n, err := s.pass(context.Background()); n != 1 || err != nil {
		t.Fatalf("future-dated file: %d %v", n, err)
	}
}

// Results must outlive a mount that drops, however its folder is written.
func TestDroppedMountKeepsRecords(t *testing.T) {
	for name, folders := range map[string]func(base string) map[string]string{
		"trailing slash": func(b string) map[string]string { return map[string]string{"movies": b + "/mnt/"} },
		"link":           func(b string) map[string]string { return map[string]string{"movies": b + "/link"} },
		"nested":         func(b string) map[string]string { return map[string]string{"movies": b, "tv": b + "/mnt"} },
		"one of two":     func(b string) map[string]string { return map[string]string{"movies": b + "/other", "tv": b + "/link"} },
	} {
		base, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		mount := filepath.Join(base, "mnt")
		for _, d := range []string{mount, filepath.Join(base, "other")} {
			if err := os.Mkdir(d, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Symlink(mount, filepath.Join(base, "link")); err != nil {
			t.Fatal(err)
		}
		film := filepath.Join(mount, "film.mkv")
		write(t, film, "not a video")
		write(t, filepath.Join(base, "other", "b.mkv"), "not a video")
		s := &scanner{data: t.TempDir(), jobs: 1, records: map[string]record{}, folders: folders(base)}
		if _, err := s.pass(context.Background()); err != nil || s.records[film].Status != check.Bad {
			t.Fatalf("%s: %v %v", name, err, s.records)
		}
		if err := os.Rename(mount, mount+".gone"); err != nil {
			t.Fatal(err)
		}
		if name == "nested" { // the mount point stays behind, empty
			if err := os.Rename(mount+".gone", filepath.Join(t.TempDir(), "gone")); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(mount, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := s.pass(context.Background()); err != nil || s.records[film].Status != check.Bad {
			t.Errorf("%s: record lost: %v", name, err)
		}
	}
	if !under("/a.mkv", []string{"/"}) {
		t.Error("a file is not under /")
	}
}
