package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"net/http/httptrace"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/lightningdocfd/holyarrs-integrity/check"
)

const (
	alertedName = "alerted.json"
	widgetRows  = 20 // the most rows a Home widget card takes
)

// errNotTaken marks a message HolyArrs did not take, so sending it again cannot repeat it.
var errNotTaken = errors.New("not taken")

// host is HolyArrs as the plugin reaches it; a zero host publishes nothing.
type host struct{ target, token string }

func (h host) send(ctx context.Context, wait time.Duration, method, path string, body any) error {
	b, err := json.Marshal(body)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, h.target+path, bytes.NewReader(b))
	if err != nil {
		return err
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
		return err
	}
	defer res.Body.Close()
	if res.StatusCode/100 != 2 {
		msg, _ := io.ReadAll(io.LimitReader(res.Body, 200))
		err := fmt.Errorf("%s %s: %s %s", method, path, res.Status, msg)
		// 3xx and 4xx are refusals and 503 is HolyArrs starting; other errors may have reached some channels
		if res.StatusCode/100 == 3 || res.StatusCode/100 == 4 || res.StatusCode == http.StatusServiceUnavailable {
			err = fmt.Errorf("%w: %w", errNotTaken, err)
		}
		return err
	}
	return nil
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

// clean fits text into HolyArrs' limits: no angle brackets and at most n characters.
func clean(s string, n int) string {
	r := []rune(strings.NewReplacer("<", "(", ">", ")").Replace(s))
	if len(r) > n {
		r = append(r[:n-1], '…')
	}
	return string(r)
}

// publish shows the results on the Home widget and alerts once about each newly damaged file.
// The caller holds s.mu or is the only goroutine.
func (s *scanner) publish(ctx context.Context) {
	if s.host.target == "" || ctx.Err() != nil {
		return
	}
	var bad []record
	judged := 0
	for _, p := range slices.Sorted(maps.Keys(s.records)) {
		r := s.records[p]
		if r.Status != check.Unknown {
			judged++
		}
		if r.Status == check.Bad {
			bad = append(bad, r)
		}
	}
	slices.SortStableFunc(bad, func(a, b record) int { return b.Checked.Compare(a.Checked) })

	c := card{Title: "Integrity Check", Rows: []row{{
		Value: clean(fmt.Sprint(len(bad)), 12),
		Text:  "damaged files",
		Sub:   fmt.Sprintf("%d files checked", judged),
	}}}
	shown := min(len(bad), widgetRows-1)
	if len(bad) > shown {
		shown-- // leave a row to say how many more there are
	}
	for _, r := range bad[:shown] {
		c.Rows = append(c.Rows, row{Text: clean(filepath.Base(r.Path), 200), Sub: clean(strings.Join(r.Reasons, "; "), 200)})
	}
	if n := len(bad) - shown; n > 0 {
		c.Rows = append(c.Rows, row{Text: fmt.Sprintf("and %d more, listed in report.txt", n)})
	}
	if err := s.host.send(ctx, 3*time.Second, http.MethodPut, "/api/v1/plugin-hooks/home-widget", c); err != nil {
		log.Printf("home widget: %v", err)
	}
	s.alert(ctx, bad)
}

func (s *scanner) alert(ctx context.Context, bad []record) {
	path := filepath.Join(s.data, alertedName)
	before := map[string]int64{} // path to the modification time already reported
	if b, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal(b, &before); err != nil {
			log.Printf("alert list unreadable, starting again: %v", err)
		}
	}
	now := map[string]int64{}
	for p, at := range before { // remember files that cannot be judged just now
		if s.records[p].Status == check.Unknown {
			now[p] = at
		}
	}
	var fresh []string
	for _, r := range bad {
		now[r.Path] = r.ModTime
		if at, ok := before[r.Path]; !ok || at != r.ModTime {
			fresh = append(fresh, filepath.Base(r.Path))
		}
	}
	if len(fresh) == 0 {
		return
	}
	text := strings.Join(fresh[:min(len(fresh), 10)], "\n")
	if n := len(fresh) - 10; n > 0 {
		text += fmt.Sprintf("\nand %d more", n)
	}
	msg := map[string]string{"subject": fmt.Sprintf("Damaged video files: %d new", len(fresh)), "text": clean(text, 1000)}
	// Saved before sending: a slow or half-delivered message must not repeat.
	if err := saveAlerted(path, now); err != nil {
		log.Printf("alert list: %v", err)
		return
	}
	err := s.host.send(ctx, 30*time.Second, http.MethodPost, "/api/v1/plugin-hooks/notify", msg)
	if err == nil {
		return
	}
	log.Printf("alert: %v", err)
	if errors.Is(err, errNotTaken) {
		if err := saveAlerted(path, before); err != nil { // not delivered: try again later
			log.Printf("alert list: %v", err)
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
