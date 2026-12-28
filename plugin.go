package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lightningdocfd/holyarrs-integrity/check"
)

// rulesVersion changes when the checks change, so every stored file is checked again.
const rulesVersion = 3

const (
	settle      = 10 * time.Minute // files newer than this may still be copying
	passEvery   = 6 * time.Hour
	retryEvery  = 10 * time.Minute // while results cannot be saved
	resultsName = "results.jsonl"
	reportName  = "report.txt"

	downloadsName = "downloads"
)

var videoExt = map[string]bool{
	".mkv": true, ".webm": true, ".mp4": true, ".m4v": true, ".mov": true, ".avi": true, ".ivf": true,
	".264": true, ".h264": true, ".avc": true, ".265": true, ".h265": true, ".hevc": true,
}

type record struct {
	check.Result
	ModTime int64     `json:"mtime"`
	Rules   int       `json:"rules"`
	Checked time.Time `json:"checked"`
}

type scanner struct {
	checkDownloads bool
	notes          []string  // folder mistakes, guarded by recMu
	filmsElsewhere bool      // the last folder check that worked found no film in place
	saveErr        error     // why results or the report cannot be saved just now
	resultsErr     error     // why the results file cannot; alerts wait for this one only
	unloaded       bool      // the stored results could not be read, so they must not be overwritten
	tried          time.Time // when saving was last tried
	retry          time.Duration
	out            *os.File // the results file, a line for each finished check
	head           string   // the totals last written to the log
	fullDetails    bool     // the widget shows every reason instead of a short phrase
	data           string
	folders        map[string]string
	jobs           int
	from           int // first hour the plugin may run; from == to means always
	to             int

	host      host
	downloads string            // approved download folder, never scanned
	approved  map[string]string // every approved folder, downloads included

	mu      sync.Mutex
	recMu   sync.RWMutex // guards changes to records against the page's reads
	records map[string]record

	// the damaged files, by modification time, of an alert kept back because of resultsErr; nil when none was
	held map[string]int64
	// whether the last scan would forget a path, for stored results that are read after it
	gone    func(path string) bool
	sending sync.WaitGroup // an alert on its way while the scan carries on
}

// parseHours reads "all" or "start-end" in 24-hour time.
func parseHours(s string) (from, to int, err error) {
	s = strings.TrimSpace(strings.ToLower(s))
	if s == "" || s == "all" {
		return 0, 0, nil
	}
	a, b, ok := strings.Cut(s, "-")
	from, errA := strconv.Atoi(strings.TrimSpace(a))
	to, errB := strconv.Atoi(strings.TrimSpace(b))
	if !ok || errA != nil || errB != nil || from < 0 || from > 23 || to < 0 || to > 24 {
		return 0, 0, fmt.Errorf("hours %q is not \"all\" or like \"1-7\"", s)
	}
	return from, to % 24, nil
}

func inWindow(hour, from, to int) bool {
	switch {
	case from == to:
		return true
	case from < to:
		return hour >= from && hour < to
	}
	return hour >= from || hour < to
}

func newScanner(getenv func(string) string) (*scanner, error) {
	s := &scanner{data: getenv("HOLYARRS_PLUGIN_DATA"), jobs: 2, retry: retryEvery, records: map[string]record{}}
	err := json.Unmarshal([]byte(getenv("HOLYARRS_PLUGIN_FOLDERS")), &s.folders)
	s.approved = maps.Clone(s.folders)
	s.downloads = s.folders[downloadsName]
	delete(s.folders, downloadsName)
	if err != nil || len(s.folders) == 0 {
		return nil, errors.New("no folders approved: give the plugin a movies or tv folder")
	}
	s.fullDetails = getenv("HOLYARRS_PLUGIN_SETTING_WIDGET_DETAILS") == "full"
	s.checkDownloads, _ = strconv.ParseBool(getenv("HOLYARRS_PLUGIN_SETTING_CHECK_DOWNLOADS"))
	if n, err := strconv.Atoi(getenv("HOLYARRS_PLUGIN_SETTING_JOBS")); err == nil {
		s.jobs = min(max(n, 1), 8)
	}
	if t := strings.TrimSuffix(getenv("HOLYARRS_PLUGIN_TARGET"), "/"); t != "" {
		if !strings.Contains(t, "://") {
			t = "http://" + t
		}
		s.host = host{t, getenv("HOLYARRS_PLUGIN_TOKEN")}
	}
	if s.from, s.to, err = parseHours(getenv("HOLYARRS_PLUGIN_SETTING_HOURS")); err != nil {
		log.Printf("%v; running at all hours", err)
	}
	if err := s.load(); err != nil { // the file may be readable later, so it is left as it is
		s.unloaded = true
		log.Printf("earlier results unreadable: %v", err)
	}
	return s, nil
}

func (s *scanner) load() error {
	f, err := os.Open(filepath.Join(s.data, resultsName))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	in := bufio.NewReader(f) // takes a line of any length
	for {
		line, err := in.ReadBytes('\n')
		var r record
		if json.Unmarshal(line, &r) == nil && r.Path != "" { // a half-written last line is skipped
			s.records[r.Path] = r
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// reload reads the stored results if that has not worked yet. What was checked since is newer and stays.
func (s *scanner) reload() error {
	if !s.unloaded {
		return nil
	}
	s.recMu.Lock()
	defer s.recMu.Unlock()
	since := s.records
	s.records = map[string]record{}
	err := s.load()
	if s.gone != nil {
		maps.DeleteFunc(s.records, func(p string, _ record) bool { return s.gone(p) })
	}
	maps.Copy(s.records, since)
	s.unloaded = err != nil
	return err
}

// find lists the video files, the folders not read in full or found empty, and whether every folder was located.
func (s *scanner) find(ctx context.Context) (files map[string]fs.FileInfo, complete, partial []string, located bool) {
	files, located = map[string]fs.FileInfo{}, true
	skip := ""
	if s.downloads != "" {
		var err error
		if skip, err = filepath.EvalSymlinks(s.downloads); err != nil {
			skip = filepath.Clean(s.downloads)
		}
	}
	for name, dir := range s.folders {
		root, err := filepath.EvalSymlinks(dir)
		if err != nil {
			root, located = filepath.Clean(dir), false // a link may lead anywhere
		}
		whole, found := true, 0
		err = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err != nil {
				whole = false
				log.Printf("cannot read %s: %v", p, err)
				return nil
			}
			if p != root && p == skip && d.IsDir() {
				return filepath.SkipDir
			}
			if p != root && strings.HasPrefix(d.Name(), ".") {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if d.Type()&fs.ModeSymlink != 0 {
				log.Printf("skipping link %s", p)
				return nil
			}
			if !d.Type().IsRegular() || !videoExt[strings.ToLower(filepath.Ext(p))] {
				return nil
			}
			info, err := d.Info()
			if err != nil {
				whole = false
				return nil
			}
			files[p] = info
			found++
			return nil
		})
		if err != nil || !whole || found == 0 {
			log.Printf("folder %s: keeping earlier results, its file list is empty or incomplete", name)
			partial = append(partial, root)
			continue
		}
		complete = append(complete, root)
	}
	return files, complete, partial, located
}

func under(path string, roots []string) bool {
	return slices.ContainsFunc(roots, func(r string) bool { return strings.HasPrefix(path, strings.TrimSuffix(r, "/")+"/") })
}

func (s *scanner) current(path string, info fs.FileInfo) bool {
	r, ok := s.records[path]
	return ok && r.Status != check.Unknown && r.Rules == rulesVersion && r.Size == info.Size() && r.ModTime == info.ModTime().UnixNano()
}

// waitForHours blocks until the allowed window, returning false when stopped.
func (s *scanner) waitForHours(ctx context.Context) bool {
	for !inWindow(time.Now().Hour(), s.from, s.to) {
		select {
		case <-ctx.Done():
			return false
		case <-time.After(min(time.Minute, s.retry)):
		}
		s.mu.Lock()
		// A check still running when the pause began may have been what saved again.
		if s.saveAgain(ctx) || s.held != nil && s.resultsErr == nil {
			s.publish(ctx)
		}
		s.mu.Unlock()
	}
	return ctx.Err() == nil
}

// order puts files last judged damaged first, so their verdicts are renewed soonest.
func (s *scanner) order(todo []string) []string {
	s.recMu.RLock()
	defer s.recMu.RUnlock()
	bad := func(p string) int {
		if s.records[p].Status == check.Bad {
			return 0
		}
		return 1
	}
	slices.SortStableFunc(todo, func(a, b string) int { return bad(a) - bad(b) })
	return todo
}

// waiting counts files judged damaged under older rules, which the page holds back until rechecked.
func (s *scanner) waiting() (n int) {
	s.recMu.RLock()
	defer s.recMu.RUnlock()
	for _, r := range s.records {
		if r.Status == check.Bad && r.Rules != rulesVersion {
			n++
		}
	}
	return n
}

// pass checks every new or changed file once and returns how many it checked.
func (s *scanner) pass(ctx context.Context) (int, error) {
	files, complete, partial, located := s.find(ctx)
	if ctx.Err() != nil {
		return 0, nil
	}
	defer s.sending.Wait()
	// Forget deleted files and unapproved folders; a dropped mount must not erase what is known.
	s.recMu.Lock()
	s.gone = func(p string) bool {
		_, ok := files[p]
		return !ok && !under(p, partial) && (located || under(p, complete))
	}
	maps.DeleteFunc(s.records, func(p string, _ record) bool { return s.gone(p) })
	s.recMu.Unlock()
	// Without a place to save, files are still checked and kept in memory.
	s.saveAll(ctx)

	var todo []string
	for _, p := range slices.Sorted(maps.Keys(files)) {
		age := time.Since(files[p].ModTime())
		if !s.current(p, files[p]) && (age >= settle || age < -24*time.Hour) { // a date over a day ahead is wrong, not fresh
			todo = append(todo, p)
		}
	}
	todo = s.order(todo)
	log.Printf("pass: %d video files, %d to check", len(files), len(todo))

	paths := make(chan string)
	var wg sync.WaitGroup
	var checked int
	for range s.jobs {
		wg.Go(func() {
			for p := range paths {
				before := files[p]
				res := check.File(ctx, p)
				after, err := os.Stat(p)
				if ctx.Err() != nil || err != nil || after.Size() != before.Size() || !after.ModTime().Equal(before.ModTime()) {
					continue // stopped, gone or changing: judge it on a later pass
				}
				r := record{Result: res, ModTime: before.ModTime().UnixNano(), Rules: rulesVersion, Checked: time.Now().UTC()}
				s.mu.Lock()
				s.keep(ctx, r)
				s.recMu.Lock()
				s.records[p] = r
				s.recMu.Unlock()
				checked++
				if res.Status == check.Bad {
					log.Print(oneLine("BAD " + p + ": " + strings.Join(res.Reasons, "; ")))
				}
				if checked%100 == 0 {
					log.Printf("checked %d of %d", checked, len(todo))
					s.widget(ctx) // no alert yet: a first scan would send one for every hundred files
					s.failed(ctx, s.writeReport())
				}
				s.saveAgain(ctx)
				s.sendHeld(ctx)
				s.mu.Unlock()
			}
		})
	}
	for _, p := range todo {
		if !inWindow(time.Now().Hour(), s.from, s.to) {
			s.mu.Lock()
			s.report(ctx) // show what is known while paused
			s.mu.Unlock()
		}
		if !s.waitForHours(ctx) {
			break
		}
		paths <- p
	}
	close(paths)
	wg.Wait()
	if s.saveErr != nil {
		s.saveAll(ctx)
	}
	s.report(ctx)
	return checked, s.saveErr
}

// save rewrites the results file with one line per known file.
func (s *scanner) save() error {
	var b strings.Builder
	for _, p := range slices.Sorted(maps.Keys(s.records)) {
		line, err := json.Marshal(s.records[p])
		if err != nil {
			return err
		}
		b.Write(line)
		b.WriteByte('\n')
	}
	return replaceFile(filepath.Join(s.data, resultsName), b.String())
}

// saveAll writes everything known, and starts the results file anew for the checks to come. It and the
// three below are for the caller that holds s.mu or is the only goroutine.
func (s *scanner) saveAll(ctx context.Context) {
	s.out.Close() // harmless when none is open
	err := s.reload()
	if err == nil {
		err = s.save()
	}
	// Appending keeps what is stored, so it goes on while that cannot be read.
	var openErr error
	s.out, openErr = os.OpenFile(filepath.Join(s.data, resultsName), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	s.resultsErr = errors.Join(err, openErr)
	s.saved(ctx, errors.Join(s.resultsErr, s.writeReport()))
}

// saveAgain tries once more when results could not be saved a while ago, and says whether it tried.
func (s *scanner) saveAgain(ctx context.Context) bool {
	if s.saveErr == nil || time.Since(s.tried) < s.retry {
		return false
	}
	s.saveAll(ctx)
	return true
}

// keep adds a finished check to the results file.
func (s *scanner) keep(ctx context.Context, r record) {
	line, err := json.Marshal(r)
	if err == nil {
		_, err = s.out.Write(append(line, '\n'))
	}
	if err != nil {
		s.resultsErr = err
	}
	s.failed(ctx, err)
}

// failed notes a write that did not work. Only a full save makes up for it.
func (s *scanner) failed(ctx context.Context, err error) {
	if err != nil && s.saveErr == nil {
		s.saved(ctx, err)
	}
}

// saved shows or clears the warning at once, as a scan can take hours. Every later widget carries it too.
func (s *scanner) saved(ctx context.Context, err error) {
	changed := (err == nil) != (s.saveErr == nil)
	s.saveErr, s.tried = err, time.Now()
	if err != nil {
		log.Print(oneLine(fmt.Sprintf("results not saved, trying again in %s: %v", s.retry, err)))
	}
	if changed {
		s.setNotes()
		s.widget(ctx)
	}
}

// report writes the report file and publishes the results, last as an alert can take minutes.
func (s *scanner) report(ctx context.Context) {
	s.failed(ctx, s.writeReport())
	s.publish(ctx)
}

func (s *scanner) writeReport() error {
	if s.unloaded {
		return nil // the report from before says more than one without the stored results
	}
	count := map[check.Status]int{}
	var bad, unjudged strings.Builder
	for _, p := range slices.Sorted(maps.Keys(s.records)) {
		r := s.records[p]
		count[r.Status]++
		switch r.Status {
		case check.Bad:
			fmt.Fprintf(&bad, "%s\n    %s\n", oneLine(p), oneLine(strings.Join(r.Reasons, "; ")))
		case check.Unknown:
			fmt.Fprintf(&unjudged, "%s\n    %s\n", oneLine(p), oneLine(strings.Join(r.Notes, "; ")))
		}
	}
	head := fmt.Sprintf("%d ok, %d bad, %d could not be judged", count[check.OK], count[check.Bad], count[check.Unknown])
	if head != s.head {
		s.head = head
		log.Print(head)
	}
	return replaceFile(filepath.Join(s.data, reportName), head+"\n\nDamaged:\n"+bad.String()+"\nCould not be judged:\n"+unjudged.String())
}

func replaceFile(path, content string) error {
	if err := os.WriteFile(path+".new", []byte(content), 0o600); err != nil {
		return err
	}
	return os.Rename(path+".new", path)
}

// announce sends the widget, as every start must, trying for a minute while HolyArrs is still starting.
func (s *scanner) announce(ctx context.Context) {
	s.saveAll(ctx) // a restart must not let an alert out before it is known that results can be saved
	for wait := time.Second; ; wait *= 2 {
		s.checkSetup(ctx)
		if !s.publish(ctx) || wait > 32*time.Second {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

func runPlugin(ctx context.Context) error {
	s, err := newScanner(os.Getenv)
	if err != nil {
		return err
	}
	if s.host.target != "" {
		c := newImportChecker(s, os.Getenv)
		go c.serve(ctx)
		go s.servePages(ctx)
	}
	s.announce(ctx)
	s.scan(ctx, passEvery)
	return nil
}

// scan runs passes until stopped. A failed write must not end the plugin: HolyArrs would
// leave it off and import downloads unchecked.
func (s *scanner) scan(ctx context.Context, every time.Duration) {
	for s.waitForHours(ctx) {
		s.checkSetup(ctx)
		s.pass(ctx)
		for next := time.Now().Add(every); time.Now().Before(next); {
			wait := time.Until(next)
			if s.saveErr != nil {
				wait = min(wait, s.retry)
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(wait):
			}
			if s.saveAgain(ctx) {
				s.publish(ctx) // a widget that was not taken goes again, and alerts that waited go out
			}
		}
	}
}
