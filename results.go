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

// load takes the stored results, all of them or none: lines read before a failure may be older
// than ones further on.
func (s *scanner) load() error {
	records := map[string]record{}
	f, err := openResults(filepath.Join(s.data, resultsName))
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
			records[r.Path] = r
		}
		if errors.Is(err, io.EOF) {
			s.records = records
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// reload reads the stored results if that has not worked yet. What was checked since is newer and stays.
// A file that stays unreadable is renamed, so that alerts do not wait for ever.
func (s *scanner) reload() error {
	if !s.unloaded {
		return nil
	}
	s.recMu.Lock()
	since := s.records
	err := s.load()
	if err == nil {
		if s.gone != nil {
			maps.DeleteFunc(s.records, func(p string, _ record) bool { return s.gone(p) })
		}
		maps.Copy(s.records, since)
		s.unloaded = false
	}
	s.recMu.Unlock()
	if err != nil {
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
