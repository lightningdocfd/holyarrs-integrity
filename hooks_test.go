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
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lightningdocfd/holyarrs-integrity/check"
)

const goodStream = "\x00\x00\x00\x01\x67\x01\x02\x00\x00\x00\x01\x65\x88"

// fakeHost hands out queued hook jobs and records what comes back.
type fakeHost struct {
	jobs    map[string]chan string
	answers chan string
	pages   chan string
}

func newFakeHost(t *testing.T) (*fakeHost, string) {
	f := &fakeHost{jobs: map[string]chan string{"import-check": make(chan string, 8), "pages": make(chan string, 8)},
		answers: make(chan string, 8), pages: make(chan string, 1)}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hook := strings.TrimPrefix(r.URL.Path, hookBase)
		body, _ := io.ReadAll(r.Body)
		switch r.Method {
		case http.MethodGet:
			select {
			case j := <-f.jobs[hook]:
				_, _ = io.WriteString(w, j)
				return
			case <-time.After(20 * time.Millisecond):
			}
		case http.MethodPost:
			f.answers <- string(body)
		case http.MethodPut:
			f.pages <- string(body)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)
	return f, srv.URL
}

func receive(t *testing.T, c chan string) string {
	t.Helper()
	select {
	case s := <-c:
		return s
	case <-time.After(5 * time.Second):
		t.Fatal("nothing arrived")
		return ""
	}
}

func testScanner(t *testing.T, env map[string]string, folders map[string]string) *scanner {
	t.Helper()
	b, _ := json.Marshal(folders)
	env["HOLYARRS_PLUGIN_FOLDERS"] = string(b)
	if env["HOLYARRS_PLUGIN_DATA"] == "" {
		env["HOLYARRS_PLUGIN_DATA"] = t.TempDir()
	}
	s, err := newScanner(func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func checker(t *testing.T, env map[string]string) (*importChecker, string) {
	t.Helper()
	dl := t.TempDir()
	write(t, filepath.Join(dl, "good.h264"), goodStream)
	write(t, filepath.Join(dl, "bad.mkv"), "not a video")
	write(t, filepath.Join(dl, "notes.txt"), "text")
	write(t, filepath.Join(dl, "odd.mp4"), "OggS"+strings.Repeat("\x00", 40))
	s := testScanner(t, env, map[string]string{"movies": t.TempDir(), "downloads": dl})
	return newImportChecker(s, func(k string) string { return env[k] }), dl
}

func job(id int64, title string, files ...string) importPayload {
	p := importPayload{DownloadID: id, Kind: "movie", Title: title}
	for _, f := range files {
		p.Files = append(p.Files, jobFile{"downloads", f})
	}
	return p
}

// final asks until the answer is no longer wait.
func final(t *testing.T, c *importChecker, p importPayload) verdict {
	t.Helper()
	for range 500 {
		if v := c.ask(context.Background(), p); v.Answer != "wait" {
			return v
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("still waiting")
	return verdict{}
}

func TestImportCheckAnswers(t *testing.T) {
	c, dl := checker(t, map[string]string{})
	outside := filepath.Join(t.TempDir(), "x.mkv")
	write(t, outside, "not a video")
	if err := os.Symlink(outside, filepath.Join(dl, "link.mkv")); err != nil {
		t.Fatal(err)
	}
	rel, err := filepath.Rel(dl, outside)
	if err != nil {
		t.Fatal(err)
	}
	// nothing resolvable is answered at once
	for name, files := range map[string][]string{"no files": nil, "text": {"notes.txt"}, "missing": {"gone.mkv"},
		"dot dot": {filepath.ToSlash(rel)}, "absolute": {outside}, "link out": {"link.mkv"}} {
		if v := c.ask(context.Background(), job(1, "A", files...)); v.Answer != "pass" {
			t.Errorf("%s: %+v", name, v)
		}
	}
	unknownFolder := importPayload{DownloadID: 1, Files: []jobFile{{"music", "bad.mkv"}}}
	if v := c.ask(context.Background(), unknownFolder); v.Answer != "pass" {
		t.Errorf("unapproved folder: %+v", v)
	}
	if v := c.ask(context.Background(), job(2, "A", "good.h264")); v.Answer != "wait" || v.Reason == "" {
		t.Errorf("first ask: %+v", v)
	}
	for id, want := range map[int64]struct {
		file, answer string
	}{3: {"good.h264", "pass"}, 4: {"bad.mkv", "reject"}, 5: {"odd.mp4", "pass"}} {
		if v := final(t, c, job(id, "B", want.file)); v.Answer != want.answer {
			t.Errorf("%s: %+v", want.file, v)
		}
	}
	// import_files wins over files, even when empty
	p := job(6, "C", "bad.mkv")
	p.ImportFiles = json.RawMessage(`[{"folder":"downloads","path":"good.h264"}]`)
	if v := final(t, c, p); v.Answer != "pass" {
		t.Errorf("import_files: %+v", v)
	}
	for _, none := range []string{`[]`, `null`} {
		p.DownloadID, p.ImportFiles = 7, json.RawMessage(none)
		if v := c.ask(context.Background(), p); v.Answer != "pass" {
			t.Errorf("import_files %s: %+v", none, v)
		}
	}
	// a read failure is not damage
	c.check = func(context.Context, string) check.Result { return check.Result{Status: check.Unknown} }
	if v := final(t, c, job(8, "D", "bad.mkv")); v.Answer != "pass" {
		t.Errorf("unreadable: %+v", v)
	}
}

// HolyArrs before import_files lists everything, and a cut sample is not a damaged film.
func TestImportCheckIgnoresSamples(t *testing.T) {
	c, dl := checker(t, map[string]string{})
	write(t, filepath.Join(dl, "film-sample.mkv"), "not a video")
	if v := final(t, c, job(1, "A", "film-sample.mkv", "good.h264")); v.Answer != "pass" {
		t.Errorf("rejected for its sample: %+v", v)
	}
	if v := final(t, c, job(2, "A", "film-sample.mkv", "bad.mkv")); v.Answer != "reject" {
		t.Errorf("damaged film beside a sample: %+v", v)
	}
}

func TestImportCheckRejectLimit(t *testing.T) {
	env := map[string]string{"HOLYARRS_PLUGIN_SETTING_MAX_REJECTS": "2"}
	c, dl := checker(t, env)
	for i, want := range []string{"reject", "reject", "review"} {
		if v := final(t, c, job(int64(i+1), "A", "bad.mkv")); v.Answer != want {
			t.Fatalf("download %d: %+v", i+1, v)
		}
	}
	// counts survive a restart, and the same download is not counted twice
	again := newImportChecker(c.s, func(k string) string { return env[k] })
	if v := final(t, again, job(1, "A", "bad.mkv")); v.Answer != "reject" {
		t.Errorf("repeat: %+v", v)
	}
	if v := final(t, again, job(9, "A", "bad.mkv")); v.Answer != "review" {
		t.Errorf("after restart: %+v", v)
	}
	if v := final(t, again, job(10, "Other", "bad.mkv")); v.Answer != "reject" {
		t.Errorf("another title: %+v", v)
	}
	if v := final(t, again, job(11, "A", "good.h264")); v.Answer != "pass" {
		t.Fatal(v)
	}
	if v := final(t, again, job(12, "A", "bad.mkv")); v.Answer != "reject" {
		t.Errorf("after a clean copy: %+v", v)
	}
	// counts that cannot be saved must not allow endless rejections
	if err := os.Mkdir(filepath.Join(c.s.data, rejectsName+".new"), 0o700); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dl, "bad2.mkv"), "not a video")
	if v := final(t, again, job(13, "New", "bad2.mkv")); v.Answer != "review" {
		t.Errorf("unsaved count: %+v", v)
	}
}

// A show's episodes share one limit, and only a sound copy of the same episode gives it back.
func TestImportCheckShowLimit(t *testing.T) {
	c, dl := checker(t, map[string]string{"HOLYARRS_PLUGIN_SETTING_MAX_REJECTS": "2"})
	show := func(id int64, file, content string) string {
		write(t, filepath.Join(dl, file), content)
		p := job(id, "S", file)
		p.Kind = "show"
		return final(t, c, p).Answer
	}
	got := []string{
		show(1, "S.S01E01.mkv", "bad"), show(2, "S.S01E02.mkv", "bad"), show(3, "S.S01E03.mkv", "bad"),
		show(4, "S.S01E09.h264", goodStream), show(5, "S.S01E04.mkv", "bad"),
		show(6, "S.S01E01.h264", goodStream), show(7, "S.S01E05.mkv", "bad"), show(8, "S.S01E06.mkv", "bad"),
		show(9, "S - 012.h264", goodStream), show(10, "S - 013.mkv", "bad"),
	}
	want := "reject reject review pass review pass reject review pass review"
	if s := strings.Join(got, " "); s != want {
		t.Errorf("got %s, want %s", s, want)
	}
}

func TestImportCheckOneAtATimeAndChangedFiles(t *testing.T) {
	c, dl := checker(t, map[string]string{})
	started, release := make(chan string, 8), make(chan check.Status)
	c.check = func(ctx context.Context, p string) check.Result {
		started <- filepath.Base(p)
		select {
		case s := <-release:
			return check.Result{Status: s}
		case <-ctx.Done():
			return check.Result{}
		}
	}
	ctx := context.Background()
	c.ask(ctx, job(1, "A", "good.h264"))
	receive(t, started)
	c.ask(ctx, job(2, "B", "bad.mkv"))
	select {
	case p := <-started:
		t.Fatalf("%s checked alongside another download", p)
	case <-time.After(50 * time.Millisecond):
	}
	release <- check.OK
	receive(t, started)
	// changed while it was checked: the verdict is dropped and it is checked again
	write(t, filepath.Join(dl, "bad.mkv"), "a different size now")
	release <- check.Bad
	time.Sleep(50 * time.Millisecond)
	if v := c.ask(ctx, job(2, "B", "bad.mkv")); v.Answer != "wait" {
		t.Fatalf("stale verdict used: %+v", v)
	}
	receive(t, started)
	release <- check.Bad
	if v := final(t, c, job(2, "B", "bad.mkv")); v.Answer != "reject" {
		t.Fatal(v)
	}
	// changed after the verdict: the stored one is discarded
	write(t, filepath.Join(dl, "bad.mkv"), "changed again, differently")
	if v := c.ask(ctx, job(2, "B", "bad.mkv")); v.Answer != "wait" {
		t.Fatalf("cached verdict kept: %+v", v)
	}
	receive(t, started)
	release <- check.OK
	final(t, c, job(2, "B", "bad.mkv")) // let it finish writing before the folders go
}

func TestImportCheckHook(t *testing.T) {
	for _, on := range []string{"", "true"} {
		f, url := newFakeHost(t)
		c, _ := checker(t, map[string]string{"HOLYARRS_PLUGIN_TARGET": url, "HOLYARRS_PLUGIN_SETTING_CHECK_DOWNLOADS": on})
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go c.serve(ctx)
		f.jobs["import-check"] <- `{"id":"j1","op":"check","payload":{"download_id":4,"kind":"movie","title":"A","files":[{"folder":"downloads","path":"bad.mkv"}]}}`
		want := `"answer":"pass"`
		if on == "true" {
			want = `"answer":"wait"`
		}
		if got := receive(t, f.answers); !strings.Contains(got, want) || !strings.Contains(got, `"job":"j1"`) {
			t.Errorf("enabled %q: %s", on, got)
		}
		f.jobs["import-check"] <- `{"id":"j2","op":"check","payload":"nonsense"}`
		want = `"answer":"pass"`
		if on == "true" {
			want = `"error"`
		}
		if got := receive(t, f.answers); !strings.Contains(got, want) {
			t.Errorf("unreadable, enabled %q: %s", on, got)
		}
		cancel()
	}
}

func TestDownloadsNotScanned(t *testing.T) {
	media := t.TempDir()
	dl := filepath.Join(media, "downloads")
	if err := os.Mkdir(dl, 0o700); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(media, "a.mkv"), "not a video")
	write(t, filepath.Join(dl, "b.mkv"), "not a video")
	for _, c := range []struct {
		downloads string
		want      int
	}{{t.TempDir(), 2}, {dl, 1}} {
		write(t, filepath.Join(c.downloads, "c.mkv"), "not a video")
		s := testScanner(t, map[string]string{}, map[string]string{"movies": media, "downloads": c.downloads})
		if n, err := s.pass(context.Background()); n != c.want || err != nil {
			t.Errorf("downloads %s: %d checked, want %d (%v)", c.downloads, n, c.want, err)
		}
	}
}

// A file in nested folders is known by every name HolyArrs may use, and a new copy leaves the list at once.
func TestDamagedListPlacesAndReplaced(t *testing.T) {
	media, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	tv := filepath.Join(media, "tv")
	if err := os.Mkdir(tv, 0o700); err != nil {
		t.Fatal(err)
	}
	bad := filepath.Join(tv, "a.mkv")
	write(t, bad, "not a video")
	s := testScanner(t, map[string]string{}, map[string]string{"movies": media, "tv": tv})
	if _, err := s.pass(context.Background()); err != nil {
		t.Fatal(err)
	}
	list, _, _ := s.damagedList()
	if len(list) != 1 || !slices.Equal(list[0].Places, []place{{"movies", "tv/a.mkv"}, {"tv", "a.mkv"}}) {
		t.Fatalf("places: %+v", list)
	}
	write(t, bad, "a new copy with the same name")
	if list, more, _ := s.damagedList(); len(list) != 0 || more != 0 {
		t.Errorf("a replaced file is still listed: %+v", list)
	}
}

func TestPageFiles(t *testing.T) {
	media := t.TempDir()
	write(t, filepath.Join(media, "x<script>.mkv"), "not a video")
	write(t, filepath.Join(media, "good.h264"), goodStream)
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(media, link); err != nil {
		t.Fatal(err)
	}
	f, url := newFakeHost(t)
	s := testScanner(t, map[string]string{"HOLYARRS_PLUGIN_TARGET": url}, map[string]string{"movies": link})
	if _, err := s.pass(context.Background()); err != nil {
		t.Fatal(err)
	}
	receive(t, f.pages)   // the widget from that pass
	receive(t, f.answers) // and its alert
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.servePages(ctx)
	if got := receive(t, f.pages); got != `[{"file":"index.html","id":"damaged","title":"Damaged files"}]` {
		t.Fatalf("pages: %s", got)
	}
	ask := func(path string) fileAnswer {
		t.Helper()
		f.jobs["pages"] <- `{"id":"p","op":"file","payload":{"path":"` + path + `"}}`
		var a struct {
			Data fileAnswer `json:"data"`
		}
		if err := json.Unmarshal([]byte(receive(t, f.answers)), &a); err != nil {
			t.Fatal(err)
		}
		return a.Data
	}
	index := ask("index.html")
	html := string(index.Body)
	_, data, _ := strings.Cut(html, `<script type="application/json" id="data">`)
	data, _, _ = strings.Cut(data, "</script>")
	var got struct {
		Files []damaged `json:"files"`
	}
	if err := json.Unmarshal([]byte(data), &got); err != nil || len(got.Files) != 1 {
		t.Fatalf("data: %v %q", err, data)
	}
	d := got.Files[0]
	if index.Status != 200 || len(d.Places) != 1 || d.Places[0] != (place{"movies", "x<script>.mkv"}) || len(d.Paths) != 2 || d.Paths[1] != filepath.Join(link, "x<script>.mkv") || strings.Contains(html, "x<script>") {
		t.Fatalf("index: %d %+v", index.Status, d)
	}
	if a := ask("app.js"); a.Status != 404 { // the script is inside the page
		t.Errorf("app.js: %d %s", a.Status, a.Type)
	}
	for _, p := range []string{"results.jsonl", "../plugin.go", ""} {
		if a := ask(p); a.Status != 404 || len(a.Body) != 0 {
			t.Errorf("%q: %d", p, a.Status)
		}
	}
}

// A sound copy gives back the rejections of the same episode, however either name writes it.
func TestImportCheckEpisodeNames(t *testing.T) {
	for _, tc := range []struct {
		damaged, sound string
		cleared        bool
	}{
		{"S.S01E01.mkv", "S.S01.E01.h264", true},
		{"S.S01E01.mkv", "S.s1e1.h264", true},
		{"S.S01E01.mkv", "S.1x01.h264", true},
		{"S.1x01.mkv", "S.1x01.WEB.h264", true},
		{"S.2024.03.05.mkv", "S 2024-03-05 720p.h264", true},
		{"[Grp] S - 015.mkv", "S - 015v2 [1080p].h264", false}, // lapses instead
		{"S.S01E01E02.mkv", "S.S01E01-E02.h264", true},
		{"S.S01E01.mkv", "S.S01E01E02.h264", true},
		{"S.S01E01E02.mkv", "S.S01E01.h264", false},
		{"S.S01E01.mkv", "S.S02E01.h264", false},
		{"S.1x01.mkv", "S.1x02.h264", false},
		{"S.2024.03.05.mkv", "S.2024.03.06.h264", false},
		{"S - 015.mkv", "S - 016.h264", false},
		{"S.1920x1080.mkv", "S.1920x1080.h264", false}, // a picture size is no episode
		{"a8f3k2.mkv", "a8f3k2.h264", false},
	} {
		c, dl := checker(t, map[string]string{"HOLYARRS_PLUGIN_SETTING_MAX_REJECTS": "1"})
		ask := func(id int64, file, content string) string {
			write(t, filepath.Join(dl, file), content)
			p := job(id, "S", file)
			p.Kind = "show"
			return final(t, c, p).Answer
		}
		ask(1, tc.damaged, "bad")
		ask(2, tc.sound, goodStream)
		want := map[bool]string{true: "reject", false: "review"}[tc.cleared]
		if got := ask(3, "next.mkv", "bad"); got != want {
			t.Errorf("%s then %s: next damaged download got %s, want %s", tc.damaged, tc.sound, got, want)
		}
	}
}

// A show's rejection may never be answered by a sound copy, so it lapses. A movie's does not.
func TestImportCheckShowRejectionsLapse(t *testing.T) {
	day := int64(24 * 60 * 60)
	for name, tc := range map[string]struct {
		kind, record, want string
		age                int64
	}{
		"recent":            {"show", `{"download":1,"at":%d}`, "review", 29 * day},
		"old":               {"show", `{"download":1,"at":%d}`, "reject", 31 * day},
		"old, from 0.4.3":   {"show", `{"download":1%.0d}`, "reject", 0},
		"named":             {"show", `{"download":1,"episodes":["1x1"],"at":%d}`, "reject", 31 * day},
		"named, from 0.4.3": {"show", `{"download":1,"episode":"s01e01"%.0d}`, "reject", 0},
		"named, recent":     {"show", `{"download":1,"episodes":["1x1"],"at":%d}`, "review", 29 * day},
		"movie":             {"movie", `{"download":1,"at":%d}`, "review", 31 * day},
	} {
		c, _ := checker(t, map[string]string{"HOLYARRS_PLUGIN_SETTING_MAX_REJECTS": "1"})
		at := int64(0)
		if tc.age != 0 {
			at = time.Now().Unix() - tc.age
		}
		write(t, filepath.Join(c.s.data, rejectsName), fmt.Sprintf(`{"%s|s":[`+tc.record+`]}`, tc.kind, at))
		p := job(2, "S", "bad.mkv")
		p.Kind = tc.kind
		if got := final(t, c, p).Answer; got != tc.want {
			t.Errorf("%s: got %s, want %s", name, got, tc.want)
		}
	}
}

// A wrong match would give back a count it should not, so a name that is unclear says nothing.
func TestEpisodeIDs(t *testing.T) {
	for name, want := range map[string]string{
		"S.S01E02.mkv": "1x2", "S.s01.e02.mkv": "1x2", "S_S01E02.mkv": "1x2", "S.S2024E05.mkv": "2024x5",
		"S.S01E1085.mkv": "1x1085", "S.S01E01E02.mkv": "1x1 1x2", "S.S01E01-E02.mkv": "1x1 1x2",
		"S.S01E01-02.mkv": "1x1 1x2", "S.S01E01+E02.mkv": "1x1 1x2", "S.S01E01 & E02.mkv": "1x1 1x2",
		"S.S01E01-S01E02.mkv": "1x1 1x2", "S.S01E01-720p.mkv": "1x1", "S - S01E01 - 24 Hours.mkv": "1x1",
		"S.S01E01-24.Hours.mkv": "",
		"S.1x02.mkv":            "1x2", "S.1x01-1x02.mkv": "1x1 1x2", "S.1x01x02.mkv": "", "S.1x01-720p.mkv": "1x1",
		"S.2024.03.05.DDP5.1x264-GRP.mkv": "2024-03-05", "S [AC3 5.1x265].mkv": "", "S.AAC2.0x264.mkv": "",
		"S - 015 [AC3 5.1x265].mkv": "", "S.1920x1080.mkv": "", "[G] Overlord IV - 05.mkv": "", "S - 015.mkv": "",
		"S.S01E01-03.mkv": "", "S.S01E01-E03.mkv": "", "S.1x01-03.mkv": "", "S.S01E01~E02.mkv": "",
		"S.S01E01,E02.mkv": "", "S.S01E01.and.E02.mkv": "", "S.S01E01.S01E02.mkv": "", "S.1x01 & 1x02.mkv": "",
		"S.S01E01-S02E01.mkv": "", "S.S01E01 & S02E02.mkv": "", "S.S01E01-S02E02.mkv": "", "S.1x01-2x02.mkv": "", "S.1x01.1x02.mkv": "", "S - 1x01 - 1x02.mkv": "", "S.1x01_1x02.mkv": "",
		"S.2024.03.09.Prelims.mkv": "", "S.2024.03.09.Main.Card.mkv": "", "S.2024.03.05.Part.1.mkv": "", "S.S01E01E02E03.mkv": "1x1 1x2 1x3",
		"a8f3k2.mkv": "",
	} {
		if got := strings.Join(episodeIDs(name), " "); got != want {
			t.Errorf("%s: got %q, want %q", name, got, want)
		}
	}
	for stored, want := range map[string]string{"s01e02": "1x2", "s01.e02": "1x2", "s1.e2": "1x2", "s01.e01.e02": "1x1 1x2", "s01 e01": "1x1"} {
		if got := strings.Join(rejection{Episode: stored}.episodes(), " "); got != want {
			t.Errorf("stored %s: got %q, want %q", stored, got, want)
		}
	}
}

// A double episode replaced by two singles is answered once both are sound.
func TestImportCheckDoubleReplacedBySingles(t *testing.T) {
	at := time.Now().Unix() - 24*60*60
	for name, record := range map[string]string{
		"0.4.4": fmt.Sprintf(`{"download":1,"episodes":["1x1","1x2"],"at":%d}`, at),
		"0.4.3": `{"download":1,"episode":"s01e01e02"}`,
	} {
		c, dl := checker(t, map[string]string{"HOLYARRS_PLUGIN_SETTING_MAX_REJECTS": "1"})
		write(t, filepath.Join(c.s.data, rejectsName), `{"show|s":[`+record+`]}`)
		ask := func(id int64, file, content string) {
			write(t, filepath.Join(dl, file), content)
			p := job(id, "S", file)
			p.Kind = "show"
			final(t, c, p)
		}
		left := func() (ids []string) {
			for _, r := range c.rejects()["show|s"] {
				ids = append(ids, r.episodes()...)
			}
			return ids
		}
		ask(2, "S.S01E01.h264", goodStream)
		if got := strings.Join(left(), " "); got != "1x2" {
			t.Errorf("%s, after the first single: %q left, want 1x2", name, got)
		}
		// a part answer must not start the 30 days again
		if got := c.rejects()["show|s"]; name == "0.4.4" && (len(got) != 1 || got[0].At != at) {
			t.Errorf("%s, after the first single: %+v, want at %d", name, got, at)
		}
		ask(3, "S.S01E02.h264", goodStream)
		if got := c.rejects()["show|s"]; len(got) != 0 {
			t.Errorf("%s, after both singles: %+v left", name, got)
		}
	}
}
