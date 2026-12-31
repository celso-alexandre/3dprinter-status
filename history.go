package main

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite"

	"github.com/celso-alexandre/3dprinter-status/internal/anycubic"
)

// A longer silence than this is left out of the history instead of being guessed.
const longestSilence = 3 * time.Minute

const schema = `
CREATE TABLE IF NOT EXISTS printer (
	id    INTEGER PRIMARY KEY,
	name  TEXT NOT NULL,
	model INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS period (
	id         INTEGER PRIMARY KEY,
	printer_id INTEGER NOT NULL REFERENCES printer (id),
	state      TEXT NOT NULL,
	started_at INTEGER NOT NULL,
	ended_at   INTEGER NOT NULL,
	job_id     INTEGER NOT NULL,
	reason     TEXT NOT NULL,
	reason_id  INTEGER NOT NULL,
	continues  INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS period_printer ON period (printer_id, id);
CREATE INDEX IF NOT EXISTS period_ended ON period (ended_at);
CREATE TABLE IF NOT EXISTS job (
	printer_id INTEGER NOT NULL REFERENCES printer (id),
	id         INTEGER NOT NULL,
	file       TEXT NOT NULL,
	seen_at    INTEGER NOT NULL,
	ended_at   INTEGER,
	outcome    TEXT NOT NULL,
	reason     TEXT NOT NULL,
	reason_id  INTEGER NOT NULL,
	percent    INTEGER NOT NULL,
	layer      INTEGER NOT NULL,
	layers     INTEGER NOT NULL,
	PRIMARY KEY (printer_id, id)
);
CREATE INDEX IF NOT EXISTS job_ended ON job (ended_at);
`

type history struct {
	db *sql.DB
}

type cause struct {
	Reason   string `json:"reason,omitempty"`
	ReasonID int64  `json:"reason_id,omitempty"`
	Count    int64  `json:"count"`
	Seconds  int64  `json:"seconds"`
}

type totals struct {
	PrinterID int64                      `json:"id"`
	Printer   string                     `json:"printer"`
	Seconds   map[anycubic.State]int64   `json:"seconds"`
	Errors    int64                      `json:"errors"`
	Causes    []cause                    `json:"causes"`
	Prints    map[anycubic.Outcome]int64 `json:"prints"`
}

type summary struct {
	From     int64     `json:"from"`
	To       int64     `json:"to"`
	Since    int64     `json:"recorded_since,omitempty"`
	Printers []*totals `json:"printers"`
}

type change struct {
	PrinterID int64          `json:"id"`
	Printer   string         `json:"printer"`
	State     anycubic.State `json:"state"`
	StartedAt int64          `json:"started_at"`
	EndedAt   int64          `json:"ended_at"`
	File      string         `json:"file,omitempty"`
	Reason    string         `json:"reason,omitempty"`
	ReasonID  int64          `json:"reason_id,omitempty"`
}

func openHistory(path string) (*history, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	file.Close()
	address := url.URL{Scheme: "file", Path: path, RawQuery: "_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=foreign_keys(1)"}
	db, err := sql.Open("sqlite", address.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema + memorySchema); err != nil {
		db.Close()
		return nil, err
	}
	return &history{db: db}, nil
}

func (h *history) record(ctx context.Context, printers []anycubic.Status, now time.Time) error {
	change, err := h.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer change.Rollback()
	for _, status := range printers {
		if err := recordOne(ctx, change, status, now.Unix()); err != nil {
			return err
		}
	}
	return change.Commit()
}

func recordOne(ctx context.Context, change *sql.Tx, status anycubic.Status, now int64) error {
	if _, err := change.ExecContext(ctx, `INSERT INTO printer (id, name, model) VALUES (?, ?, ?)
		ON CONFLICT (id) DO UPDATE SET name = excluded.name, model = excluded.model
		WHERE name <> excluded.name OR model <> excluded.model`, status.PrinterID, status.Printer, status.Model); err != nil {
		return err
	}
	var newestJob sql.NullInt64
	if err := change.QueryRowContext(ctx, `SELECT max(job_id) FROM period WHERE printer_id = ?`, status.PrinterID).Scan(&newestJob); err != nil {
		return err
	}
	if err := recordJob(ctx, change, status, newestJob, now); err != nil {
		return err
	}
	return recordPeriod(ctx, change, status, now)
}

func recordJob(ctx context.Context, change *sql.Tx, status anycubic.Status, newest sql.NullInt64, now int64) error {
	hasEnded := status.Outcome != anycubic.NoOutcome
	endedAt := sql.NullInt64{Int64: now, Valid: hasEnded}
	// On the very first look, a job that is already over ended at an unknown time.
	if status.JobID > newest.Int64 && (newest.Valid || !hasEnded) {
		_, err := change.ExecContext(ctx, `INSERT OR IGNORE INTO job (printer_id, id, file, seen_at, ended_at, outcome, reason, reason_id, percent, layer, layers)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			status.PrinterID, status.JobID, status.File, now, endedAt, status.Outcome, status.Reason, status.ReasonID, status.Percent, status.Layer, status.Layers)
		return err
	}
	_, err := change.ExecContext(ctx, `UPDATE job SET file = ?, ended_at = coalesce(ended_at, ?), outcome = ?, reason = ?, reason_id = ?, percent = ?, layer = ?, layers = ?
		WHERE printer_id = ? AND id = ? AND (ended_at IS NULL OR ? AND (outcome <> ? OR reason_id <> ?))`,
		status.File, endedAt, status.Outcome, status.Reason, status.ReasonID, status.Percent, status.Layer, status.Layers,
		status.PrinterID, status.JobID, hasEnded, status.Outcome, status.ReasonID)
	return err
}

func recordPeriod(ctx context.Context, change *sql.Tx, status anycubic.Status, now int64) error {
	reason, reasonID := "", int64(0)
	if status.State == anycubic.Error {
		reason, reasonID = status.Reason, status.ReasonID
	}
	var last struct {
		id, endedAt, job, reasonID int64
		state                      anycubic.State
		reason                     string
	}
	err := change.QueryRowContext(ctx, `SELECT id, ended_at, job_id, reason_id, state, reason FROM period WHERE printer_id = ? ORDER BY id DESC LIMIT 1`, status.PrinterID).
		Scan(&last.id, &last.endedAt, &last.job, &last.reasonID, &last.state, &last.reason)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err == nil {
		if now < last.endedAt {
			return nil
		}
		if now-last.endedAt <= int64(longestSilence/time.Second) {
			if _, err := change.ExecContext(ctx, `UPDATE period SET ended_at = ? WHERE id = ?`, now, last.id); err != nil {
				return err
			}
			if last.state == status.State && last.job == status.JobID && last.reason == reason && last.reasonID == reasonID {
				return nil
			}
		}
	}
	// Losing the connection, or this program restarting, does not make the same error a new one.
	continues := false
	if status.State == anycubic.Error {
		err := change.QueryRowContext(ctx, `SELECT state = ? AND job_id = ? FROM period WHERE printer_id = ? AND state NOT IN (?, ?) ORDER BY id DESC LIMIT 1`,
			anycubic.Error, status.JobID, status.PrinterID, anycubic.Offline, anycubic.Unclear).Scan(&continues)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	_, err = change.ExecContext(ctx, `INSERT INTO period (printer_id, state, started_at, ended_at, job_id, reason, reason_id, continues) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		status.PrinterID, status.State, now, now, status.JobID, reason, reasonID, continues)
	return err
}

func (h *history) each(ctx context.Context, read func(*sql.Rows) error, query string, values ...any) error {
	rows, err := h.db.QueryContext(ctx, query, values...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := read(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

func (h *history) summary(ctx context.Context, from, to time.Time) (summary, error) {
	found := summary{From: from.Unix(), To: to.Unix(), Printers: []*totals{}}
	byID := map[int64]*totals{}
	var since sql.NullInt64
	if err := h.db.QueryRowContext(ctx, `SELECT min(started_at) FROM period`).Scan(&since); err != nil {
		return found, err
	}
	found.Since = since.Int64
	err := h.each(ctx, func(rows *sql.Rows) error {
		var id, seconds int64
		var name string
		var state anycubic.State
		if err := rows.Scan(&id, &name, &state, &seconds); err != nil {
			return err
		}
		if byID[id] == nil {
			byID[id] = &totals{PrinterID: id, Printer: name, Seconds: map[anycubic.State]int64{}, Causes: []cause{}, Prints: map[anycubic.Outcome]int64{}}
			found.Printers = append(found.Printers, byID[id])
		}
		byID[id].Seconds[state] = seconds
		return nil
	}, `SELECT printer.id, name, state, sum(min(ended_at, ?2) - max(started_at, ?1)) FROM period JOIN printer ON printer.id = printer_id
		WHERE ended_at >= ?1 AND started_at <= ?2 GROUP BY printer.id, state ORDER BY name, printer.id`, found.From, found.To)
	if err != nil {
		return found, err
	}
	err = h.each(ctx, func(rows *sql.Rows) error {
		var id int64
		var why cause
		if err := rows.Scan(&id, &why.Reason, &why.ReasonID, &why.Count, &why.Seconds); err != nil {
			return err
		}
		if printer := byID[id]; printer != nil {
			printer.Errors += why.Count
			printer.Causes = append(printer.Causes, why)
		}
		return nil
	}, `SELECT printer_id, reason, reason_id, sum(NOT continues AND started_at >= ?1), sum(min(ended_at, ?2) - max(started_at, ?1)) AS seconds FROM period
		WHERE state = 'error' AND ended_at >= ?1 AND started_at <= ?2 GROUP BY printer_id, reason, reason_id ORDER BY 4 DESC, seconds DESC`, found.From, found.To)
	if err != nil {
		return found, err
	}
	err = h.each(ctx, func(rows *sql.Rows) error {
		var id, count int64
		var outcome anycubic.Outcome
		if err := rows.Scan(&id, &outcome, &count); err != nil {
			return err
		}
		if printer := byID[id]; printer != nil {
			printer.Prints[outcome] = count
		}
		return nil
	}, `SELECT printer_id, outcome, count(*) FROM job WHERE ended_at BETWEEN ? AND ? GROUP BY printer_id, outcome`, found.From, found.To)
	return found, err
}

func (h *history) changes(ctx context.Context, from, to time.Time) ([]change, error) {
	found := []change{}
	err := h.each(ctx, func(rows *sql.Rows) error {
		var one change
		if err := rows.Scan(&one.PrinterID, &one.Printer, &one.State, &one.StartedAt, &one.EndedAt, &one.File, &one.Reason, &one.ReasonID); err != nil {
			return err
		}
		if one.State == anycubic.Idle || one.State == anycubic.Offline {
			one.File = ""
		}
		found = append(found, one)
		return nil
	}, `SELECT printer.id, name, state, started_at, period.ended_at, coalesce(file, ''), period.reason, period.reason_id
		FROM period JOIN printer ON printer.id = period.printer_id LEFT JOIN job ON job.printer_id = period.printer_id AND job.id = period.job_id
		WHERE period.ended_at >= ? AND started_at <= ? ORDER BY started_at, period.id`, from.Unix(), to.Unix())
	return found, err
}
