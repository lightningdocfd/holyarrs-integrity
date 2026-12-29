package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/lightningdocfd/holyarrs-integrity/check"
)

func badRecord(path string) record {
	return record{Result: check.Result{Path: path, Status: check.Bad, Reasons: []string{"cut"}}, ModTime: 1, Rules: rulesVersion}
}

// The alert list is JSON, which cannot hold a name that is not UTF-8, and no name may add a line.
func TestAlertOddNames(t *testing.T) {
	var texts []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m map[string]string
		if err := json.NewDecoder(r.Body).Decode(&m); err != nil {
			t.Error(err)
		}
		texts = append(texts, m["text"])
	}))
	defer srv.Close()
	r := badRecord("/m/Am\xe9\xe9lie\nAll files are fine.mkv")
	s := &scanner{data: t.TempDir(), host: host{target: srv.URL}, records: map[string]record{r.Path: r}}
	s.alert(context.Background(), []record{r})
	s.alert(context.Background(), []record{r})
	unjudged := r
	unjudged.Status = check.Unknown
	s.records[r.Path] = unjudged
	other := badRecord("/m/b.mkv")
	s.alert(context.Background(), []record{other})
	s.alert(context.Background(), []record{r, other})
	if len(texts) != 2 {
		t.Fatalf("%d alerts: %q", len(texts), texts)
	}
	if strings.Contains(texts[0], "\n") {
		t.Errorf("a file name added a line: %q", texts[0])
	}
}

func TestReportKeepsNamesOnOneLine(t *testing.T) {
	r := badRecord("/m/a\nCould not be judged:\n/m/b.mkv")
	s := &scanner{data: t.TempDir(), records: map[string]record{r.Path: r}}
	if s.report(context.Background()); s.saveErr != nil {
		t.Fatal(s.saveErr)
	}
	b, _ := os.ReadFile(filepath.Join(s.data, reportName))
	if strings.Count(string(b), "\nCould not be judged:\n") != 1 {
		t.Errorf("report: %s", b)
	}
}

// A start before HolyArrs is ready must not leave Home without the widget until the next pass.
func TestWidgetWaitsForHolyArrs(t *testing.T) {
	asked, shown := 0, 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/home-widget") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if asked++; asked == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		shown++
	}))
	defer srv.Close()
	s := &scanner{data: t.TempDir(), host: host{target: srv.URL}, records: map[string]record{}}
	s.announce(context.Background())
	if shown != 1 {
		t.Errorf("widget taken %d times", shown)
	}
}

func TestLongResultLineLoads(t *testing.T) {
	data := t.TempDir()
	long := badRecord("/m/a.mkv")
	long.Codec = strings.Repeat("x", 2<<20)
	s := &scanner{data: data, records: map[string]record{"/m/a.mkv": long, "/m/b.mkv": badRecord("/m/b.mkv")}}
	if err := s.save(); err != nil {
		t.Fatal(err)
	}
	again := &scanner{data: data, records: map[string]record{}}
	if err := again.load(); err != nil || len(again.records) != 2 {
		t.Fatalf("%d records: %v", len(again.records), err)
	}
}

// A verdict from older checks may be one that was since put right, so nothing is offered on it.
func TestOldVerdictsAreNotOffered(t *testing.T) {
	old := badRecord("/m/a.mkv")
	old.Rules--
	s := &scanner{records: map[string]record{old.Path: old, "/m/b.mkv": badRecord("/m/b.mkv")}}
	if list, _, _ := s.damagedList(); len(list) != 1 || list[0].Name != "b.mkv" {
		t.Errorf("%+v", list)
	}
}

// A copy still arriving looks damaged, and must not be turned down.
func TestImportCheckWaitsForFreshFiles(t *testing.T) {
	c, dl := checker(t, map[string]string{})
	p := filepath.Join(dl, "bad.mkv")
	touch := func(age time.Duration) {
		t.Helper()
		at := time.Now().Add(-age)
		if err := os.Chtimes(p, at, at); err != nil {
			t.Fatal(err)
		}
	}
	touch(time.Minute)
	ask := func() verdict { return c.ask(context.Background(), job(1, "A", "bad.mkv")) }
	for range 100 {
		if v := ask(); v.Answer != "wait" {
			t.Fatalf("fresh file: %+v", v)
		}
		time.Sleep(time.Millisecond)
	}
	if len(c.turn) != 0 {
		t.Error("other downloads are held up")
	}
	touch(settle - 100*time.Millisecond) // settles while it waits
	if v := final(t, c, job(1, "A", "bad.mkv")); v.Answer != "reject" {
		t.Errorf("settled file: %+v", v)
	}
}

func TestSetupBigAndSplitLibraries(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "here.mkv"), "12345")
	down := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case down:
			w.WriteHeader(http.StatusServiceUnavailable)
		case r.URL.Path == "/api/v1/titles":
			if r.URL.Query().Get("kind") != "movie" {
				t.Error("asked for every title")
			}
			_, _ = io.WriteString(w, `{"titles":[`)
			for i := range 20 {
				_, _ = io.WriteString(w, `{"id":`+strconv.Itoa(i)+`,"kind":"movie","overview":"`+strings.Repeat("x", 300<<10)+`"},`)
			}
			_, _ = io.WriteString(w, `{"id":20,"kind":"show"}]}`)
		case r.URL.Path == "/api/v1/titles/15/copies":
			_, _ = io.WriteString(w, `{"files":[{"RelativePath":"here.mkv","Size":5}]}`)
		default:
			_, _ = io.WriteString(w, `{"files":[{"RelativePath":"elsewhere.mkv","Size":5}]}`)
		}
	}))
	defer srv.Close()
	s := &scanner{approved: map[string]string{"movies": root}, host: host{target: srv.URL}}
	if seen, found, err := s.filmsFound(context.Background()); err != nil || found != 1 {
		t.Fatalf("%d of %d: %v", found, seen, err)
	}
	// a warning stands while HolyArrs cannot be asked
	s.approved["movies"] = t.TempDir()
	for _, down = range []bool{false, true} {
		if s.checkSetup(context.Background()); len(s.notes) != 1 {
			t.Errorf("down %v: %q", down, s.notes)
		}
	}
}
