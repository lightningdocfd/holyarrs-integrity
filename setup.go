package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"time"
)

const (
	setupFilms  = 10 // films looked for, more while none is found
	setupTitles = 60 // titles asked about at most
)

// get reads one of HolyArrs' own routes into out.
func (h host) get(ctx context.Context, path string, out any) error {
	status, body, err := h.do(ctx, 20*time.Second, http.MethodGet, path, nil)
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return fmt.Errorf("GET %s: %d", path, status)
	}
	return json.Unmarshal(body, out)
}

// filmsFound counts HolyArrs' films that sit where the movies folder says they should.
func (s *scanner) filmsFound(ctx context.Context) (seen, found int, err error) {
	var list struct {
		Titles []struct {
			ID   int64
			Kind string
		}
	}
	if err := s.host.get(ctx, "/api/v1/titles?kind=movie", &list); err != nil {
		return 0, 0, err
	}
	asked := 0
	for _, t := range list.Titles {
		if t.Kind != "movie" || seen >= setupFilms && found > 0 || asked >= setupTitles { // the first films may be in another Library folder
			continue
		}
		asked++
		var copies struct {
			Files []struct {
				RelativePath string
				Size         int64
			}
		}
		if err := s.host.get(ctx, fmt.Sprintf("/api/v1/titles/%d/copies", t.ID), &copies); err != nil {
			return 0, 0, err
		}
		for _, f := range copies.Files {
			rel := filepath.FromSlash(f.RelativePath)
			if !filepath.IsLocal(rel) {
				continue
			}
			seen++
			if info, err := os.Stat(filepath.Join(s.approved["movies"], rel)); err == nil && info.Size() == f.Size {
				found++
			}
		}
	}
	return seen, found, nil
}

// checkSetup notes folder mistakes that would stop a repair, for the widget and the page.
func (s *scanner) checkSetup(ctx context.Context) {
	if s.host.target == "" || ctx.Err() != nil {
		return
	}
	seen, found, err := s.filmsFound(ctx)
	switch {
	case err != nil: // what the last check found still stands
		log.Printf("folder check: %v", err)
	default:
		s.filmsElsewhere = seen >= 3 && found == 0
		log.Printf("folder check: %d of %d films found in the movies folder", found, seen)
	}
	s.setNotes()
}

// setNotes rebuilds the notes from what is known.
func (s *scanner) setNotes() {
	notes := s.currentNotes()
	for _, n := range notes {
		log.Print(n)
	}
	s.recMu.Lock()
	s.notes = notes
	s.recMu.Unlock()
}

// currentNotes is what there is to warn about just now.
func (s *scanner) currentNotes() (notes []string) {
	if s.filmsElsewhere {
		notes = append(notes, "Films cannot be replaced: for movies, approve the folder HolyArrs uses as its movie library.")
	}
	if s.setAside != "" {
		notes = append(notes, "Stored results could not be read. The old file is kept as "+s.setAside+" in the plugin's data folder, and a new one was started.")
	}
	switch {
	case errors.Is(s.resultsErr, errNoFolder):
		notes = append(notes, "Results are not saved and alerts wait: the plugin's data folder cannot be reached. Check the disk with HolyArrs' config folder.")
	case s.unloaded && s.stuck:
		notes = append(notes, "Stored results cannot be read or renamed, so alerts wait: check that the plugin's data folder can be written and its disk is not full or read-only.")
	case s.unloaded && s.resultsErr != nil:
		notes = append(notes, "Stored results cannot be read, so alerts wait: check who may read results.jsonl. After about an hour it is renamed and kept.")
	case s.unloaded:
		notes = append(notes, "Stored results are not read yet, so this list may be incomplete.")
	case s.saveErr != nil:
		notes = append(notes, "Results cannot be saved: check that the disk with HolyArrs' config folder is not full or read-only.")
	}
	if s.checkDownloads && s.downloads == "" {
		notes = append(notes, "Downloads are not checked: approve a downloads folder, or turn Check downloads off.")
	}
	return notes
}
