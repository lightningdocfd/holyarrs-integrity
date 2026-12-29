package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lightningdocfd/holyarrs-integrity/check"
)

// Files judged damaged under older rules are judged again first, and the page says they are waiting.
func TestOldVerdictsAreWaitingAndFirst(t *testing.T) {
	media, data := t.TempDir(), t.TempDir()
	for _, n := range []string{"a.mkv", "b.mkv", "z-old.mkv"} {
		write(t, filepath.Join(media, n), "not a video")
	}
	folders, _ := json.Marshal(map[string]string{"movies": media})
	env := map[string]string{"HOLYARRS_PLUGIN_DATA": data, "HOLYARRS_PLUGIN_FOLDERS": string(folders)}
	s, err := newScanner(func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	root, _ := filepath.EvalSymlinks(media)
	old := filepath.Join(root, "z-old.mkv")
	s.records[old] = record{Result: check.Result{Path: old, Status: check.Bad}, Rules: rulesVersion - 1}
	body := string(s.pageFile("index.html").Body)
	if !strings.Contains(body, `"waiting":1`) {
		t.Fatal("the page does not say a file is waiting")
	}
	todo := s.order([]string{filepath.Join(root, "a.mkv"), filepath.Join(root, "b.mkv"), old})
	if todo[0] != old || !strings.HasSuffix(todo[1], "a.mkv") {
		t.Fatalf("order: %v", todo)
	}
	if _, err := s.pass(context.Background()); err != nil {
		t.Fatal(err)
	}
	if body := string(s.pageFile("index.html").Body); !strings.Contains(body, `"waiting":0`) {
		t.Fatal("still waiting after a pass")
	}
}

// 0.4.2 changed what the checks find, so what 0.4.1 stored with rules 3 must not stand.
func TestResultsFrom041AreCheckedAgain(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.mkv")
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	r := record{Result: check.Result{Path: path, Status: check.OK, Size: info.Size()}, ModTime: info.ModTime().UnixNano(), Rules: 3}
	if (&scanner{records: map[string]record{path: r}}).current(path, info) {
		t.Fatal("a result from 0.4.1 was taken as current")
	}
}
