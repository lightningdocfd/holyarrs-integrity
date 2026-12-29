package main

import (
	"encoding/json"
	"errors"
	"io/fs"
	"log"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"
)

// alertList is what has been alerted about, by alert key and modification time. It is kept in memory too, as
// the data folder, with its file, may drop away or give place to another.
type alertList struct {
	mu      sync.Mutex // a message on its way takes back what it noted if it is refused
	known   map[string]int64
	refused map[string][]refusal // entries lists may still hold although their message was not taken
	unsaved bool                 // the last write of the list did not work
	tried   time.Time            // when it was last tried
}

type refusal struct {
	at     int64
	folder fs.FileInfo // the same entry in another folder's list is from a message that was taken
}

// refusedIn reports whether the folder's list may hold this entry although its message was not taken.
func (a *alertList) refusedIn(folder fs.FileInfo, key string, at int64) bool {
	return slices.ContainsFunc(a.refused[key], func(r refusal) bool { return r.at == at && os.SameFile(folder, r.folder) })
}

// forget drops the refusals that match.
func (a *alertList) forget(match func(key string, r refusal) bool) {
	for key, list := range a.refused {
		if list = slices.DeleteFunc(list, func(r refusal) bool { return match(key, r) }); len(list) > 0 {
			a.refused[key] = list
		} else {
			delete(a.refused, key)
		}
	}
}

// readAlerted adds the alert list in the data folder to the one in memory, which wins, as the file may be
// missing or older. It returns that and what the file holds, less what was refused.
func (s *scanner) readAlerted() (known, listed map[string]int64) {
	s.alerts.mu.Lock()
	defer s.alerts.mu.Unlock()
	known, listed, _ = s.mergeAlerted()
	return known, listed
}

// mergeAlerted is readAlerted for a caller that holds alerts.mu. It also says whether the file holds just
// what is listed, in a folder that is there.
func (s *scanner) mergeAlerted() (known, listed map[string]int64, clean bool) {
	var stored map[string]int64
	b, err := os.ReadFile(filepath.Join(s.data, alertedName))
	if err == nil {
		err = json.Unmarshal(b, &stored)
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		log.Printf("alert list unreadable, starting again: %v", err)
	}
	folder, folderErr := s.dataFolder()
	listed = map[string]int64{}
	for key, at := range stored {
		if folderErr != nil || !s.alerts.refusedIn(folder, key, at) {
			listed[key] = at
		}
	}
	known = maps.Clone(listed)
	maps.Copy(known, s.alerts.known)
	s.alerts.known = known
	return known, listed, len(listed) == len(stored)
}

// writeAlerted saves a list made without what was refused, so the folder it lands in holds none of that. The
// caller holds alerts.mu.
func (s *scanner) writeAlerted(list map[string]int64) error {
	s.alerts.tried = time.Now()
	before, beforeErr := s.dataFolder()
	err := saveAlerted(filepath.Join(s.data, alertedName), list)
	if s.alerts.unsaved = err != nil; err != nil {
		return err
	}
	if after, err := s.dataFolder(); beforeErr == nil && err == nil && os.SameFile(before, after) {
		s.alerts.forget(func(_ string, r refusal) bool { return os.SameFile(after, r.folder) })
	}
	return nil
}

// noteAlerted saves the list and takes it as the one in memory.
func (s *scanner) noteAlerted(now map[string]int64) error {
	s.alerts.mu.Lock()
	defer s.alerts.mu.Unlock()
	if err := s.writeAlerted(now); err != nil {
		return err
	}
	s.alerts.known = now
	return nil
}

// delivered forgets earlier refusals of entries whose message has now gone out.
func (s *scanner) delivered(sent map[string]int64) {
	s.alerts.mu.Lock()
	defer s.alerts.mu.Unlock()
	s.alerts.forget(func(key string, r refusal) bool { at, ok := sent[key]; return ok && at == r.at })
}

// takeBack undoes what noteAlerted noted for a message that was not taken. The folder may be another by now,
// so its list is merged, not replaced with the one from before.
func (s *scanner) takeBack(sent, before map[string]int64, folder fs.FileInfo) {
	s.alerts.mu.Lock()
	defer s.alerts.mu.Unlock()
	if s.alerts.refused == nil {
		s.alerts.refused = map[string][]refusal{}
	}
	known := maps.Clone(s.alerts.known)
	for key, at := range sent {
		if old, ok := before[key]; ok {
			known[key] = old
		} else {
			delete(known, key)
		}
		s.alerts.refused[key] = append(s.alerts.refused[key], refusal{at, folder})
	}
	s.alerts.known = known
	s.rewriteAlerted()
}

// rewriteAlerted writes the list without what was taken back. The caller holds alerts.mu.
func (s *scanner) rewriteAlerted() {
	known, _, _ := s.mergeAlerted()
	if err := s.writeAlerted(known); err != nil {
		log.Printf("alert list: %v", err) // the entries are passed over until it can be saved
	}
}

// retryAlerted writes the list if the last write did not work, or if the folder there now holds entries that
// were taken back, and it was last tried at least wait ago. A restart reads only the file. It says whether
// there may still be something to write.
func (s *scanner) retryAlerted(wait time.Duration) bool {
	s.alerts.mu.Lock()
	defer s.alerts.mu.Unlock()
	if (s.alerts.unsaved || len(s.alerts.refused) > 0) && time.Since(s.alerts.tried) >= wait {
		if _, _, clean := s.mergeAlerted(); s.alerts.unsaved || !clean {
			s.rewriteAlerted()
		}
	}
	return s.alerts.unsaved || len(s.alerts.refused) > 0
}
