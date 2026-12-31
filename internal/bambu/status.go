// Package bambu reads Bambu Lab printers over the local network. It never controls a print; the only change it can make is deleting files from the memory card.
package bambu

import (
	"cmp"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"strconv"
	"strings"
	"time"

	"github.com/celso-alexandre/3dprinter-status/internal/anycubic"
)

const Brand = "bambu"

// A new print reports its fields one by one, so within this time they still belong to the same print.
const settleTime = time.Minute

// Bambu reports a print cancelled by a person as failed, with one of these errors.
const (
	cancelledOnPrinter = 0x0300400C
	cancelledByUser    = 0x0500400E
)

type report struct {
	State, Name, File, Stage, SubtaskID, TaskID string
	Percent, MinutesLeft, Layer, Layers, Error  int64
}

// Job is the current or last print. The printer has no usable number for it, so it gets the time it was first seen.
type Job struct {
	ID    int64  `json:"id"`
	Key   string `json:"key"`
	Ended bool   `json:"ended"`
	Error int64  `json:"error,omitempty"`
}

// IDOf turns a serial number into a printer ID that a browser can hold and that is far above Anycubic's.
func IDOf(serial string) int64 {
	sum := fnv.New64a()
	sum.Write([]byte(serial))
	return int64(sum.Sum64()&(1<<51-1) | 1<<51)
}

func (r report) isActive() bool {
	switch r.State {
	case "PREPARE", "SLICING", "RUNNING", "PAUSE":
		return true
	}
	return false
}

func (r report) hasEnded() bool { return r.State == "FINISH" || r.State == "FAILED" }

func (j Job) next(now report, at time.Time) Job {
	key := strings.Join([]string{now.SubtaskID, now.TaskID, now.Name}, "/")
	fresh := func() Job { return Job{ID: max(at.Unix(), j.ID+1), Key: key} }
	isSettling := at.Unix()-j.ID < int64(settleTime/time.Second)
	switch {
	case now.isActive():
		if j.ID == 0 || j.Ended || j.Key != key && !isSettling {
			return fresh()
		}
		j.Key = key
	case now.hasEnded():
		if j.ID == 0 || j.Key != key && !isSettling {
			j = fresh()
		}
		j.Key, j.Ended = key, true
		if now.State == "FAILED" && now.Error != 0 {
			j.Error = now.Error
		}
	case now.State == "IDLE" && j.ID != 0:
		j.Ended = true
	}
	return j
}

func codeOf(problem int64) string {
	if problem == 0 {
		return ""
	}
	return fmt.Sprintf("%04X-%04X", uint32(problem)>>16, uint32(problem)&0xFFFF)
}

func stepOf(stage string) string {
	return map[string]string{"1": "auto_leveling", "2": "hotbed_heating", "7": "nozzle_heating", "14": "nozzle_wiping"}[stage]
}

func statusOf(printer Printer, now report, job Job, isOnline bool) anycubic.Status {
	result := anycubic.Status{
		PrinterID: IDOf(printer.Serial), Printer: printer.Name, Brand: Brand, State: anycubic.Offline,
		JobID: job.ID, File: cmp.Or(now.Name, now.File), Percent: now.Percent, Layer: now.Layer, Layers: now.Layers,
	}
	switch {
	case now.State == "FINISH":
		result.Outcome = anycubic.Finished
	case now.State == "FAILED" && (job.Error == cancelledOnPrinter || job.Error == cancelledByUser):
		result.Outcome = anycubic.Stopped
	case now.State == "FAILED":
		result.Outcome, result.Reason = anycubic.Failed, codeOf(job.Error)
	}
	if !isOnline {
		return result
	}
	if now.isActive() {
		result.MinutesLeft = now.MinutesLeft
	}
	switch now.State {
	case "IDLE", "FINISH", "FAILED":
		result.State = anycubic.Idle
	case "PREPARE", "SLICING":
		result.State = anycubic.Preparing
	case "RUNNING":
		result.State = anycubic.Printing
		if now.Layer == 0 {
			result.State = anycubic.Preparing
		}
	case "PAUSE":
		result.State = anycubic.Paused
		if now.Error != 0 {
			result.State, result.Reason = anycubic.Error, codeOf(now.Error)
		}
	default:
		result.State = anycubic.Unclear
	}
	if result.State == anycubic.Preparing {
		result.Raw.JobState = stepOf(now.Stage)
	}
	return result
}

// merge applies a message to what is known: after the first full one, the printer sends only what changed.
func (r *report) merge(message []byte) bool {
	var found struct {
		Print map[string]json.RawMessage `json:"print"`
	}
	if json.Unmarshal(message, &found) != nil || found.Print == nil {
		return false
	}
	whole := func(name string, to *int64) {
		if value, err := strconv.ParseFloat(strings.Trim(string(found.Print[name]), `"`), 64); err == nil {
			*to = int64(value)
		}
	}
	words := func(name string, to *string) {
		if raw, isThere := found.Print[name]; isThere {
			if json.Unmarshal(raw, to) != nil {
				*to = string(raw)
			}
		}
	}
	words("gcode_state", &r.State)
	whole("mc_percent", &r.Percent)
	whole("mc_remaining_time", &r.MinutesLeft)
	whole("layer_num", &r.Layer)
	whole("total_layer_num", &r.Layers)
	words("subtask_name", &r.Name)
	words("gcode_file", &r.File)
	whole("print_error", &r.Error)
	words("stg_cur", &r.Stage)
	words("subtask_id", &r.SubtaskID)
	words("task_id", &r.TaskID)
	return true
}
