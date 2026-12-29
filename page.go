package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"log"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lightningdocfd/holyarrs-integrity/check"
)

const pageFiles = 200 // keeps the page well under HolyArrs' 1 MB

var (
	//go:embed web/index.html
	indexHTML string
	//go:embed web/app.js
	appJS string
)

type damaged struct {
	Name     string   `json:"name"`
	Paths    []string `json:"paths"` // resolved, then as approved when that differs
	Places   []place  `json:"places"`
	Reasons  string   `json:"reasons"`
	Short    string   `json:"short"`
	Size     int64    `json:"size"`     // with Modified, proves at press time that a file is the judged one
	Modified string   `json:"modified"` // nanoseconds, a string as it exceeds what a script's number holds
}

// place is a file as HolyArrs names it to a plugin; nested folders give one file several.
type place struct {
	Folder string `json:"folder"`
	Path   string `json:"path"`
}

// statFile is a variable so that a test can act while the page looks at its files.
var statFile = os.Stat

// replaced reports whether the file now at a record's path is not the one that was judged.
func (r record) replaced() bool {
	info, err := statFile(r.Path)
	return err == nil && (info.Size() != r.Size || info.ModTime().UnixNano() != r.ModTime)
}

type fileAnswer struct {
	Status int    `json:"status"`
	Type   string `json:"type,omitempty"`
	Body   []byte `json:"body,omitempty"`
}

// damagedList is what the page shows, newest findings first, and the notes as they were when the list was
// taken: a read that finishes meanwhile must not clear its note from a list made without it.
func (s *scanner) damagedList() (list []damaged, more int, notes []string) {
	s.recMu.RLock()
	notes = s.notes
	var bad []record
	for _, p := range slices.Sorted(maps.Keys(s.records)) {
		if r := s.records[p]; r.Status == check.Bad && r.Rules == rulesVersion { // older checks may have been wrong, so it is judged again first
			bad = append(bad, r)
		}
	}
	s.recMu.RUnlock()
	bad = slices.DeleteFunc(bad, record.replaced) // a new copy must not be offered for replacement
	slices.SortStableFunc(bad, func(a, b record) int { return b.Checked.Compare(a.Checked) })
	more = max(len(bad)-pageFiles, 0)
	list = []damaged{}
	for _, r := range bad[:len(bad)-more] {
		d := damaged{Name: filepath.Base(r.Path), Paths: []string{r.Path}, Places: []place{}, Reasons: strings.Join(r.Reasons, "; "), Short: short(r.Reasons), Size: r.Size, Modified: strconv.FormatInt(r.ModTime, 10)}
		for _, name := range slices.Sorted(maps.Keys(s.approved)) {
			dir := s.approved[name]
			root, err := filepath.EvalSymlinks(dir)
			if err != nil {
				root = filepath.Clean(dir)
			}
			if rel, err := filepath.Rel(root, r.Path); err == nil && filepath.IsLocal(rel) {
				d.Places = append(d.Places, place{name, filepath.ToSlash(rel)})
				if p := filepath.Join(dir, rel); !slices.Contains(d.Paths, p) {
					d.Paths = append(d.Paths, p)
				}
			}
		}
		list = append(list, d)
	}
	return list, more, notes
}

func (s *scanner) pageFile(path string) fileAnswer {
	switch strings.TrimPrefix(path, "/") {
	case "index.html":
		list, more, notes := s.damagedList()
		data, err := json.Marshal(map[string]any{"files": list, "more": more, "notes": notes, "waiting": s.waiting()}) // escapes <, so it cannot end its element
		if err != nil {
			log.Printf("page: %v", err)
			return fileAnswer{Status: http.StatusInternalServerError}
		}
		// one pass, so nothing in the data is expanded again; the script is inline because the frame may not fetch it
		page := strings.NewReplacer("__DATA__", string(data), "__APP__", appJS).Replace(indexHTML)
		return fileAnswer{http.StatusOK, "text/html; charset=utf-8", []byte(page)}
	}
	return fileAnswer{Status: http.StatusNotFound}
}

// servePages declares the page, then hands HolyArrs its files.
func (s *scanner) servePages(ctx context.Context) {
	pages := []map[string]string{{"id": "damaged", "title": "Damaged files", "file": "index.html"}}
	for wait := time.Second; ; wait = min(2*wait, time.Minute) {
		err := s.host.send(ctx, 8*time.Second, http.MethodPut, hookBase+"pages", pages)
		if err == nil {
			break
		}
		log.Printf("pages: %v", err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
	s.host.poll(ctx, "pages", func(j hookJob) {
		var p struct {
			Path string `json:"path"`
		}
		if j.Op != "file" || json.Unmarshal(j.Payload, &p) != nil {
			s.host.reply(ctx, "pages", j.ID, nil, "unknown request")
			return
		}
		s.host.reply(ctx, "pages", j.ID, s.pageFile(p.Path), "")
	})
}
