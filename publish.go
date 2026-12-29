package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"maps"
	"net/http"
	"net/http/httptrace"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/lightningdocfd/holyarrs-integrity/check"
)

const (
	alertedName = "alerted.json"
	widgetRows  = 20 // the most rows a Home widget card takes

	// alertWait outlasts HolyArrs' own tries: up to five minutes for each alert service that is down, one
	// after another. Hanging up sooner also ends the message to the services after it.
	alertWait = 15 * time.Minute
)

// errNotTaken marks a message HolyArrs did not take, so sending it again cannot repeat it.
var errNotTaken = errors.New("not taken")

// host is HolyArrs as the plugin reaches it; a zero host publishes nothing.
type host struct{ target, token string }

func (h host) send(ctx context.Context, wait time.Duration, method, path string, body any) error {
	_, _, err := h.do(ctx, wait, method, path, body)
	return err
}

// do makes one call and returns the answer's status and body; a nil body sends none.
func (h host) do(ctx context.Context, wait time.Duration, method, path string, body any) (int, []byte, error) {
	var b []byte
	if body != nil {
		var err error
		if b, err = json.Marshal(body); err != nil {
			return 0, nil, err
		}
	}
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, h.target+path, bytes.NewReader(b))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+h.token)
	req.Header.Set("Content-Type", "application/json")
	connected := false
	req = req.WithContext(httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) { connected = true }}))
	client := &http.Client{Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Do(req)
	if err != nil {
		if !connected {
			err = fmt.Errorf("%w: %w", errNotTaken, err)
		}
		return 0, nil, err
	}
	defer res.Body.Close()
	if res.StatusCode/100 != 2 {
		msg, _ := io.ReadAll(io.LimitReader(res.Body, 200))
		err := fmt.Errorf("%s %s: %s %s", method, path, res.Status, msg)
		// 3xx and 4xx are refusals and 503 is HolyArrs starting; other errors may have reached some channels
		if res.StatusCode/100 == 3 || res.StatusCode/100 == 4 || res.StatusCode == http.StatusServiceUnavailable {
			err = fmt.Errorf("%w: %w", errNotTaken, err)
		}
		return res.StatusCode, nil, err
	}
	got, err := io.ReadAll(io.LimitReader(res.Body, 64<<20)) // a big library's title list takes many MB
	return res.StatusCode, got, err
}

type row struct {
	Value string `json:"value,omitempty"`
	Text  string `json:"text"`
	Sub   string `json:"sub,omitempty"`
}

type card struct {
	Title string `json:"title"`
	Rows  []row  `json:"rows"`
}

// oneLine blanks control characters, so a file name cannot pass for a line of its own.
func oneLine(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == '\u2028' || r == '\u2029' {
			return ' '
		}
		return r
	}, s)
}

// clean fits text into HolyArrs' limits: one line, no angle brackets and at most n characters.
func clean(s string, n int) string {
	return fit(strings.NewReplacer("<", "(", ">", ")").Replace(oneLine(s)), n)
}

func fit(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		r = append(r[:n-1], '…')
	}
	return string(r)
}

// shorts maps words in a reason to a short phrase; the first that matches any reason wins.
var shorts = []struct{ find, say string }{
	{"(cut short)", "cut short"}, {"file is cut off", "cut short"}, {"header is cut off", "cut short"}, {": unexpected EOF", "cut short"}, {"media ends at", "cut short"}, {"overruns the file", "cut short"},
	{"frames are missing", "frames missing"}, {"frames are present", "frames missing"}, {"outside the media data", "frames missing"},
	{"damaged from", "damaged partway"}, {"cannot read past", "damaged partway"},
	{"zero bytes", "blank gaps"},
	{"frames are broken", "broken video"}, {"do not look like the rest", "broken video"}, {"picture data", "broken video"}, {"forbidden bit", "broken video"},
	{"header is not that of", "not a readable video"}, {"cannot parse", "not a readable video"}, {"no index", "not a readable video"},
	{"no video", "not a readable video"}, {"no tracks", "not a readable video"}, {"no streams", "not a readable video"},
}

func short(reasons []string) string {
	for _, s := range shorts {
		if slices.ContainsFunc(reasons, func(r string) bool { return strings.Contains(r, s.find) }) {
			return s.say
		}
	}
	return "damaged"
}

// publish shows the results on the Home widget and alerts once about each newly damaged file.
// While the results file cannot be saved the alert is held back.
// The caller holds s.mu or is the only goroutine. It returns true when HolyArrs was not ready for the widget.
func (s *scanner) publish(ctx context.Context) (retry bool) {
	if s.host.target == "" || ctx.Err() != nil {
		return false
	}
	bad, retry := s.widget(ctx)
	if s.resultsErr != nil {
		s.readAlerted() // its folder may drop before the alert can go out
		s.held = map[string]int64{}
		for _, r := range bad {
			s.held[alertKey(r.Path)] = r.ModTime
		}
		return retry
	}
	s.held = nil
	s.alert(ctx, bad)
	return retry
}

// sendHeld sends a held alert during a scan, once results save again, without making the checks wait for
// it. It names only the files that were held: the rest go in one alert when the scan ends or pauses.
// The caller holds s.mu or is the only goroutine.
func (s *scanner) sendHeld(ctx context.Context) {
	if s.host.target == "" || ctx.Err() != nil || s.resultsErr != nil || len(s.held) == 0 ||
		!inWindow(time.Now().Hour(), s.from, s.to) { // the pause sends everything
		return
	}
	bad := s.damaged()
	only := map[string]int64{}
	for _, r := range bad {
		// A file replaced or gone since it was judged waits to be checked again.
		if at, ok := s.held[alertKey(r.Path)]; ok && at == r.ModTime {
			if info, err := os.Stat(r.Path); err == nil && info.ModTime().UnixNano() == at {
				only[alertKey(r.Path)] = at
			}
		}
	}
	s.held = nil
	if send := s.prepareAlert(ctx, bad, only); send != nil {
		s.sending.Go(send)
	}
}

// damaged lists the damaged files, newest findings first.
func (s *scanner) damaged() (bad []record) {
	for _, p := range slices.Sorted(maps.Keys(s.records)) {
		if r := s.records[p]; r.Status == check.Bad {
			bad = append(bad, r)
		}
	}
	slices.SortStableFunc(bad, func(a, b record) int { return b.Checked.Compare(a.Checked) })
	return bad
}

// widget shows the results on the Home widget and returns the damaged files, newest findings first.
func (s *scanner) widget(ctx context.Context) (bad []record, retry bool) {
	if s.host.target == "" || ctx.Err() != nil {
		return nil, false
	}
	judged := 0
	for _, r := range s.records {
		if r.Status != check.Unknown {
			judged++
		}
	}
	bad = s.damaged()

	c := card{Title: "Integrity Check", Rows: []row{{
		Value: clean(fmt.Sprint(len(bad)), 12),
		Text:  "damaged files",
		Sub:   fmt.Sprintf("%d files checked", judged),
	}}}
	for _, n := range s.notes {
		c.Rows = append(c.Rows, row{Text: clean(n, 200)})
	}
	room := widgetRows - len(c.Rows)
	shown := min(len(bad), room)
	if len(bad) > shown {
		shown-- // leave a row to say how many more there are
	}
	for _, r := range bad[:shown] {
		line := row{Text: clean(filepath.Base(r.Path), 200), Sub: clean(strings.Join(r.Reasons, "; "), 200)}
		if !s.fullDetails {
			why := short(r.Reasons)
			line = row{Text: clean(filepath.Base(r.Path), 198-len(why)) + ": " + why}
		}
		c.Rows = append(c.Rows, line)
	}
	if n := len(bad) - shown; n > 0 {
		c.Rows = append(c.Rows, row{Text: fmt.Sprintf("and %d more, listed in report.txt", n)})
	}
	status, _, err := s.host.do(ctx, 3*time.Second, http.MethodPut, "/api/v1/plugin-hooks/home-widget", c)
	if err != nil {
		log.Printf("home widget: %v", err)
	}
	return bad, err != nil && (status == 0 || status == http.StatusServiceUnavailable)
}

// alertKey is a path as JSON keeps it, which replaces bytes that are not UTF-8.
func alertKey(path string) string { return string([]rune(path)) }

// forgets returns the test for a path that a scan did not find, in a folder that it can speak for.
func forgets(files map[string]fs.FileInfo, complete, partial []string, located bool) func(string) bool {
	return func(p string) bool {
		_, ok := files[p]
		return !ok && !under(p, partial) && (located || under(p, complete))
	}
}

func alertKeys(paths []string) (keys []string) {
	for _, p := range paths {
		keys = append(keys, alertKey(p))
	}
	return keys
}

// alert sends one message about the newly damaged files.
func (s *scanner) alert(ctx context.Context, bad []record) {
	if send := s.prepareAlert(ctx, bad, nil); send != nil {
		send()
	}
}

// prepareAlert notes the newly damaged files and returns what sends the message about them, or nil when there
// is none to send. A non-nil only limits the new files to those in it.
func (s *scanner) prepareAlert(ctx context.Context, bad []record, only map[string]int64) (send func()) {
	s.sending.Wait()                  // one at a time, as each rewrites the alert list
	before, listed := s.readAlerted() // the path to the modification time already reported
	now := map[string]int64{}
	known := map[string]bool{}
	for p, r := range s.records { // remember files that cannot be judged just now
		key := alertKey(p)
		known[key] = true
		if at, ok := before[key]; ok && r.Status == check.Unknown {
			now[key] = at
		}
	}
	unchecked := map[string]bool{} // a healthy file must not speak for another that shares its key
	for p := range s.found {
		if _, ok := s.records[p]; !ok {
			unchecked[alertKey(p)] = true
		}
	}
	// And those not checked since the stored results were set aside. A file in a folder that is away stays.
	for p, at := range before {
		if unchecked[p] || !known[p] && (s.keyGone == nil || !s.keyGone(p)) {
			now[p] = at
		}
	}
	var fresh []string
	sent := map[string]int64{}
	for _, r := range bad {
		key := alertKey(r.Path)
		at, ok := before[key]
		if stored, in := listed[key]; in && stored == r.ModTime { // memory may hold an older entry
			at, ok = stored, true
		}
		if held, wanted := only[key]; only != nil && (!wanted || held != r.ModTime) {
			if ok {
				now[key] = at
			}
			continue
		}
		now[key] = r.ModTime
		if !ok || at != r.ModTime {
			fresh = append(fresh, clean(filepath.Base(r.Path), 255))
			sent[key] = r.ModTime
		}
	}
	if len(fresh) == 0 {
		if !maps.Equal(listed, before) { // the folder there now lacks some, which a restart would repeat
			if err := s.noteAlerted(now); err != nil {
				log.Printf("alert list: %v", err)
			}
		}
		return nil
	}
	text := strings.Join(fresh[:min(len(fresh), 10)], "\n")
	if n := len(fresh) - 10; n > 0 {
		text += fmt.Sprintf("\nand %d more", n)
	}
	msg := map[string]string{"subject": fmt.Sprintf("Damaged video files: %d new", len(fresh)), "text": fit(text, 1000)}
	// Saved before sending: a slow or half-delivered message must not repeat.
	if err := s.noteAlerted(now); err != nil {
		log.Printf("alert list: %v", err)
		return nil
	}
	folder, err := s.dataFolder() // where it was noted
	if err != nil {
		log.Printf("alert list: %v", err)
	}
	return func() {
		err := s.host.send(ctx, alertWait, http.MethodPost, "/api/v1/plugin-hooks/notify", msg)
		if err != nil {
			log.Printf("alert: %v", err)
		}
		if errors.Is(err, errNotTaken) {
			s.takeBack(sent, before, folder) // not delivered: try again later
		} else {
			s.delivered(sent)
		}
	}
}

func saveAlerted(path string, seen map[string]int64) error {
	b, err := json.Marshal(seen)
	if err != nil {
		return err
	}
	return replaceFile(path, string(b))
}

func replaceFile(path, content string) error {
	if err := os.WriteFile(path+".new", []byte(content), 0o600); err != nil {
		return err
	}
	return os.Rename(path+".new", path)
}
