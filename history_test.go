package main

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/celso-alexandre/3dprinter-status/internal/anycubic"
)

type moment struct {
	seconds int64
	job     int64
	state   anycubic.State
	outcome anycubic.Outcome
	reason  int64
}

func newHistory(t *testing.T, path string) *history {
	t.Helper()
	past, err := openHistory(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { past.db.Close() })
	return past
}

func TestHistory(t *testing.T) {
	const (
		printing, idle, failure, offline = anycubic.Printing, anycubic.Idle, anycubic.Error, anycubic.Offline
		none, finished, failed, stopped  = anycubic.NoOutcome, anycubic.Finished, anycubic.Failed, anycubic.Stopped
	)
	cases := []struct {
		name    string
		moments []moment
		seconds map[anycubic.State]int64
		errors  int64
		prints  map[anycubic.Outcome]int64
	}{
		{"an old result is not counted", []moment{{0, 5, idle, finished, 0}, {30, 5, idle, finished, 0}}, map[anycubic.State]int64{idle: 30}, 0, nil},
		{"error, fixed, finished", []moment{{0, 5, printing, none, 0}, {60, 5, failure, none, 11833}, {120, 5, failure, none, 11833}, {180, 5, printing, none, 0}, {240, 5, idle, finished, 0}, {270, 5, idle, finished, 0}},
			map[anycubic.State]int64{printing: 120, failure: 120, idle: 30}, 1, map[anycubic.Outcome]int64{finished: 1}},
		{"two errors in one print", []moment{{0, 5, failure, none, 1}, {30, 5, printing, none, 0}, {60, 5, failure, none, 1}, {90, 5, failure, none, 1}}, map[anycubic.State]int64{failure: 60, printing: 30}, 2, nil},
		{"connection lost during an error", []moment{{0, 5, failure, none, 1}, {30, 5, offline, none, 0}, {60, 5, failure, none, 1}, {90, 5, failure, none, 1}}, map[anycubic.State]int64{failure: 60, offline: 30}, 1, nil},
		{"silence is not guessed", []moment{{0, 5, failure, none, 1}, {30, 5, failure, none, 1}, {5000, 5, failure, none, 1}, {5030, 5, failure, none, 1}}, map[anycubic.State]int64{failure: 60}, 1, nil},
		{"finished during a silence", []moment{{0, 5, printing, none, 0}, {5000, 5, idle, finished, 0}}, map[anycubic.State]int64{printing: 0, idle: 0}, 0, map[anycubic.Outcome]int64{finished: 1}},
		{"a whole print between two looks", []moment{{0, 5, idle, finished, 0}, {30, 6, idle, stopped, 0}}, map[anycubic.State]int64{idle: 30}, 0, map[anycubic.Outcome]int64{stopped: 1}},
		{"history cleaned", []moment{{0, 6, printing, none, 0}, {30, 6, idle, finished, 0}, {60, 5, idle, finished, 0}, {90, 6, idle, finished, 0}}, map[anycubic.State]int64{printing: 30, idle: 60}, 0, map[anycubic.Outcome]int64{finished: 1}},
		{"cancelled, then its reason arrives", []moment{{0, 5, printing, none, 0}, {30, 5, idle, stopped, 0}, {60, 5, idle, failed, 7}}, map[anycubic.State]int64{printing: 30, idle: 30}, 0, map[anycubic.Outcome]int64{failed: 1}},
		{"the clock goes back", []moment{{100, 5, printing, none, 0}, {130, 5, printing, none, 0}, {50, 5, printing, none, 0}, {160, 5, printing, none, 0}}, map[anycubic.State]int64{printing: 60}, 0, nil},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "history.db")
			start := time.Unix(1790000000, 0)
			for _, at := range test.moments {
				past := newHistory(t, path)
				err := past.record(t.Context(), []anycubic.Status{
					{PrinterID: 1, Printer: "Four", JobID: at.job, State: at.state, Outcome: at.outcome, ReasonID: at.reason},
					{PrinterID: 2, Printer: "Seven", State: idle},
				}, start.Add(time.Duration(at.seconds)*time.Second))
				if err != nil {
					t.Fatal(err)
				}
				past.db.Close()
			}
			got, err := newHistory(t, path).summary(t.Context(), start, start.Add(24*time.Hour))
			if err != nil {
				t.Fatal(err)
			}
			if len(got.Printers) != 2 || got.Printers[1].Errors != 0 {
				t.Fatalf("got %+v", got.Printers)
			}
			four := got.Printers[0]
			if len(four.Seconds) != len(test.seconds) || len(four.Prints) != len(test.prints) || four.Errors != test.errors {
				t.Fatalf("got %+v", four)
			}
			for state, want := range test.seconds {
				if four.Seconds[state] != want {
					t.Errorf("%s: got %d, want %d", state, four.Seconds[state], want)
				}
			}
			for outcome, want := range test.prints {
				if four.Prints[outcome] != want {
					t.Errorf("%s: got %d, want %d", outcome, four.Prints[outcome], want)
				}
			}
		})
	}
}

func TestHistoryIsCutToTheRange(t *testing.T) {
	past := newHistory(t, filepath.Join(t.TempDir(), "history.db"))
	start := time.Unix(1790000000, 0)
	for step := range 11 {
		if err := past.record(t.Context(), []anycubic.Status{{PrinterID: 1, JobID: 5, State: anycubic.Error, ReasonID: 11833}}, start.Add(time.Duration(step)*time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	got, err := past.summary(t.Context(), start.Add(4*time.Minute), start.Add(6*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if four := got.Printers[0]; four.Seconds[anycubic.Error] != 120 || four.Errors != 0 || len(four.Causes) != 1 || four.Causes[0].Seconds != 120 {
		t.Fatalf("got %+v", four)
	}
}

func TestHistoryIsServed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.db")
	source := &fakeSource{signedIn: true, printers: []anycubic.Status{{PrinterID: 1, JobID: 5, Printer: "Four", File: "cat.gcode", State: anycubic.Error, Reason: "11833", ReasonID: 11833}}}
	service := &server{source: source, state: "mine", history: newHistory(t, path)}
	status(t, service)
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("got %v %v", info, err)
	}
	var totals summary
	if err := json.Unmarshal(askOn(service, true, "GET", "/api/history", "", nil).Body.Bytes(), &totals); err != nil || len(totals.Printers) != 1 || totals.Printers[0].Errors != 1 {
		t.Fatalf("got %+v %v", totals, err)
	}
	if answer := askOn(service, true, "GET", "/api/changes?days=1", "", nil); !strings.Contains(answer.Body.String(), `"file":"cat.gcode","reason":"11833"`) {
		t.Fatalf("got %s", answer.Body)
	}
	for _, days := range []string{"0", "-1", "x", "99999"} {
		if answer := ask(service, "GET", "/api/history?days="+days, "", nil); answer.Code != http.StatusBadRequest {
			t.Errorf("%s: got %d", days, answer.Code)
		}
	}
	if answer := askOn(service, true, "GET", "/history", "", nil); answer.Code != http.StatusOK {
		t.Errorf("got %d", answer.Code)
	}
	question := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"printers_history","arguments":{"days":7}}}`
	if answer := ask(service, "POST", "/mcp", question, func(r *http.Request) { r.Header.Del("Origin") }); !strings.Contains(answer.Body.String(), `\"errors\":1`) {
		t.Errorf("got %s", answer.Body)
	}
	service.history = nil
	if answer := ask(service, "GET", "/api/history", "", nil); answer.Code != http.StatusServiceUnavailable {
		t.Errorf("got %d", answer.Code)
	}
}
