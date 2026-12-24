package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lightningdocfd/holyarrs-integrity/check"
)

func TestPublish(t *testing.T) {
	media, data := t.TempDir(), t.TempDir()
	for i := range 25 {
		write(t, filepath.Join(media, "bad<"+string(rune('a'+i))+">.mkv"), "not a video")
	}
	var alerts []string
	var widget card
	fail := true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			t.Error("no token")
		}
		body, _ := io.ReadAll(r.Body)
		switch r.URL.Path {
		case "/api/v1/plugin-hooks/home-widget":
			widget = card{}
			if err := json.Unmarshal(body, &widget); err != nil {
				t.Error(err)
			}
		case "/api/v1/plugin-hooks/notify":
			if fail {
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			alerts = append(alerts, string(body))
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	folders, _ := json.Marshal(map[string]string{"movies": media})
	env := map[string]string{"HOLYARRS_PLUGIN_DATA": data, "HOLYARRS_PLUGIN_FOLDERS": string(folders),
		"HOLYARRS_PLUGIN_TARGET": srv.URL, "HOLYARRS_PLUGIN_TOKEN": "tok"}
	pass := func() {
		t.Helper()
		s, err := newScanner(func(k string) string { return env[k] })
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.pass(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	pass()
	if len(widget.Rows) != widgetRows || widget.Rows[0].Value != "25" || strings.ContainsAny(widget.Rows[1].Text, "<>") || !strings.Contains(widget.Rows[19].Text, "7 more") {
		t.Fatalf("widget: %d %+v", len(widget.Rows), widget.Rows)
	}
	fail = false
	pass() // a failed alert is sent again
	pass() // and only once
	if len(alerts) != 1 || !strings.Contains(alerts[0], "25 new") || !strings.Contains(alerts[0], "and 15 more") {
		t.Fatalf("alerts: %v", alerts)
	}
}

func TestAlertOnce(t *testing.T) {
	data := t.TempDir()
	calls, status := 0, http.StatusBadGateway
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(status)
	}))
	defer srv.Close()
	s := &scanner{data: data, host: host{target: srv.URL}, records: map[string]record{}}
	bad := []record{{ModTime: 1}}
	bad[0].Path = "/m/a.mkv"
	ctx := context.Background()

	s.alert(ctx, bad) // a 502 may have reached some channels, so it is not repeated
	s.alert(ctx, bad)
	if calls != 1 {
		t.Fatalf("after 502: %d sends", calls)
	}
	bad[0].ModTime, status = 2, http.StatusTooManyRequests
	s.alert(ctx, bad) // a refused message is sent again
	status = http.StatusNoContent
	s.alert(ctx, bad)
	s.alert(ctx, bad)
	if calls != 3 {
		t.Fatalf("after 429: %d sends", calls)
	}
	// a file that cannot be judged for a while is not announced again
	s.records["/m/a.mkv"] = record{Result: check.Result{Path: "/m/a.mkv", Status: check.Unknown}, ModTime: 2}
	other := record{ModTime: 1}
	other.Path = "/m/b.mkv"
	s.alert(ctx, []record{other})
	s.alert(ctx, []record{bad[0], other})
	if calls != 4 {
		t.Fatalf("after unknown: %d sends", calls)
	}
}
