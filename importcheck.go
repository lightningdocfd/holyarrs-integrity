package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lightningdocfd/holyarrs-integrity/check"
)

const rejectsName = "rejects.json"

// listMax is the most files HolyArrs names, side files included; a big pack has more.
const listMax = 100

var episodeTag = regexp.MustCompile(`(?i)s\d{1,2}(?:[ ._-]?e\d{1,3})+`)

// sampleName finds samples, which HolyArrs does not import.
var sampleName = regexp.MustCompile(`(?i)(^|[/._ -])samples?([/._ -]|$)`)

type jobFile struct {
	Folder string `json:"folder"`
	Path   string `json:"path"`
}

type importPayload struct {
	DownloadID int64     `json:"download_id"`
	Kind       string    `json:"kind"`
	Title      string    `json:"title"`
	Files      []jobFile `json:"files"`
	// raw, so that a null list (nothing to import) differs from no list
	ImportFiles json.RawMessage `json:"import_files"`
}

// rejection is one turned-down download and the episode that was damaged, if its name says.
type rejection struct {
	Download int64  `json:"download"`
	Episode  string `json:"episode,omitempty"`
}

type verdict struct {
	Answer string `json:"answer"`
	Reason string `json:"reason,omitempty"`
}

type target struct {
	path     string
	info     fs.FileInfo
	unlisted bool // found beside the files HolyArrs named
}

type importRun struct {
	sig    string
	cancel context.CancelFunc
	now    verdict // "wait" with progress until the check ends
}

// importChecker answers the import check; the answer and wait flow is
// adapted from https://github.com/futureaeons/holyarrs-music-checks (MIT)
type importChecker struct {
	s          *scanner
	enabled    bool
	maxRejects int
	check      func(context.Context, string) check.Result
	turn       chan struct{} // one download checked at a time

	mu   sync.Mutex
	runs map[int64]*importRun
}

func newImportChecker(s *scanner, getenv func(string) string) *importChecker {
	c := &importChecker{s: s, maxRejects: 3, check: check.File, turn: make(chan struct{}, 1), runs: map[int64]*importRun{}}
	c.enabled, _ = strconv.ParseBool(getenv("HOLYARRS_PLUGIN_SETTING_CHECK_DOWNLOADS"))
	if n, err := strconv.Atoi(getenv("HOLYARRS_PLUGIN_SETTING_MAX_REJECTS")); err == nil && n >= 0 {
		c.maxRejects = n
	}
	return c
}

func (c *importChecker) serve(ctx context.Context) {
	c.s.host.poll(ctx, "import-check", func(j hookJob) {
		var p importPayload
		if !c.enabled {
			c.s.host.reply(ctx, "import-check", j.ID, verdict{Answer: "pass"}, "")
		} else if err := json.Unmarshal(j.Payload, &p); err != nil || p.DownloadID == 0 {
			c.s.host.reply(ctx, "import-check", j.ID, nil, "the job could not be read")
		} else {
			c.s.host.reply(ctx, "import-check", j.ID, c.ask(ctx, p), "")
		}
	})
}

// resolve finds a job file inside its approved folder, refusing any path that leaves it.
func (c *importChecker) resolve(f jobFile) (target, bool) {
	dir, rel := c.s.approved[f.Folder], filepath.FromSlash(f.Path)
	if dir == "" || !filepath.IsLocal(rel) || !videoExt[strings.ToLower(filepath.Ext(rel))] {
		return target{}, false
	}
	root, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return target{}, false
	}
	path, err := filepath.EvalSymlinks(filepath.Join(root, rel))
	if err != nil || !under(path, []string{root}) {
		return target{}, false
	}
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return target{}, false
	}
	return target{path: path, info: info}, true
}

// besides finds the other videos in the folders of a download whose list was cut short.
func (c *importChecker) besides(files []target) (more []target) {
	known := map[string]bool{}
	for _, t := range files {
		known[t.path] = true
	}
	for name, dir := range c.s.approved {
		root, err := filepath.EvalSymlinks(dir)
		if err != nil {
			continue
		}
		done := map[string]bool{}
		for _, t := range files {
			in := filepath.Dir(t.path)
			if done[in] || !under(in, []string{root}) { // not the top, where other downloads may lie
				continue
			}
			done[in] = true
			entries, err := os.ReadDir(in)
			if err != nil {
				log.Printf("import check: %v", err)
			}
			for _, e := range entries {
				rel, err := filepath.Rel(root, filepath.Join(in, e.Name()))
				if err != nil || sampleName.MatchString(e.Name()) {
					continue
				}
				if t, ok := c.resolve(jobFile{name, filepath.ToSlash(rel)}); ok && !known[t.path] {
					known[t.path], t.unlisted = true, true
					more = append(more, t)
				}
			}
		}
	}
	return more
}

// ask starts the check of a download, or says how far it has got.
func (c *importChecker) ask(ctx context.Context, p importPayload) verdict {
	list := p.Files
	if p.ImportFiles == nil { // older HolyArrs: the list is the whole download
		list = slices.DeleteFunc(slices.Clone(list), func(f jobFile) bool { return sampleName.MatchString(f.Path) })
	} else {
		list = nil
		if err := json.Unmarshal(p.ImportFiles, &list); err != nil {
			log.Printf("import check: import_files: %v", err)
		}
	}
	var files []target
	for _, f := range list {
		if t, ok := c.resolve(f); ok {
			files = append(files, t)
		}
	}
	if len(list) >= listMax {
		files = append(files, c.besides(files)...)
	}
	slices.SortFunc(files, func(a, b target) int { return strings.Compare(a.path, b.path) }) // the order asked in may vary
	var sig strings.Builder
	for _, t := range files {
		fmt.Fprintf(&sig, "%q %d %d\n", t.path, t.info.Size(), t.info.ModTime().UnixNano())
	}
	if len(files) == 0 {
		return verdict{Answer: "pass"}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	run := c.runs[p.DownloadID]
	if run == nil || run.sig != sig.String() {
		if run != nil {
			run.cancel()
		}
		child, cancel := context.WithCancel(ctx)
		run = &importRun{sig: sig.String(), cancel: cancel, now: verdict{"wait", "waiting to check for damage"}}
		c.runs[p.DownloadID] = run
		go c.run(child, run, p, files)
	}
	return run.now
}

func (c *importChecker) set(run *importRun, v verdict) {
	c.mu.Lock()
	defer c.mu.Unlock()
	run.now = v
}

// drop forgets a run, so the download is checked again when next asked about.
func (c *importChecker) drop(id int64, run *importRun) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.runs[id] == run {
		delete(c.runs, id)
	}
}

func (c *importChecker) run(ctx context.Context, run *importRun, p importPayload, files []target) {
	defer run.cancel()
	select {
	case c.turn <- struct{}{}:
		defer func() { <-c.turn }()
	case <-ctx.Done():
		return
	}
	key := strings.ToLower(p.Kind + "|" + p.Title)
	var sound []string // episode tags of the files found sound
	allOK := true
	for i, f := range files {
		c.set(run, verdict{"wait", fmt.Sprintf("checking for damage, file %d of %d", i+1, len(files))})
		res := c.check(ctx, f.path)
		if ctx.Err() != nil {
			return
		}
		after, err := os.Stat(f.path)
		if err != nil || after.Size() != f.info.Size() || !after.ModTime().Equal(f.info.ModTime()) {
			c.drop(p.DownloadID, run) // changed underneath
			return
		}
		episode := strings.ToLower(episodeTag.FindString(filepath.Base(f.path)))
		if res.Status == check.Bad {
			if age := time.Since(f.info.ModTime()); age >= 0 && age < settle { // it may still be copying
				c.set(run, verdict{"wait", "looks damaged, checking again in a few minutes"})
				time.AfterFunc(settle-age, func() { c.drop(p.DownloadID, run) })
				return
			}
			log.Print(oneLine("import check: BAD " + f.path + ": " + strings.Join(res.Reasons, "; ")))
			if f.unlisted { // HolyArrs may not mean to import it, so a person decides
				c.set(run, verdict{"review", clean("damaged video in this big download: "+filepath.Base(f.path)+": "+strings.Join(res.Reasons, "; "), 200)})
				return
			}
			c.set(run, c.turnDown(key, rejection{p.DownloadID, episode}, filepath.Base(f.path)+": "+strings.Join(res.Reasons, "; ")))
			return
		}
		allOK = allOK && res.Status == check.OK
		sound = append(sound, episode)
	}
	if allOK {
		c.forget(key, p.Kind == "movie", sound)
	}
	c.set(run, verdict{Answer: "pass"})
}

func (c *importChecker) rejects() map[string][]rejection {
	m := map[string][]rejection{}
	b, err := os.ReadFile(filepath.Join(c.s.data, rejectsName))
	if err == nil {
		err = json.Unmarshal(b, &m)
	}
	if err != nil && !os.IsNotExist(err) {
		log.Printf("rejection counts unreadable, starting again: %v", err)
		return map[string][]rejection{}
	}
	return m
}

func (c *importChecker) saveRejects(m map[string][]rejection) error {
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return replaceFile(filepath.Join(c.s.data, rejectsName), string(b))
}

// turnDown rejects a damaged download, or sends it to Review once the title has been rejected too often.
func (c *importChecker) turnDown(key string, r rejection, why string) verdict {
	m := c.rejects()
	review := verdict{"review", clean("damaged video, not rejected again: "+why, 200)}
	if !slices.ContainsFunc(m[key], func(old rejection) bool { return old.Download == r.Download }) {
		if len(m[key]) >= c.maxRejects {
			return review
		}
		m[key] = append(m[key], r)
		if err := c.saveRejects(m); err != nil {
			log.Printf("rejection counts: %v", err)
			return review // uncounted rejections could repeat for ever
		}
	}
	return verdict{"reject", clean("damaged video: "+why, 200)}
}

// forget drops the counts a sound download answers: all of a movie's, or the same episodes of a show.
func (c *importChecker) forget(key string, movie bool, episodes []string) {
	m := c.rejects()
	before := len(m[key])
	left := slices.DeleteFunc(m[key], func(r rejection) bool {
		return movie || r.Episode != "" && slices.Contains(episodes, r.Episode)
	})
	if len(left) == before {
		return
	}
	if m[key] = left; len(left) == 0 {
		delete(m, key)
	}
	if err := c.saveRejects(m); err != nil {
		log.Printf("rejection counts: %v", err)
	}
}
