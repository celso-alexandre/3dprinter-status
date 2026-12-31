package anycubic

import (
	"encoding/json"
	"strconv"
	"strings"
)

const (
	printerOnline = 1
	printerFree   = 1
	printerBusy   = 2

	jobPrinting    = 1
	jobFinished    = 2
	jobStopped     = 3
	jobDownloading = 4
	jobChecking    = 5
	jobHeating     = 6
	jobSlicing     = 7
	jobLeveling    = 9
)

type State string

const (
	Offline   State = "offline"
	Idle      State = "idle"
	Preparing State = "preparing"
	Printing  State = "printing"
	Paused    State = "paused"
	Error     State = "error"
	Busy      State = "busy"
	Unclear   State = "unclear"
)

type Outcome string

const (
	NoOutcome Outcome = ""
	Finished  Outcome = "finished"
	Stopped   Outcome = "stopped"
	Failed    Outcome = "failed"
)

type Status struct {
	PrinterID   int64   `json:"id"`
	JobID       int64   `json:"-"`
	Printer     string  `json:"printer"`
	Model       int64   `json:"model"`
	Brand       string  `json:"brand,omitempty"`
	State       State   `json:"state"`
	File        string  `json:"file,omitempty"`
	Percent     int64   `json:"percent"`
	MinutesLeft int64   `json:"minutes_left"`
	Layer       int64   `json:"layer"`
	Layers      int64   `json:"layers"`
	Outcome     Outcome `json:"outcome,omitempty"`
	Reason      string  `json:"reason,omitempty"`
	ReasonID    int64   `json:"reason_id,omitempty"`
	Raw         Raw     `json:"raw"`
}

type Raw struct {
	DeviceStatus int64  `json:"device_status"`
	IsPrinting   int64  `json:"is_printing"`
	PrintStatus  int64  `json:"print_status"`
	Pause        int64  `json:"pause"`
	JobState     string `json:"job_state"`
}

type number int64

func (n *number) UnmarshalJSON(data []byte) error {
	text := strings.Trim(string(data), `"`)
	value, err := strconv.ParseFloat(text, 64)
	if err != nil {
		*n = 0
		return nil
	}
	*n = number(value)
	return nil
}

type words string

func (w *words) UnmarshalJSON(data []byte) error {
	var text string
	if json.Unmarshal(data, &text) != nil {
		text = string(data)
	}
	text = strings.TrimSpace(text)
	if text == "0" || text == "null" {
		text = ""
	}
	*w = words(text)
	return nil
}

type progress struct {
	Layer  number `json:"curr_layer"`
	Layers number `json:"total_layers"`
	State  words  `json:"state"`
}

func (p *progress) UnmarshalJSON(data []byte) error {
	var text string
	if json.Unmarshal(data, &text) == nil {
		data = []byte(text)
	}
	type plain progress
	var found plain
	if json.Unmarshal(data, &found) == nil {
		*p = progress(found)
	}
	return nil
}

type printer struct {
	ID           number `json:"id"`
	Key          string `json:"key"`
	Name         string `json:"name"`
	MachineType  number `json:"machine_type"`
	DeviceStatus number `json:"device_status"`
	IsPrinting   number `json:"is_printing"`
}

type job struct {
	ID          number   `json:"id"`
	PrinterID   number   `json:"printer_id"`
	File        words    `json:"gcode_name"`
	PrintStatus number   `json:"print_status"`
	Pause       number   `json:"pause"`
	Percent     number   `json:"progress"`
	MinutesLeft number   `json:"remain_time"`
	Reason      words    `json:"reason"`
	ReasonID    number   `json:"reason_id"`
	Settings    progress `json:"settings"`
}

func latestJob(jobs []job, printerID number) *job {
	for index := range jobs {
		if jobs[index].PrinterID == printerID {
			return &jobs[index]
		}
	}
	return nil
}

func isActive(status number) bool {
	switch status {
	case jobPrinting, jobDownloading, jobChecking, jobHeating, jobSlicing, jobLeveling:
		return true
	}
	return false
}

func hasRunningJob(machine printer, latest *job) bool {
	if latest == nil || latest.PrintStatus == jobFinished || latest.PrintStatus == jobStopped {
		return false
	}
	return isActive(latest.PrintStatus) || latest.PrintStatus != 0 && machine.IsPrinting == printerBusy
}

func statusOf(machine printer, latest *job) Status {
	result := Status{
		PrinterID: int64(machine.ID),
		Printer:   machine.Name,
		Model:     int64(machine.MachineType),
		Raw:       Raw{DeviceStatus: int64(machine.DeviceStatus), IsPrinting: int64(machine.IsPrinting)},
	}
	if latest != nil {
		result.JobID = int64(latest.ID)
		result.File = string(latest.File)
		result.Percent = int64(latest.Percent)
		result.Layer, result.Layers = int64(latest.Settings.Layer), int64(latest.Settings.Layers)
		result.Reason, result.ReasonID = string(latest.Reason), int64(latest.ReasonID)
		result.Raw.PrintStatus, result.Raw.Pause = int64(latest.PrintStatus), int64(latest.Pause)
		result.Raw.JobState = string(latest.Settings.State)
		result.Outcome = outcomeOf(latest)
		if hasRunningJob(machine, latest) {
			result.MinutesLeft = int64(latest.MinutesLeft)
		}
	}
	result.State = stateOf(machine, latest)
	return result
}

func outcomeOf(latest *job) Outcome {
	switch {
	case latest.PrintStatus == jobFinished:
		return Finished
	case latest.PrintStatus == jobStopped && (latest.Reason != "" || latest.ReasonID != 0):
		return Failed
	case latest.PrintStatus == jobStopped:
		return Stopped
	}
	return NoOutcome
}

func stateOf(machine printer, latest *job) State {
	if machine.DeviceStatus != printerOnline {
		return Offline
	}
	active := hasRunningJob(machine, latest)
	switch {
	case active && machine.IsPrinting == printerFree:
		return Unclear
	case active && latest.Pause != 0 && (latest.Reason != "" || latest.ReasonID != 0):
		return Error
	case active && latest.Pause != 0:
		return Paused
	case active && latest.PrintStatus == jobPrinting:
		return Printing
	case active:
		return Preparing
	case machine.IsPrinting == printerBusy:
		return Busy
	case machine.IsPrinting == printerFree:
		return Idle
	}
	return Unclear
}
