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
	"slices"
	"strings"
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

// sameFolder checks that the data folder is still the one seen before.
func (s *scanner) sameFolder(before fs.FileInfo) error {
	now, err := s.dataFolder()
	if err == nil && !os.SameFile(before, now) {
		err = fmt.Errorf("%w: it changed during the read", errNoFolder)
	}
	return err
}

// load takes the stored results. It is for before anything else reads s.records.
func (s *scanner) load() error {
	records, dir, err := s.read()
	if err == nil {
		s.records, s.folder = records, dir
	}
	return err
}

// read returns the stored results, all of them or none: lines read before a failure may be older
// than ones further on. It also returns the folder they are in. It changes nothing, so it needs no lock.
func (s *scanner) read() (map[string]record, fs.FileInfo, error) {
	dir, err := s.dataFolder()
	if err != nil {
		return nil, nil, err
	}
	records := map[string]record{}
	f, err := openResults(filepath.Join(s.data, resultsName))
	if errors.Is(err, fs.ErrNotExist) {
		// No file means no results only if the folder stayed while it was looked for.
		if err := s.sameFolder(dir); err != nil {
			return nil, nil, err
		}
		return records, dir, nil
	}
	if err != nil {
		return nil, nil, err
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
			// Saving goes by path, so what was read must be from the folder that is there now.
			if err := s.sameFolder(dir); err != nil {
				return nil, nil, err
			}
			return records, dir, nil
		}
		if err != nil {
			return nil, nil, err
		}
	}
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
	// The folder is held open from the check to the rename, so that one swapped meanwhile is not saved over.
	root, err := os.OpenRoot(s.data)
	if err != nil {
		return fmt.Errorf("%w: %w", errNoFolder, err)
	}
	defer root.Close()
	if s.folder != nil {
		dir, err := root.Stat(".")
		if err != nil {
			return fmt.Errorf("%w: %w", errNoFolder, err)
		}
		if !os.SameFile(dir, s.folder) {
			return fmt.Errorf("%w: it changed since the results were read", errNoFolder)
		}
	}
	if err := root.WriteFile(resultsName+".new", []byte(b.String()), 0o600); err != nil {
		return err
	}
	return root.Rename(resultsName+".new", resultsName)
}

// startingRead drops what was wrong before, which is not what keeps the page from being complete while a
// folder that has returned or changed is read.
func (s *scanner) startingRead() {
	s.stuck, s.resultsErr = false, nil
	s.setNotes()
}

// reload reads the stored results if that has not worked yet. Of two checks of a file the later one stays.
// A file that stays unreadable is renamed, so that alerts do not wait for ever.
// They are read again when the folder is not the one they came from, as when a disk is mounted over an empty one.
// The read holds only loadMu, so a slow disk does not keep the page waiting.
func (s *scanner) reload() error {
	s.loadMu.Lock()
	defer s.loadMu.Unlock()
	if !s.unloaded {
		if s.folder == nil {
			return nil
		}
		dir, err := s.dataFolder()
		if err != nil || os.SameFile(dir, s.folder) {
			return err
		}
		s.unloaded = true
		s.startingRead()
	} else if dir, err := s.dataFolder(); err == nil &&
		(errors.Is(s.resultsErr, errNoFolder) || s.folder != nil && !os.SameFile(dir, s.folder)) {
		s.startingRead()
	}
	records, dir, err := s.read()
	if err == nil {
		s.recMu.Lock()
		if s.gone != nil {
			maps.DeleteFunc(records, func(p string, _ record) bool { return s.gone(p) })
		}
		// As they are now, not as they were before the read. Another folder may hold a newer check.
		for p, r := range s.records {
			if stored, ok := records[p]; !ok || !stored.Checked.After(r.Checked) {
				records[p] = r
			}
		}
		s.records, s.folder = records, dir
		s.unloaded, s.stuck, s.readFails = false, false, 0
		s.recMu.Unlock()
		s.setNotes()
	}
	if err != nil {
		// A folder that is away or changing is not a try at the file, which must not be renamed for it.
		dir, dirErr := s.dataFolder()
		if dirErr != nil || errors.Is(err, errNoFolder) {
			return errors.Join(err, dirErr)
		}
		if s.folder == nil || !os.SameFile(dir, s.folder) { // tries at another folder's file do not count
			s.folder, s.readFails, s.readFailed, s.stuck = dir, 0, time.Time{}, false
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
		s.setAside, s.unloaded, s.readFails = name, false, 0 // the new file starts with no tries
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
