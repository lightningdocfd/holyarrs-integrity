package check

import (
	"context"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// flakyFile fails one read or seek, counted from 1, and works again after it.
type flakyFile struct {
	*os.File
	calls, failAt int
	err           syscall.Errno
}

func (f *flakyFile) fail(op string) error {
	if f.calls++; f.calls != f.failAt {
		return nil
	}
	return &fs.PathError{Op: op, Path: f.Name(), Err: f.err}
}

func (f *flakyFile) Read(p []byte) (int, error) {
	if err := f.fail("read"); err != nil {
		return 0, err
	}
	return f.File.Read(p)
}

func (f *flakyFile) ReadAt(p []byte, off int64) (int, error) {
	if err := f.fail("read"); err != nil {
		return 0, err
	}
	return f.File.ReadAt(p, off)
}

func (f *flakyFile) Seek(offset int64, whence int) (int64, error) {
	if err := f.fail("seek"); err != nil {
		return 0, err
	}
	return f.File.Seek(offset, whence)
}

func checkFlaky(t *testing.T, path string, failAt int) (Result, int) {
	t.Helper()
	o, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer o.Close()
	st, err := o.Stat()
	if err != nil {
		t.Fatal(err)
	}
	f := &flakyFile{File: o, failAt: failAt, err: syscall.EIO}
	r := Result{Status: OK, Size: st.Size()}
	checkMKV(context.Background(), f, &r)
	return r, f.calls
}

// Every single failed read or seek says nothing about the file, including those the MKV reader ignores.
func TestMKVAnyIOFailureIsUnknown(t *testing.T) {
	holed := testMKV()
	clear(holed[len(holed)*40/100 : len(holed)*45/100])
	for name, c := range map[string]struct {
		data []byte
		want Status
	}{
		"good": {testMKV(), OK},
		// Data after the clusters makes the verdict look at the end of the segment.
		"trailing": {testMKVWith(el(0xEC, make([]byte, 8000))), OK},
		"damaged":  {holed, Bad},
	} {
		p := filepath.Join(t.TempDir(), "a.mkv")
		if err := os.WriteFile(p, c.data, 0o600); err != nil {
			t.Fatal(err)
		}
		r, calls := checkFlaky(t, p, 0)
		if r.Status != c.want {
			t.Fatalf("%s without failures: %+v", name, r)
		}
		for n := 1; n <= calls; n++ {
			r, _ := checkFlaky(t, p, n)
			if r.Status != Unknown || len(r.Reasons) > 0 || !strings.Contains(strings.Join(r.Notes, "; "), "input/output error") {
				t.Errorf("%s, call %d of %d failed: %s %v %v", name, n, calls, r.Status, r.Reasons, r.Notes)
				break
			}
		}
	}
}

// A file that points outside itself, or simply ends, is not a failing disk.
func TestSourceRemembersOnlyRealFailures(t *testing.T) {
	for err, want := range map[error]bool{
		nil:    false,
		io.EOF: false,
		&fs.PathError{Op: "seek", Err: syscall.EINVAL}:    false,
		&fs.PathError{Op: "seek", Err: syscall.EOVERFLOW}: false,
		&fs.PathError{Op: "seek", Err: syscall.EIO}:       true,
		&fs.PathError{Op: "read", Err: syscall.ESTALE}:    true,
	} {
		s := &source{}
		if s.keep(err); (s.failed != nil) != want {
			t.Errorf("%v: remembered is %v", err, !want)
		}
	}
}
