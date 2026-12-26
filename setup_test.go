package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestSetupNotes(t *testing.T) {
	root := t.TempDir()
	rels := []string{"A (1)/a.mkv", "B (2)/b.mkv", "C (3)/c.mkv"}
	for _, r := range rels {
		write(t, mkdirFor(t, filepath.Join(root, "library", r)), "12345")
	}
	listed, broken := 3, false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case broken:
			w.WriteHeader(http.StatusServiceUnavailable)
		case r.URL.Path == "/api/v1/titles":
			var list []string
			for i := range listed {
				list = append(list, `{"id":`+strconv.Itoa(i)+`,"kind":"movie"}`)
			}
			io.WriteString(w, `{"titles":[{"id":99,"kind":"show"},`+strings.Join(list, ",")+`]}`)
		case strings.HasSuffix(r.URL.Path, "/copies"):
			i, _ := strconv.Atoi(strings.Split(r.URL.Path, "/")[4])
			io.WriteString(w, `{"files":[{"RelativePath":"`+rels[i]+`","Size":5}]}`)
		default:
			t.Error("unexpected " + r.URL.Path)
		}
	}))
	defer srv.Close()
	notes := func(movies string, env map[string]string) []string {
		s := &scanner{approved: map[string]string{"movies": movies}, host: host{target: srv.URL}}
		s.downloads, s.checkDownloads = env["downloads"], env["check"] == "true"
		s.checkSetup(context.Background())
		return s.notes
	}
	if n := notes(filepath.Join(root, "library"), nil); len(n) != 0 {
		t.Errorf("right folder: %q", n)
	}
	// a folder above the Library folder: the films are there, but not where HolyArrs says
	if n := notes(root, nil); len(n) != 1 || !strings.Contains(n[0], "movie library") {
		t.Errorf("parent folder: %q", n)
	}
	if n := notes(filepath.Join(root, "library"), map[string]string{"check": "true"}); len(n) != 1 || !strings.Contains(n[0], "downloads folder") {
		t.Errorf("downloads: %q", n)
	}
	listed = 2 // too few films to judge by
	if n := notes(root, nil); len(n) != 0 {
		t.Errorf("two films: %q", n)
	}
	listed, broken = 3, true
	if n := notes(root, nil); len(n) != 0 {
		t.Errorf("HolyArrs unavailable: %q", n)
	}
}

func mkdirFor(t *testing.T, path string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}
