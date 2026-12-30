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
