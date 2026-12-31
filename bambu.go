package main

import (
	"cmp"
	"context"
	"crypto/cipher"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/celso-alexandre/3dprinter-status/internal/anycubic"
	"github.com/celso-alexandre/3dprinter-status/internal/bambu"
)

const (
	mostBambus  = 16
	longestCode = 32
)

var (
	errNoBambu      = errors.New("no such printer")
	errBambuName    = errors.New("wrong printer name")
	errBambuAddress = errors.New("wrong printer address")
	errBambuCode    = errors.New("wrong access code")
	errTooMany      = errors.New("too many printers")
)

const bambuSchema = `
CREATE TABLE IF NOT EXISTS bambu (
	serial  TEXT PRIMARY KEY,
	name    TEXT NOT NULL,
	address TEXT NOT NULL,
	code    BLOB NOT NULL,
	pin     TEXT NOT NULL,
	job     TEXT NOT NULL
);
`

type bambuPrinter struct {
	bambu.Printer
	client *bambu.Client
	stop   context.CancelFunc
}

// bambuView goes only to the computer the program runs on. It never has the access code.
type bambuView struct {
	ID      int64  `json:"id"`
	Name    string `json:"name"`
	Address string `json:"address"`
}

type bambuList struct {
	mutex  sync.Mutex
	db     *sql.DB
	secret cipher.AEAD
	all    []*bambuPrinter
	check  func(ctx context.Context, address, code string) (serial, pin string, err error)
}

func openBambuList(db *sql.DB, secret cipher.AEAD) (*bambuList, error) {
	if _, err := db.Exec(bambuSchema); err != nil {
		return nil, err
	}
	// The first version kept the card size here.
	var hasSize bool
	if err := db.QueryRow(`SELECT count(*) FROM pragma_table_info('bambu') WHERE name = 'card_gb'`).Scan(&hasSize); err != nil {
		return nil, err
	}
	if hasSize {
		if _, err := db.Exec(`ALTER TABLE bambu DROP COLUMN card_gb`); err != nil {
			return nil, err
		}
	}
	rows, err := db.Query(`SELECT serial, name, address, code, pin, job FROM bambu ORDER BY rowid`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := &bambuList{db: db, secret: secret, check: bambu.Check}
	for rows.Next() {
		saved := &bambuPrinter{}
		var sealed []byte
		var jobText string
		if err := rows.Scan(&saved.Serial, &saved.Name, &saved.Address, &sealed, &saved.Pin, &jobText); err != nil {
			return nil, err
		}
		var job bambu.Job
		json.Unmarshal([]byte(jobText), &job)
		if code, err := secret.Open(nil, nil, sealed, []byte(saved.Serial)); err == nil {
			saved.Code = string(code)
		} else {
			fmt.Fprintf(os.Stderr, "3dprinter-status: %s: its access code was saved with another key\n", saved.Name)
		}
		list.start(saved, job)
		list.all = append(list.all, saved)
	}
	return list, rows.Err()
}

func (l *bambuList) start(printer *bambuPrinter, job bambu.Job) {
	ctx, stop := context.WithCancel(context.Background())
	serial := printer.Serial
	printer.stop = stop
	printer.client = bambu.New(printer.Printer, job, func(job bambu.Job) {
		text, _ := json.Marshal(job)
		if _, err := l.db.Exec(`UPDATE bambu SET job = ? WHERE serial = ?`, string(text), serial); err != nil {
			fmt.Fprintln(os.Stderr, "3dprinter-status: saving a print:", err)
		}
	})
	if printer.Code != "" {
		go printer.client.Run(ctx)
	}
}

func (l *bambuList) statuses() []anycubic.Status {
	if l == nil {
		return nil
	}
	l.mutex.Lock()
	defer l.mutex.Unlock()
	var found []anycubic.Status
	for _, printer := range l.all {
		found = append(found, printer.client.Status())
	}
	return found
}

func (l *bambuList) views() []bambuView {
	l.mutex.Lock()
	defer l.mutex.Unlock()
	views := []bambuView{}
	for _, printer := range l.all {
		views = append(views, bambuView{ID: bambu.IDOf(printer.Serial), Name: printer.Name, Address: printer.Address})
	}
	return views
}

func (l *bambuList) find(id int64) *bambuPrinter {
	if l == nil {
		return nil
	}
	l.mutex.Lock()
	defer l.mutex.Unlock()
	for _, printer := range l.all {
		if bambu.IDOf(printer.Serial) == id {
			return printer
		}
	}
	return nil
}

// put adds a printer, or changes the one with this ID. Without a code, a changed printer keeps its own.
func (l *bambuList) put(ctx context.Context, changed bambuView, code string) error {
	changed.Name, changed.Address, code = strings.TrimSpace(changed.Name), strings.TrimSpace(changed.Address), strings.TrimSpace(code)
	if changed.Name == "" || utf8.RuneCountInString(changed.Name) > longestName {
		return errBambuName
	}
	if address, err := netip.ParseAddr(changed.Address); err != nil || !address.Is4() || !address.IsPrivate() {
		return errBambuAddress
	}
	before := l.find(changed.ID)
	if changed.ID != 0 && before == nil {
		return errNoBambu
	}
	if before != nil {
		code = cmp.Or(code, before.Code)
	}
	if code == "" || len(code) > longestCode {
		return errBambuCode
	}
	serial, pin, err := l.check(ctx, changed.Address, code)
	if err != nil {
		return err
	}
	if before != nil && before.Serial != serial {
		return bambu.ErrIdentity
	}
	l.mutex.Lock()
	defer l.mutex.Unlock()
	index := slices.IndexFunc(l.all, func(printer *bambuPrinter) bool { return printer.Serial == serial })
	if index < 0 && len(l.all) >= mostBambus {
		return errTooMany
	}
	sealed := l.secret.Seal(nil, nil, []byte(code), []byte(serial))
	if _, err := l.db.Exec(`INSERT INTO bambu (serial, name, address, code, pin, job) VALUES (?, ?, ?, ?, ?, '{}')
		ON CONFLICT (serial) DO UPDATE SET name = excluded.name, address = excluded.address, code = excluded.code, pin = excluded.pin`,
		serial, changed.Name, changed.Address, sealed, pin); err != nil {
		return err
	}
	if index >= 0 {
		l.all[index].stop()
	}
	var jobText string
	var job bambu.Job
	if err := l.db.QueryRow(`SELECT job FROM bambu WHERE serial = ?`, serial).Scan(&jobText); err == nil {
		json.Unmarshal([]byte(jobText), &job)
	}
	saved := &bambuPrinter{Printer: bambu.Printer{Serial: serial, Name: changed.Name, Address: changed.Address, Code: code, Pin: pin}}
	l.start(saved, job)
	if index >= 0 {
		l.all[index] = saved
	} else {
		l.all = append(l.all, saved)
	}
	return nil
}

func (l *bambuList) remove(id int64) error {
	l.mutex.Lock()
	defer l.mutex.Unlock()
	index := slices.IndexFunc(l.all, func(printer *bambuPrinter) bool { return bambu.IDOf(printer.Serial) == id })
	if index < 0 {
		return errNoBambu
	}
	if _, err := l.db.Exec(`DELETE FROM bambu WHERE serial = ?`, l.all[index].Serial); err != nil {
		return err
	}
	l.all[index].stop()
	l.all = slices.Delete(l.all, index, index+1)
	return nil
}

func refuseBambu(w http.ResponseWriter, err error) {
	status, text := http.StatusBadGateway, "Não deu certo com a impressora. Tente de novo."
	switch {
	case errors.Is(err, errNoBambu):
		status, text = http.StatusNotFound, "Essa impressora não existe mais."
	case errors.Is(err, errTooMany):
		status, text = http.StatusConflict, fmt.Sprintf("O limite é de %d impressoras.", mostBambus)
	case errors.Is(err, errBambuName):
		status, text = http.StatusBadRequest, fmt.Sprintf("Dê um nome de até %d letras.", longestName)
	case errors.Is(err, errBambuAddress):
		status, text = http.StatusBadRequest, "O endereço IP precisa ser da sua rede, como 192.168.0.50."
	case errors.Is(err, errBambuCode):
		status, text = http.StatusBadRequest, "Digite o código de acesso que aparece na tela da impressora."
	case errors.Is(err, bambu.ErrCode):
		text = "A impressora recusou o código de acesso. Confira na tela dela."
	case errors.Is(err, bambu.ErrIdentity):
		status, text = http.StatusConflict, "Outra impressora ou aparelho responde nesse endereço. Confira o IP na tela da impressora."
	case errors.Is(err, bambu.ErrSilent):
		text = "A impressora não respondeu. Ela está ligada e na mesma rede?"
	}
	if status == http.StatusBadGateway {
		fmt.Fprintln(os.Stderr, "3dprinter-status: bambu:", err)
	}
	reply(w, status, map[string]string{"error": text})
}

func (s *server) putBambu(w http.ResponseWriter, r *http.Request) {
	var body struct {
		bambuView
		Code string `json:"code"`
	}
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&body) != nil {
		reply(w, http.StatusBadRequest, map[string]string{"error": "Impressora inválida."})
		return
	}
	if err := s.bambus.put(r.Context(), body.bambuView, body.Code); err != nil {
		refuseBambu(w, err)
		return
	}
	reply(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *server) removeBambu(w http.ResponseWriter, r *http.Request) {
	if err := s.bambus.remove(printerID(r)); err != nil {
		refuseBambu(w, err)
		return
	}
	reply(w, http.StatusOK, map[string]bool{"ok": true})
}

// watchBambu sends pictures one after the other, each after its size in 4 bytes.
func (s *server) watchBambu(w http.ResponseWriter, r *http.Request) {
	printer := s.bambus.find(printerID(r))
	if printer == nil {
		refuseBambu(w, errNoBambu)
		return
	}
	io.Copy(io.Discard, http.MaxBytesReader(w, r.Body, 1<<10))
	allowSlow(w, time.Minute)
	pictures, leave := printer.client.Watch()
	defer leave()
	isStarted := false
	control := http.NewResponseController(w)
	for {
		select {
		case <-r.Context().Done():
			return
		case picture, isLive := <-pictures:
			if !isLive {
				if !isStarted {
					reply(w, http.StatusBadGateway, map[string]string{"error": "A câmera da impressora não respondeu."})
				}
				return
			}
			if !isStarted {
				w.Header().Set("Content-Type", "application/octet-stream")
				isStarted = true
			}
			control.SetWriteDeadline(time.Now().Add(20 * time.Second))
			if _, err := w.Write(append(binary.BigEndian.AppendUint32(nil, uint32(len(picture))), picture...)); err != nil {
				return
			}
			if control.Flush() != nil {
				return
			}
		}
	}
}
