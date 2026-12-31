package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/celso-alexandre/3dprinter-status/internal/anycubic"
	"github.com/celso-alexandre/3dprinter-status/internal/bambu"
)

const (
	listTimeout   = 2 * time.Minute
	deleteTimeout = 15 * time.Minute
	biggestMemory = 4096
)

// No printer tells how big its memory is, so a person types it once.
const memorySchema = `
CREATE TABLE IF NOT EXISTS memory (
	printer_id INTEGER PRIMARY KEY,
	gb         REAL NOT NULL
);
`

func (h *history) memoryOf(ctx context.Context, printerID int64) (gb float64, err error) {
	err = h.db.QueryRowContext(ctx, `SELECT gb FROM memory WHERE printer_id = ?`, printerID).Scan(&gb)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return gb, err
}

func (h *history) setMemory(ctx context.Context, printerID int64, gb float64) error {
	_, err := h.db.ExecContext(ctx, `INSERT INTO memory (printer_id, gb) VALUES (?, ?) ON CONFLICT (printer_id) DO UPDATE SET gb = excluded.gb`, printerID, gb)
	return err
}

// allowSlow lifts the limits meant for quick requests: a printer takes its time.
func allowSlow(w http.ResponseWriter, limit time.Duration) {
	control := http.NewResponseController(w)
	control.SetReadDeadline(time.Time{})
	control.SetWriteDeadline(time.Now().Add(limit + time.Minute))
}

func printerID(r *http.Request) int64 {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	return id
}

func refuseFiles(w http.ResponseWriter, err error) {
	status, text := http.StatusBadGateway, "Não deu certo com a impressora. Tente de novo."
	switch {
	case errors.Is(err, anycubic.ErrNotFree):
		status, text = http.StatusConflict, "Só dá para apagar com a impressora ligada e livre."
	case errors.Is(err, anycubic.ErrOff):
		status, text = http.StatusConflict, "A impressora está desligada."
	case errors.Is(err, anycubic.ErrNoFile):
		status, text = http.StatusConflict, "A lista mudou na impressora. Abra os arquivos de novo."
	case errors.Is(err, anycubic.ErrNoPrinter):
		status, text = http.StatusNotFound, "Essa impressora não existe mais."
	case errors.Is(err, anycubic.ErrNoChannel):
		status, text = http.StatusServiceUnavailable, "Falta o certificado da Anycubic no computador principal. Veja o README."
	case errors.Is(err, anycubic.ErrNoAnswer):
		text = "A impressora não respondeu pela nuvem da Anycubic. Tente de novo."
	case errors.Is(err, bambu.ErrSilent), errors.Is(err, bambu.ErrCode), errors.Is(err, bambu.ErrIdentity):
		refuseBambu(w, err)
		return
	}
	fmt.Fprintln(os.Stderr, "3dprinter-status: files:", err)
	reply(w, status, map[string]string{"error": text})
}

func (s *server) listFiles(w http.ResponseWriter, r *http.Request) {
	allowSlow(w, listTimeout)
	ctx, cancel := context.WithTimeout(r.Context(), listTimeout)
	defer cancel()
	id := printerID(r)
	var files []anycubic.File
	var err error
	if printer := s.bambus.find(id); printer != nil {
		files, err = printer.client.Files(ctx)
	} else {
		files, err = s.source.Files(ctx, id)
	}
	if err != nil {
		refuseFiles(w, err)
		return
	}
	used, gb := int64(0), 0.0
	for _, file := range files {
		used += file.Size
	}
	if s.history != nil {
		if gb, err = s.history.memoryOf(ctx, id); err != nil {
			fmt.Fprintln(os.Stderr, "3dprinter-status: memory size:", err)
		}
	}
	if files == nil {
		files = []anycubic.File{}
	}
	reply(w, http.StatusOK, map[string]any{"files": files, "used": used, "memory_gb": gb})
}

func (s *server) deleteFiles(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Paths []string `json:"paths"`
	}
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 2<<20)).Decode(&body) != nil || len(body.Paths) == 0 {
		reply(w, http.StatusBadRequest, map[string]string{"error": "Escolha os arquivos."})
		return
	}
	allowSlow(w, deleteTimeout)
	// Closing the page does not stop it halfway.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), deleteTimeout)
	defer cancel()
	id := printerID(r)
	var deleted int
	var err error
	if printer := s.bambus.find(id); printer != nil {
		deleted, err = printer.client.Delete(ctx, body.Paths)
	} else {
		deleted, err = s.source.DeleteFiles(ctx, id, body.Paths)
	}
	fmt.Fprintf(os.Stderr, "3dprinter-status: printer %d: %d of %d files deleted for %s\n", id, deleted, len(body.Paths), r.RemoteAddr)
	if err != nil {
		refuseFiles(w, err)
		return
	}
	reply(w, http.StatusOK, map[string]int{"deleted": deleted})
}

func (s *server) setMemory(w http.ResponseWriter, r *http.Request) {
	var body struct {
		GB float64 `json:"gb"`
	}
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<10)).Decode(&body) != nil || !(body.GB >= 0 && body.GB <= biggestMemory) {
		reply(w, http.StatusBadRequest, map[string]string{"error": "O tamanho é em GB, como 8 ou 32."})
		return
	}
	if s.history == nil {
		reply(w, http.StatusServiceUnavailable, map[string]string{"error": "O histórico não abriu neste computador."})
		return
	}
	if err := s.history.setMemory(r.Context(), printerID(r), body.GB); err != nil {
		fmt.Fprintln(os.Stderr, "3dprinter-status: memory size:", err)
		reply(w, http.StatusInternalServerError, map[string]string{"error": "O tamanho não foi salvo."})
		return
	}
	reply(w, http.StatusOK, map[string]bool{"ok": true})
}
