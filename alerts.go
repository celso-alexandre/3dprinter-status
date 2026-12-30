package main

import (
	"fmt"
	"time"

	"github.com/celso-alexandre/3dprinter-status/internal/anycubic"
)

const (
	mostAlerts = 50
	alertAge   = 48 * time.Hour
	longPause  = 2 * time.Minute
)

type alert struct {
	ID       string `json:"id"`
	At       int64  `json:"at"`
	Kind     string `json:"kind"`
	Printer  string `json:"printer"`
	File     string `json:"file,omitempty"`
	Reason   string `json:"reason,omitempty"`
	ReasonID int64  `json:"reason_id,omitempty"`
	Solved   bool   `json:"solved,omitempty"`

	printerID int64
	job       int64
}

type lastSeen struct {
	state     anycubic.State
	job       int64
	hasEnded  bool
	isInError bool
	pausedAt  time.Time
	isTold    bool
}

type watcher struct {
	seen   map[int64]lastSeen
	alerts []alert
	count  int
}

func (w *watcher) add(kind string, status anycubic.Status, now time.Time) {
	w.count++
	w.alerts = append(w.alerts, alert{
		ID: fmt.Sprintf("%d-%d", now.UnixMilli(), w.count), At: now.Unix(), Kind: kind,
		Printer: status.Printer, File: status.File, Reason: status.Reason, ReasonID: status.ReasonID,
		printerID: status.PrinterID, job: status.JobID,
	})
}

func (a alert) isOver(before anycubic.State, status anycubic.Status) bool {
	hasNewJob := status.JobID > a.job
	switch a.Kind {
	case "error", "paused":
		isUnknown := status.State == anycubic.Offline || status.State == anycubic.Unclear
		return hasNewJob || status.Outcome != anycubic.NoOutcome || !isUnknown && string(status.State) != a.Kind
	}
	switch status.State {
	case anycubic.Preparing, anycubic.Printing, anycubic.Paused, anycubic.Error:
		return true
	case anycubic.Busy:
		return hasNewJob || before == anycubic.Idle
	}
	return hasNewJob
}

func (w *watcher) solve(before anycubic.State, status anycubic.Status) {
	for index := range w.alerts {
		if past := &w.alerts[index]; past.printerID == status.PrinterID && past.isOver(before, status) {
			past.Solved = true
		}
	}
}

func (w *watcher) look(printers []anycubic.Status, now time.Time) {
	if w.seen == nil {
		w.seen = map[int64]lastSeen{}
	}
	for _, status := range printers {
		before, isKnown := w.seen[status.PrinterID]
		w.solve(before.state, status)
		current := before
		current.state = status.State
		switch status.State {
		case anycubic.Error:
			if !before.isInError {
				w.add("error", status, now)
			}
			current.isInError, current.isTold, current.pausedAt = true, false, time.Time{}
		case anycubic.Paused:
			if before.pausedAt.IsZero() {
				current.pausedAt = now
			}
			if !before.isTold && now.Sub(current.pausedAt) >= longPause {
				w.add("paused", status, now)
				current.isTold = true
			}
			current.isInError = false
		case anycubic.Offline, anycubic.Unclear:
		default:
			current.isInError, current.isTold, current.pausedAt = false, false, time.Time{}
		}
		if status.JobID >= before.job && status.JobID != 0 {
			hasEnded := status.Outcome != anycubic.NoOutcome
			isNews := hasEnded && (status.JobID != before.job || !before.hasEnded)
			if isKnown && isNews && (status.Outcome == anycubic.Finished || status.Outcome == anycubic.Failed) {
				w.add(string(status.Outcome), status, now)
			}
			current.job, current.hasEnded = status.JobID, hasEnded
		}
		w.seen[status.PrinterID] = current
	}
	first := max(0, len(w.alerts)-mostAlerts)
	for first < len(w.alerts) && now.Sub(time.Unix(w.alerts[first].At, 0)) > alertAge {
		first++
	}
	w.alerts = append([]alert{}, w.alerts[first:]...)
}
