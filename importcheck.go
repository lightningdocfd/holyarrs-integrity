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

// listMax is the most files HolyArrs names, side files included. The rest of a bigger pack cannot be told
// from its neighbours, so it is left to the library scan.
const listMax = 100

// showLapse is how long a show's rejection counts. A sound copy may never answer it: its name may say no
// episode, or no sound copy of that episode may arrive.
const showLapse = 30 * 24 * time.Hour

// The ways a file name says which episode it is. Absolute numbers ("Show - 015") are left out: a season can be
// written too many ways for two of them to be told apart safely.
var (
	seasonTag = regexp.MustCompile(`(?i)s(\d{1,4})[ ._-]?e(\d{1,4})`) // S01E02
	// what may follow it in a file of several: E03, -E03, & S01E03, or a bare -03. Here and in crossMore the
	// first group is a season written again, and the rest the episode.
	seasonMore = regexp.MustCompile(`(?i)^(?:(?:[ .]?[-+&][ .]?(?:s(\d{1,4})[ .-]?)?|[ .-]?)e(\d{1,4})|[-+](\d{1,3})\b)`)
	// releases that share an air date but hold different parts of the day
	partOfDay = regexp.MustCompile(`(?i)(?:^|[ .-])(?:part|pt|hour|prelims|main[ .]card)(?:$|[ .-]|\d)`)
	dateTag   = regexp.MustCompile(`(?:^|\D)((?:19|20)\d\d)[ .-](\d\d)[ .-](\d\d)(?:$|\D)`)
	crossTag  = regexp.MustCompile(`(?i)(?:^|[ .\[(-])(\d{1,2})x(\d{2,3})\b`) // 1x02
	crossMore = regexp.MustCompile(`(?i)^[x-](?:(\d{1,2})x)?(\d{2,3})\b`)
	// another episode written in a way not read above, so the file holds more than is known
	unread = regexp.MustCompile(`(?i)^(?:[-+&~,]|[ .](?:[&+~,]|and)[ .])[ .]?(?:e?\d+\b|\d{1,2}x\d)|s\d{1,4}[ ._-]?e\d|[ .-]\d{1,2}x(?:[01]\d{2}|\d{2})\b`)
)

// episodeIDs names the episodes a file holds, the same however its name writes them; none if it does not say.
func episodeIDs(file string) []string {
	return parseEpisodes(strings.TrimSuffix(file, filepath.Ext(file)))
}

// parseEpisodes reads a name without its extension. Where it is unclear it says nothing: a wrong match would
// give back a rejection that no sound copy answered.
func parseEpisodes(name string) []string {
	name = strings.ReplaceAll(name, "_", " ")
	num := func(s string) int { n, _ := strconv.Atoi(s); return n }
	// run reads the episodes that follow the first; each must be the next one, as a range hides those between
	run := func(season, first int, rest string, more *regexp.Regexp) []string {
		ids := []string{fmt.Sprintf("%dx%d", season, first)}
		for last := first; ; last++ {
			n := more.FindStringSubmatch(rest)
			if n == nil {
				break
			}
			// another season would need its own number
			if n[1] != "" && num(n[1]) != season || num(strings.Join(n[2:], "")) != last+1 {
				return nil
			}
			ids, rest = append(ids, fmt.Sprintf("%dx%d", season, last+1)), rest[len(n[0]):]
		}
		if unread.MatchString(rest) {
			return nil
		}
		return ids
	}
	if m := seasonTag.FindStringSubmatchIndex(name); m != nil {
		return run(num(name[m[2]:m[3]]), num(name[m[4]:m[5]]), name[m[1]:], seasonMore)
	}
	if m := dateTag.FindStringSubmatch(name); m != nil {
		if partOfDay.MatchString(name) {
			return nil
		}
		return []string{m[1] + "-" + m[2] + "-" + m[3]}
	}
	// "5.1x264" is sound and picture, not an episode
	if m := crossTag.FindStringSubmatchIndex(name); m != nil && name[m[4]:m[5]] != "264" && name[m[4]:m[5]] != "265" {
		return run(num(name[m[2]:m[3]]), num(name[m[4]:m[5]]), name[m[1]:], crossMore)
	}
	return nil
}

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

// rejection is one turned-down download and the episodes that were damaged, if the file's name says.
type rejection struct {
	Download int64    `json:"download"`
	Episodes []string `json:"episodes,omitempty"`
	Episode  string   `json:"episode,omitempty"` // as 0.4.3 and earlier wrote it
	At       int64    `json:"at,omitempty"`      // when, in Unix seconds; 0.4.3 and earlier did not say
}

func (r rejection) episodes() []string {
	if len(r.Episodes) > 0 {
		return r.Episodes
	}
	return parseEpisodes(r.Episode) // a stored tag, not a file name: "s01.e02" has no extension
}

type verdict struct {
	Answer string `json:"answer"`
	Reason string `json:"reason,omitempty"`
}

type target struct {
	path string
	info fs.FileInfo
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
	return target{path, info}, true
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
	full := len(list) >= listMax || p.ImportFiles == nil && len(p.Files) >= listMax
	var files []target
	for _, f := range list {
		if t, ok := c.resolve(f); ok {
			files = append(files, t)
		}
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
		if full {
			log.Printf("import check: download %d may have more files than HolyArrs names; those are not checked before import", p.DownloadID)
		}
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
	var sound []string // episodes of the files found sound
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
		episodes := episodeIDs(filepath.Base(f.path))
		if res.Status == check.Bad {
			if age := time.Since(f.info.ModTime()); age >= 0 && age < settle { // it may still be copying
				c.set(run, verdict{"wait", "looks damaged, checking again in a few minutes"})
				time.AfterFunc(settle-age, func() { c.drop(p.DownloadID, run) })
				return
			}
			log.Print(oneLine("import check: BAD " + f.path + ": " + strings.Join(res.Reasons, "; ")))
			c.set(run, c.turnDown(key, rejection{Download: p.DownloadID, Episodes: episodes, At: time.Now().Unix()}, filepath.Base(f.path)+": "+strings.Join(res.Reasons, "; ")))
			return
		}
		allOK = allOK && res.Status == check.OK
		sound = append(sound, episodes...)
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
	if !strings.HasPrefix(key, "movie|") { // a sound copy answers all of a movie's rejections
		m[key] = slices.DeleteFunc(m[key], func(old rejection) bool {
			return time.Since(time.Unix(old.At, 0)) > showLapse
		})
	}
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

// forget drops the counts a sound download answers: all of a movie's, or the same episodes of a show. A file
// of several episodes is answered once each has had a sound copy.
func (c *importChecker) forget(key string, movie bool, episodes []string) {
	m := c.rejects()
	var left []rejection
	changed := false
	for _, r := range m[key] {
		ids := r.episodes()
		wanted := slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return slices.Contains(episodes, id) })
		if movie || len(ids) > 0 && len(wanted) == 0 {
			changed = true
			continue
		}
		if len(wanted) < len(ids) {
			r.Episodes, r.Episode, changed = wanted, "", true
		}
		left = append(left, r)
	}
	if !changed {
		return
	}
	if m[key] = left; len(left) == 0 {
		delete(m, key)
	}
	if err := c.saveRejects(m); err != nil {
		log.Printf("rejection counts: %v", err)
	}
}
