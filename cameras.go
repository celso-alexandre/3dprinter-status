package main

import (
	"crypto/cipher"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/bluenviron/gortsplib/v5/pkg/base"
)

const (
	mostCameras    = 16
	longestName    = 60
	longestAddress = 1000
)

var (
	errNoCamera       = errors.New("no such camera")
	errTooManyCameras = errors.New("too many cameras")
	errCameraName     = errors.New("wrong camera name")
	errCameraAddress  = errors.New("wrong camera address")
	errCameraLocked   = errors.New("the camera address was saved with another key")
)

// camera is an RTSP camera. The address usually carries a password: it never leaves this program.
type camera struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Printer int64  `json:"printer,omitempty"`
	Address string `json:"address"`
}

type cameraView struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Printer int64  `json:"printer,omitempty"`
}

type cameraList struct {
	mutex  sync.Mutex
	db     *sql.DB
	secret cipher.AEAD
	all    []camera
}

const cameraSchema = `
CREATE TABLE IF NOT EXISTS camera (
	id         TEXT PRIMARY KEY,
	name       TEXT NOT NULL,
	printer_id INTEGER NOT NULL,
	address    BLOB NOT NULL
);
`

func openCameraList(db *sql.DB, secret cipher.AEAD) (*cameraList, error) {
	if _, err := db.Exec(cameraSchema); err != nil {
		return nil, err
	}
	rows, err := db.Query(`SELECT id, name, printer_id, address FROM camera ORDER BY rowid`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := &cameraList{db: db, secret: secret}
	for rows.Next() {
		var saved camera
		var sealed []byte
		if err := rows.Scan(&saved.ID, &saved.Name, &saved.Printer, &sealed); err != nil {
			return nil, err
		}
		// With another key the camera stays, without an address, until it is typed again.
		if address, err := secret.Open(nil, nil, sealed, []byte(saved.ID)); err == nil {
			saved.Address = string(address)
		} else {
			fmt.Fprintf(os.Stderr, "3dprinter-status: camera %q: its address was saved with another key\n", saved.Name)
		}
		list.all = append(list.all, saved)
	}
	return list, rows.Err()
}

func (l *cameraList) save(changed camera) error {
	sealed := l.secret.Seal(nil, nil, []byte(changed.Address), []byte(changed.ID))
	_, err := l.db.Exec(`INSERT INTO camera (id, name, printer_id, address) VALUES (?, ?, ?, ?)
		ON CONFLICT (id) DO UPDATE SET name = excluded.name, printer_id = excluded.printer_id, address = excluded.address`,
		changed.ID, changed.Name, changed.Printer, sealed)
	return err
}

func (l *cameraList) views() []cameraView {
	l.mutex.Lock()
	defer l.mutex.Unlock()
	views := make([]cameraView, 0, len(l.all))
	for _, camera := range l.all {
		views = append(views, cameraView{ID: camera.ID, Name: camera.Name, Printer: camera.Printer})
	}
	return views
}

func (l *cameraList) find(id string) (camera, bool) {
	l.mutex.Lock()
	defer l.mutex.Unlock()
	index := slices.IndexFunc(l.all, func(camera camera) bool { return camera.ID == id })
	if index < 0 {
		return camera{}, false
	}
	return l.all[index], true
}

func isCameraAddress(address string) bool {
	parsed, err := base.ParseURL(address)
	return err == nil && len(address) <= longestAddress && (*url.URL)(parsed).Hostname() != ""
}

// put adds a camera, or changes the one with the same ID. Without an address, a changed camera keeps its own.
func (l *cameraList) put(changed camera) (camera, error) {
	changed.Name, changed.Address = strings.TrimSpace(changed.Name), strings.TrimSpace(changed.Address)
	if changed.Name == "" || utf8.RuneCountInString(changed.Name) > longestName {
		return camera{}, errCameraName
	}
	l.mutex.Lock()
	defer l.mutex.Unlock()
	all := slices.Clone(l.all)
	index := slices.IndexFunc(all, func(camera camera) bool { return camera.ID == changed.ID })
	if changed.ID != "" && index < 0 {
		return camera{}, errNoCamera
	}
	if index >= 0 && changed.Address == "" {
		changed.Address = all[index].Address
	}
	if !isCameraAddress(changed.Address) {
		return camera{}, errCameraAddress
	}
	if index >= 0 {
		all[index] = changed
	} else {
		if len(all) >= mostCameras {
			return camera{}, errTooManyCameras
		}
		changed.ID = rand.Text()
		all = append(all, changed)
	}
	if err := l.save(changed); err != nil {
		return camera{}, err
	}
	l.all = all
	return changed, nil
}

func (l *cameraList) remove(id string) error {
	l.mutex.Lock()
	defer l.mutex.Unlock()
	kept := slices.DeleteFunc(slices.Clone(l.all), func(camera camera) bool { return camera.ID == id })
	if len(kept) == len(l.all) {
		return errNoCamera
	}
	if _, err := l.db.Exec(`DELETE FROM camera WHERE id = ?`, id); err != nil {
		return err
	}
	l.all = kept
	return nil
}

func explainCamera(err error) (int, string) {
	switch {
	case errors.Is(err, errNoCamera):
		return http.StatusNotFound, "Essa câmera não existe mais."
	case errors.Is(err, errTooManyCameras):
		return http.StatusConflict, fmt.Sprintf("O limite é de %d câmeras.", mostCameras)
	case errors.Is(err, errCameraName):
		return http.StatusBadRequest, fmt.Sprintf("Dê um nome de até %d letras.", longestName)
	case errors.Is(err, errCameraAddress):
		return http.StatusBadRequest, "O endereço precisa começar com rtsp:// ou rtsps://. Se a senha tem símbolos, escreva-os codificados: @ vira %40, # vira %23."
	case errors.Is(err, errCameraLocked):
		return http.StatusConflict, "O endereço salvo não abre mais, porque a chave mudou. Edite a câmera e digite o endereço de novo."
	case errors.Is(err, errCameraPassword):
		return http.StatusBadGateway, "A câmera recusou o usuário ou a senha."
	case errors.Is(err, errCameraPath):
		return http.StatusBadGateway, "A câmera respondeu, mas esse endereço não existe nela. Confira o final do endereço."
	case errors.Is(err, errCameraH265):
		return http.StatusBadGateway, "Essa câmera envia H.265. Mude para H.264 nas configurações dela, ou use o endereço do segundo canal."
	case errors.Is(err, errCameraFormat):
		return http.StatusBadGateway, "Essa câmera não envia vídeo H.264."
	case errors.Is(err, errCameraSilent):
		return http.StatusBadGateway, "A câmera não respondeu. Ela está ligada e na mesma rede?"
	}
	return http.StatusInternalServerError, "Não deu certo neste computador. Veja o registro do programa."
}

func refuseCamera(w http.ResponseWriter, err error) {
	status, text := explainCamera(err)
	if status == http.StatusInternalServerError {
		fmt.Fprintln(os.Stderr, "3dprinter-status: cameras:", err)
	}
	reply(w, status, map[string]string{"error": text})
}

func (s *server) putCamera(w http.ResponseWriter, r *http.Request) {
	var changed camera
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&changed) != nil {
		reply(w, http.StatusBadRequest, map[string]string{"error": "Câmera inválida."})
		return
	}
	before, _ := s.cameras.find(changed.ID)
	saved, err := s.cameras.put(changed)
	if err != nil {
		refuseCamera(w, err)
		return
	}
	if before.ID != "" && before.Address != saved.Address {
		s.live.drop(saved.ID)
	}
	reply(w, http.StatusOK, cameraView{ID: saved.ID, Name: saved.Name, Printer: saved.Printer})
}

func (s *server) removeCamera(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := s.cameras.remove(id); err != nil {
		refuseCamera(w, err)
		return
	}
	s.live.drop(id)
	reply(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *server) watchCamera(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Offer string `json:"offer"`
	}
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&body) != nil || body.Offer == "" {
		reply(w, http.StatusBadRequest, map[string]string{"error": "Pedido inválido."})
		return
	}
	camera, isKnown := s.cameras.find(r.PathValue("id"))
	if !isKnown {
		refuseCamera(w, errNoCamera)
		return
	}
	if camera.Address == "" {
		refuseCamera(w, errCameraLocked)
		return
	}
	answer, err := s.live.join(r.Context(), camera, body.Offer)
	if err != nil {
		refuseCamera(w, err)
		return
	}
	reply(w, http.StatusOK, map[string]string{"answer": answer})
}
