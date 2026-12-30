package main

import (
	"slices"
	"testing"
	"time"

	"github.com/celso-alexandre/anycubic-status/internal/anycubic"
)

func TestAlerts(t *testing.T) {
	const (
		printing, idle, failure, paused, offline = anycubic.Printing, anycubic.Idle, anycubic.Error, anycubic.Paused, anycubic.Offline
		none, finished, failed, stopped          = anycubic.NoOutcome, anycubic.Finished, anycubic.Failed, anycubic.Stopped
	)
	type step struct {
		job     int64
		state   anycubic.State
		outcome anycubic.Outcome
	}
	cases := []struct {
		name  string
		steps []step
		want  []string
	}{
		{"old results are not news", []step{{5, idle, finished}, {5, idle, finished}}, nil},
		{"an error already there is news", []step{{5, failure, none}, {5, failure, none}}, []string{"error"}},
		{"finished once", []step{{5, printing, none}, {5, idle, finished}, {5, idle, finished}, {5, offline, finished}}, []string{"finished"}},
		{"failed", []step{{5, printing, none}, {5, idle, failed}}, []string{"failed"}},
		{"cancelled by a person", []step{{5, printing, none}, {5, idle, stopped}}, nil},
		{"paused by a person", []step{{5, printing, none}, {5, paused, none}}, nil},
		{"two errors in one print", []step{{5, failure, none}, {5, printing, none}, {5, failure, none}}, []string{"error", "error"}},
		{"connection lost during an error", []step{{5, failure, none}, {5, offline, none}, {5, failure, none}}, []string{"error"}},
		{"finished while offline", []step{{5, printing, none}, {5, offline, none}, {5, offline, finished}}, []string{"finished"}},
		{"a whole print between two looks", []step{{5, idle, finished}, {6, idle, finished}}, []string{"finished"}},
		{"history cleaned", []step{{6, idle, finished}, {5, idle, finished}, {0, idle, none}, {6, idle, finished}}, nil},
		{"first print ever", []step{{0, idle, none}, {1, printing, none}, {1, idle, finished}}, []string{"finished"}},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			var watch watcher
			now := time.Unix(1790000000, 0)
			for _, step := range test.steps {
				now = now.Add(30 * time.Second)
				watch.look([]anycubic.Status{{PrinterID: 1, JobID: step.job, State: step.state, Outcome: step.outcome}, {PrinterID: 2, State: idle}}, now)
			}
			var got []string
			for _, alert := range watch.alerts {
				got = append(got, alert.Kind)
			}
			if !slices.Equal(got, test.want) {
				t.Fatalf("got %v, want %v", got, test.want)
			}
		})
	}
}

func TestAlertsAreLimited(t *testing.T) {
	var watch watcher
	now := time.Unix(1790000000, 0)
	ids := map[string]bool{}
	for job := range int64(mostAlerts + 20) {
		watch.look([]anycubic.Status{{PrinterID: 1, JobID: job + 1, State: anycubic.Idle, Outcome: anycubic.Finished}}, now)
	}
	for _, alert := range watch.alerts {
		ids[alert.ID] = true
	}
	if len(watch.alerts) != mostAlerts || len(ids) != mostAlerts {
		t.Fatalf("%d alerts, %d ids", len(watch.alerts), len(ids))
	}
	watch.look(nil, now.Add(alertAge+time.Minute))
	if len(watch.alerts) != 0 {
		t.Fatalf("%d old alerts", len(watch.alerts))
	}
}

func TestLongPausesAreAnnouncedOnce(t *testing.T) {
	const printing, paused, failure, offline = anycubic.Printing, anycubic.Paused, anycubic.Error, anycubic.Offline
	type step struct {
		seconds int
		state   anycubic.State
	}
	cases := []struct {
		name  string
		steps []step
		want  []string
	}{
		{"short pause", []step{{0, printing}, {30, paused}, {90, paused}, {120, printing}, {300, printing}}, nil},
		{"long pause", []step{{0, printing}, {30, paused}, {140, paused}, {150, paused}, {900, paused}}, []string{"paused"}},
		{"already paused at the start", []step{{0, paused}, {60, paused}, {120, paused}}, []string{"paused"}},
		{"two long pauses", []step{{0, paused}, {130, paused}, {160, printing}, {200, paused}, {330, paused}}, []string{"paused", "paused"}},
		{"connection lost during a pause", []step{{0, paused}, {130, paused}, {160, offline}, {190, paused}, {400, paused}}, []string{"paused"}},
		{"a pause that gets a reason", []step{{0, paused}, {30, failure}, {300, failure}}, []string{"error"}},
		{"an error that becomes a pause", []step{{0, failure}, {30, paused}, {300, paused}}, []string{"error"}},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			var watch watcher
			start := time.Unix(1790000000, 0)
			for _, step := range test.steps {
				watch.look([]anycubic.Status{{PrinterID: 1, JobID: 5, State: step.state}}, start.Add(time.Duration(step.seconds)*time.Second))
			}
			var got []string
			for _, alert := range watch.alerts {
				got = append(got, alert.Kind)
			}
			if !slices.Equal(got, test.want) {
				t.Fatalf("got %v, want %v", got, test.want)
			}
		})
	}
}
