package main

import (
	"encoding/json"
	"errors"
	"io/fs"
	"log"
	"maps"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// alertList is what has been alerted about, by alert key and modification time. It is kept in memory too, as
// the data folder, with its file, may drop away or give place to another.
type alertList struct {
	mu      sync.Mutex // a message on its way takes back what it noted if it is refused
	known   map[string]int64
	refused map[string]refusal // entries a list may still hold although their message was not taken
	unsaved bool               // the list could not be rewritten after a message was not taken
	tried   time.Time          // when that was last tried
}

type refusal struct {
	at     int64
	folder fs.FileInfo // the same entry in another folder's list is from a message that was taken
}

// readAlerted adds the alert list in the data folder to the one in memory, which wins, as the file may be
// missing or older. It returns that and what the file holds.
func (s *scanner) readAlerted() (known, stored map[string]int64) {
	s.alerts.mu.Lock()
	defer s.alerts.mu.Unlock()
	return s.mergeAlerted()
}

// mergeAlerted is readAlerted for a caller that holds alerts.mu.
func (s *scanner) mergeAlerted() (known, stored map[string]int64) {
	b, err := os.ReadFile(filepath.Join(s.data, alertedName))
	if err == nil {
		err = json.Unmarshal(b, &stored)
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		log.Printf("alert list unreadable, starting again: %v", err)
	}
	folder, folderErr := s.dataFolder()
	known = map[string]int64{}
	for key, at := range stored {
		if r, ok := s.alerts.refused[key]; ok && r.at == at && folderErr == nil && os.SameFile(folder, r.folder) {
			continue
		}
		known[key] = at
	}
	maps.Copy(known, s.alerts.known)
	s.alerts.known = known
	return known, stored
}

// noteAlerted saves the list and takes it as the one in memory.
func (s *scanner) noteAlerted(now map[string]int64) error {
	s.alerts.mu.Lock()
	defer s.alerts.mu.Unlock()
	if err := saveAlerted(filepath.Join(s.data, alertedName), now); err != nil {
		return err
	}
	s.alerts.known, s.alerts.unsaved = now, false
	return nil
}

// takeBack undoes what noteAlerted noted for a message that was not taken. The folder may be another by now,
// so its list is merged, not replaced with the one from before.
func (s *scanner) takeBack(sent, before map[string]int64, folder fs.FileInfo) {
	s.alerts.mu.Lock()
	defer s.alerts.mu.Unlock()
	if s.alerts.refused == nil {
		s.alerts.refused = map[string]refusal{}
	}
	known := maps.Clone(s.alerts.known)
	for key, at := range sent {
		if old, ok := before[key]; ok {
			known[key] = old
		} else {
			delete(known, key)
		}
		s.alerts.refused[key] = refusal{at, folder}
	}
	s.alerts.known = known
	s.alerts.unsaved = true
	s.rewriteAlerted()
}

// rewriteAlerted writes the list without what was taken back. The caller holds alerts.mu.
func (s *scanner) rewriteAlerted() {
	known, _ := s.mergeAlerted()
	s.alerts.tried = time.Now()
	if err := saveAlerted(filepath.Join(s.data, alertedName), known); err != nil {
		log.Printf("alert list: %v", err) // the entries are passed over until it can be saved
		return
	}
	s.alerts.unsaved = false
}

// retryAlerted rewrites the list if that is still to be done and was last tried at least wait ago. A restart
// before it is done would take the entries for alerted about. It says whether it is still to be done.
func (s *scanner) retryAlerted(wait time.Duration) bool {
	s.alerts.mu.Lock()
	defer s.alerts.mu.Unlock()
	if s.alerts.unsaved && time.Since(s.alerts.tried) >= wait {
		s.rewriteAlerted()
	}
	return s.alerts.unsaved
}
