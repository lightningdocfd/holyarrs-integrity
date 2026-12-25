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
	// HolyArrs still starting, or turning the plugin away, has not taken the message
	for i, code := range []int{http.StatusServiceUnavailable, http.StatusForbidden} {
		calls, status = 0, code
		bad[0].ModTime = int64(10 + i)
		s.alert(ctx, bad)
		status = http.StatusNoContent
		s.alert(ctx, bad)
		s.alert(ctx, bad)
		if calls != 2 {
			t.Fatalf("after %d: %d sends", code, calls)
		}
	}
}

// An alert HolyArrs never received is sent on a later pass.
func TestAlertSurvivesFailedDelivery(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/login" {
			return
		}
		calls++
	}))
	defer srv.Close()
	moved := httptest.NewServer(http.RedirectHandler("/login", http.StatusFound))
	defer moved.Close()
	stopped, cancel := context.WithCancel(context.Background())
	cancel()
	for name, c := range map[string]struct {
		ctx    context.Context
		target string
	}{
		"stopped":      {stopped, srv.URL},
		"unknown host": {context.Background(), "http://holyarrs.invalid"},
		"redirected":   {context.Background(), moved.URL},
	} {
		calls = 0
		bad := []record{{ModTime: 1}}
		bad[0].Path = "/m/a.mkv"
		s := &scanner{data: t.TempDir(), host: host{target: c.target}, records: map[string]record{}}
		s.alert(c.ctx, bad)
		s.host.target = srv.URL
		s.alert(context.Background(), bad)
		s.alert(context.Background(), bad)
		if calls != 1 {
			t.Errorf("%s: %d deliveries", name, calls)
		}
	}
}

// Stopping while the widget is sent must not use up the alert.
func TestStopDuringWidgetKeepsAlert(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	notified := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/notify") {
			notified++
		} else {
			cancel()
		}
	}))
	defer srv.Close()
	r := record{Result: check.Result{Path: "/m/a.mkv", Status: check.Bad}, ModTime: 1}
	s := &scanner{data: t.TempDir(), host: host{target: srv.URL}, records: map[string]record{r.Path: r}}
	s.publish(ctx)
	s.publish(context.Background())
	if notified != 1 {
		t.Fatalf("%d alerts", notified)
	}
}
