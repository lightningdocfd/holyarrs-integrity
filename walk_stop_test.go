package main

import (
	"bytes"
	"context"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Stopping the plugin during the folder walk is not a folder with a bad file list.
func TestStoppedWalkIsNotAFolderProblem(t *testing.T) {
	base := t.TempDir()
	if err := os.WriteFile(filepath.Join(base, "a.mkv"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	old := log.Writer()
	log.SetOutput(&out)
	defer log.SetOutput(old)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s := &scanner{folders: map[string]string{"movies": base}}
	_, complete, partial, _ := s.find(ctx)
	if len(complete) != 0 || len(partial) != 1 {
		t.Errorf("complete %v, partial %v: earlier results must still be kept", complete, partial)
	}
	if strings.Contains(out.String(), "incomplete") {
		t.Errorf("logged %q", out.String())
	}
}
