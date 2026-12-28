package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"maps"
	"os"
	"path/filepath"
	"time"
)

// readTries is how often the stored results must fail to be read, each time at least retry after the one
// before, until they are set aside. A passing fault has about an hour to go away.
const readTries = 6

// openResults is a variable so that a test can make a read fail partway.
var openResults = func(path string) (io.ReadCloser, error) { return os.Open(path) }

// renameResults is a variable so that a test can have the rename refused, even for root.
var renameResults = os.Rename

// errNoFolder marks a read that never reached the results file, so it says nothing against the file.
var errNoFolder = errors.New("no data folder")

// dataFolder is the folder the results are kept in, if it is there just now.
func (s *scanner) dataFolder() (fs.FileInfo, error) {
	dir, err := os.Stat(s.data)
	if err == nil && !dir.IsDir() {
		err = fmt.Errorf("%s is not a folder", s.data)
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errNoFolder, err)
	}
	return dir, nil
}

// load takes the stored results, all of them or none: lines read before a failure may be older
// than ones further on.
func (s *scanner) load() error {
	dir, err := s.dataFolder()
	if err != nil {
		return err
	}
	records := map[string]record{}
	f, err := openResults(filepath.Join(s.data, resultsName))
	if errors.Is(err, fs.ErrNotExist) {
		// No file means no results only if the folder stayed while it was looked for.
		now, err := s.dataFolder()
		if err == nil && !os.SameFile(dir, now) {
			err = fmt.Errorf("%w: it changed during the read", errNoFolder)
		}
		if err == nil {
			s.folder = dir
		}
		return err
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
			records[r.Path] = r
		}
		if errors.Is(err, io.EOF) {
			s.records, s.folder = records, dir
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// reload reads the stored results if that has not worked yet. Of two checks of a file the later one stays.
// A file that stays unreadable is renamed, so that alerts do not wait for ever.
// They are read again when the folder is not the one they came from, as when a disk is mounted over an empty one.
func (s *scanner) reload() error {
	if !s.unloaded {
		if s.folder == nil {
			return nil
		}
		dir, err := s.dataFolder()
		if err != nil || os.SameFile(dir, s.folder) {
			return err
		}
		s.unloaded = true
	}
	s.recMu.Lock()
	since := s.records
	err := s.load()
	if err == nil {
		if s.gone != nil {
			maps.DeleteFunc(s.records, func(p string, _ record) bool { return s.gone(p) })
		}
		for p, r := range since { // another folder may hold a newer check than one read before
			if stored, ok := s.records[p]; !ok || !stored.Checked.After(r.Checked) {
				s.records[p] = r
			}
		}
		s.unloaded, s.stuck, s.readFails = false, false, 0
	}
	s.recMu.Unlock()
	if err != nil {
		// A folder that is away or changing is not a try at the file, which must not be renamed for it.
		dir, dirErr := s.dataFolder()
		if dirErr != nil || errors.Is(err, errNoFolder) {
			return errors.Join(err, dirErr)
		}
		if s.folder == nil || !os.SameFile(dir, s.folder) { // tries at another folder's file do not count
			s.folder, s.readFails, s.readFailed = dir, 0, time.Time{}
		}
		if time.Since(s.readFailed) >= s.retry {
			s.readFails, s.readFailed = s.readFails+1, time.Now()
		}
		if s.readFails < readTries {
			return err
		}
		name, renameErr := s.moveResultsAside()
		if s.stuck = renameErr != nil; s.stuck {
			return errors.Join(err, renameErr)
		}
		log.Printf("results unreadable %d times, kept as %s and started anew: %v", s.readFails, name, err)
		s.setAside, s.unloaded = name, false
		s.setNotes()
	}
	return nil
}

// moveResultsAside renames the results file to a name not yet in use and returns that name.
func (s *scanner) moveResultsAside() (string, error) {
	name := "results.unreadable.jsonl"
	for n := 2; ; n++ {
		_, err := os.Lstat(filepath.Join(s.data, name))
		if errors.Is(err, fs.ErrNotExist) {
			break
		}
		if err != nil {
			return "", err
		}
		name = fmt.Sprintf("results.unreadable-%d.jsonl", n)
	}
	return name, renameResults(filepath.Join(s.data, resultsName), filepath.Join(s.data, name))
}
