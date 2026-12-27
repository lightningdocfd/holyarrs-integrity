package check

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// Damaged or hostile files must get a verdict, never a crash.
func FuzzFile(f *testing.F) {
	for _, seed := range [][]byte{
		{},
		[]byte("\x00\x00\x00\x18ftypmp42\x00\x00\x00\x00mp42isom"),
		[]byte("\x1a\x45\xdf\xa3\x9f\x42\x86\x81\x01"),
		[]byte("RIFF\x24\x00\x00\x00AVI LIST"),
	} {
		for _, ext := range []string{".mp4", ".mkv", ".avi"} {
			f.Add(seed, ext)
		}
	}
	f.Fuzz(func(t *testing.T, data []byte, ext string) {
		if ext != ".mp4" && ext != ".mkv" && ext != ".avi" {
			return
		}
		path := filepath.Join(t.TempDir(), "x"+ext)
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		File(context.Background(), path)
	})
}
