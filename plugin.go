package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	resultsName = "results.jsonl"
	reportName  = "report.txt"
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
	data    string
	folders map[string]string
	jobs    int
	from    int // first hour the plugin may run; from == to means always
	to      int

	host host

	mu      sync.Mutex
	records map[string]record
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
	s := &scanner{data: getenv("HOLYARRS_PLUGIN_DATA"), jobs: 2, records: map[string]record{}}
	if err := json.Unmarshal([]byte(getenv("HOLYARRS_PLUGIN_FOLDERS")), &s.folders); err != nil || len(s.folders) == 0 {
		return nil, errors.New("no folders approved: give the plugin a movies or tv folder")
	}
	if n, err := strconv.Atoi(getenv("HOLYARRS_PLUGIN_SETTING_JOBS")); err == nil {
		s.jobs = min(max(n, 1), 8)
	}
	if t := strings.TrimSuffix(getenv("HOLYARRS_PLUGIN_TARGET"), "/"); t != "" {
		if !strings.Contains(t, "://") {
			t = "http://" + t
		}
		s.host = host{t, getenv("HOLYARRS_PLUGIN_TOKEN")}
	}
	var err error
	if s.from, s.to, err = parseHours(getenv("HOLYARRS_PLUGIN_SETTING_HOURS")); err != nil {
		log.Printf("%v; running at all hours", err)
	}
	return s, s.load()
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
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		var r record
		if json.Unmarshal(sc.Bytes(), &r) == nil && r.Path != "" { // a half-written last line is skipped
			s.records[r.Path] = r
		}
	}
	return sc.Err()
}

// find lists the video files, the folders not read in full or found empty, and whether every folder was located.
func (s *scanner) find(ctx context.Context) (files map[string]fs.FileInfo, complete, partial []string, located bool) {
	files, located = map[string]fs.FileInfo{}, true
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
		case <-time.After(time.Minute):
		}
	}
	return ctx.Err() == nil
}

// pass checks every new or changed file once and returns how many it checked.
func (s *scanner) pass(ctx context.Context) (int, error) {
	files, complete, partial, located := s.find(ctx)
	if ctx.Err() != nil {
		return 0, nil
	}
	// Forget deleted files and unapproved folders; a dropped mount must not erase what is known.
	maps.DeleteFunc(s.records, func(p string, _ record) bool {
		_, ok := files[p]
		return !ok && !under(p, partial) && (located || under(p, complete))
	})
	if err := s.save(); err != nil {
		return 0, err
	}
	out, err := os.OpenFile(filepath.Join(s.data, resultsName), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return 0, err
	}
	defer out.Close()

	var todo []string
	for _, p := range slices.Sorted(maps.Keys(files)) {
		age := time.Since(files[p].ModTime())
		if !s.current(p, files[p]) && (age >= settle || age < -24*time.Hour) { // a date over a day ahead is wrong, not fresh
			todo = append(todo, p)
		}
	}
	log.Printf("pass: %d video files, %d to check", len(files), len(todo))

	paths := make(chan string)
	var wg sync.WaitGroup
	var checked int
	var writeErr error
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
				line, err := json.Marshal(r)
				s.mu.Lock()
				if err == nil {
					_, err = out.Write(append(line, '\n'))
				}
				if err != nil {
					writeErr = err
				}
				s.records[p] = r
				checked++
				if res.Status == check.Bad {
					log.Printf("BAD %s: %s", p, strings.Join(res.Reasons, "; "))
				}
				if checked%100 == 0 {
					log.Printf("checked %d of %d", checked, len(todo))
					if err := s.report(ctx); err != nil {
						writeErr = err
					}
				}
				s.mu.Unlock()
			}
		})
	}
	for _, p := range todo {
		if !inWindow(time.Now().Hour(), s.from, s.to) {
			s.mu.Lock()
			err := s.report(ctx) // show what is known while paused
			s.mu.Unlock()
			if err != nil {
				log.Print(err)
			}
		}
		if !s.waitForHours(ctx) {
			break
		}
		paths <- p
	}
	close(paths)
	wg.Wait()
	return checked, errors.Join(writeErr, s.report(ctx))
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

func (s *scanner) report(ctx context.Context) error {
	count := map[check.Status]int{}
	var bad, unjudged strings.Builder
	for _, p := range slices.Sorted(maps.Keys(s.records)) {
		r := s.records[p]
		count[r.Status]++
		switch r.Status {
		case check.Bad:
			fmt.Fprintf(&bad, "%s\n    %s\n", p, strings.Join(r.Reasons, "; "))
		case check.Unknown:
			fmt.Fprintf(&unjudged, "%s\n    %s\n", p, strings.Join(r.Notes, "; "))
		}
	}
	head := fmt.Sprintf("%d ok, %d bad, %d could not be judged", count[check.OK], count[check.Bad], count[check.Unknown])
	log.Print(head)
	s.publish(ctx)
	return replaceFile(filepath.Join(s.data, reportName), head+"\n\nDamaged:\n"+bad.String()+"\nCould not be judged:\n"+unjudged.String())
}

func replaceFile(path, content string) error {
	if err := os.WriteFile(path+".new", []byte(content), 0o600); err != nil {
		return err
	}
	return os.Rename(path+".new", path)
}

func runPlugin(ctx context.Context) error {
	s, err := newScanner(os.Getenv)
	if err != nil {
		return err
	}
	s.publish(ctx) // the widget must be sent again on every start
	for {
		if !s.waitForHours(ctx) {
			return nil
		}
		if _, err := s.pass(ctx); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(passEvery):
		}
	}
}
