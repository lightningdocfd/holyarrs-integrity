package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lightningdocfd/holyarrs-integrity/check"
)

func TestShortReason(t *testing.T) {
	for reason, want := range map[string]string{
		`5186650 bytes are missing from the end (cut short)`:                                   "cut short",
		`file is cut off after 3030 s`:                                                         "cut short",
		`"mdat" box needs 9 bytes past the end of the file (cut short)`:                        "cut short",
		`media ends at 0 s of 500 s`:                                                           "cut short",
		`20999 of 38993 declared video frames are present`:                                     "frames missing",
		`damaged from about 62 s (byte 9): the file carries on past this point, so replace it`: "damaged partway",
		`3 of 10 video frames are broken: NAL unit of 9 bytes overruns the frame`:              "broken video",
		`2 holes of zero bytes inside picture data`:                                            "blank gaps",
		`the header is not that of a mkv file`:                                                 "not a readable video",
		`no index (moov box)`:                                                                  "not a readable video",
		`1 of 10 video frames are broken: OBU size is cut off`:                                 "broken video",
		`last frame header is cut off`:                                                         "cut short",
		`cannot read past 0 s: unexpected EOF`:                                                 "cut short",
		`something new`:                                                                        "damaged",
	} {
		if got := short([]string{reason}); got != want {
			t.Errorf("%q: got %q, want %q", reason, got, want)
		}
	}
	// the most telling reason wins, whatever its place
	if got := short([]string{`unreadable chunk at byte 9`, `9 bytes are missing from the end (cut short)`}); got != "cut short" {
		t.Errorf("order: %q", got)
	}
}

func TestWidgetDetails(t *testing.T) {
	var widget card
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.HasSuffix(r.URL.Path, "home-widget") {
			widget = card{}
			if err := json.Unmarshal(body, &widget); err != nil {
				t.Error(err)
			}
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	why := "file is cut off after 30 s"
	for setting, want := range map[string]row{
		"":      {Text: "a.mkv: cut short"},
		"short": {Text: "a.mkv: cut short"},
		"full":  {Text: "a.mkv", Sub: why},
	} {
		env := map[string]string{"HOLYARRS_PLUGIN_DATA": t.TempDir(), "HOLYARRS_PLUGIN_FOLDERS": `{"movies":"/nowhere"}`,
			"HOLYARRS_PLUGIN_TARGET": srv.URL, "HOLYARRS_PLUGIN_SETTING_WIDGET_DETAILS": setting}
		s, err := newScanner(func(k string) string { return env[k] })
		if err != nil {
			t.Fatal(err)
		}
		s.records["/m/a.mkv"] = record{Result: check.Result{Path: "/m/a.mkv", Status: check.Bad, Reasons: []string{why}}}
		s.publish(context.Background())
		if len(widget.Rows) != 2 || widget.Rows[1] != want {
			t.Errorf("%q: %+v", setting, widget.Rows)
		}
	}
}
