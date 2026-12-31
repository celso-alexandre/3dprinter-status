package main

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/celso-alexandre/3dprinter-status/internal/anycubic"
)

const (
	listenAddress = "127.0.0.1:8377"
	readEvery     = 30 * time.Second
	readTimeout   = 20 * time.Second
	recordTimeout = 5 * time.Second
	usualDays     = 30
	mostDays      = 3660
)

const (
	pagePolicy = "default-src 'none'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; connect-src 'self'; img-src 'self'; font-src 'self'; manifest-src 'self'; frame-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'"
	videoHosts = "https://*.agora.io:* wss://*.agora.io:* https://*.sd-rtn.com:* wss://*.sd-rtn.com:* https://*.rtesvc.com:* wss://*.rtesvc.com:* https://*.rtnsvc.com:* wss://*.rtnsvc.com:* https://*.realtimemesh.com:* wss://*.realtimemesh.com:* https://*.sdrtnsvc.com:* wss://*.sdrtnsvc.com:*"
)

//go:embed web
var web embed.FS

type source interface {
	SignedIn() bool
	Expires() time.Time
	SignIn(ctx context.Context, address, state string) error
	Status(ctx context.Context) ([]anycubic.Status, error)
	OpenCamera(ctx context.Context, printerID int64) (anycubic.Ticket, error)
	Files(ctx context.Context, printerID int64) ([]anycubic.File, error)
	DeleteFiles(ctx context.Context, printerID int64, paths []string) (int, error)
}

type server struct {
	mutex    sync.Mutex
	source   source
	state    string
	printers []anycubic.Status
	readAt   time.Time
	triedAt  time.Time
	failure  string
	ended    bool
	watch    watcher
	history  *history
	watchers []netip.Addr
	share    string
	cameras  *cameraList
	bambus   *bambuList
	live     *live
}

type view struct {
	SignedIn bool              `json:"signed_in"`
	Camera   bool              `json:"camera,omitempty"`
	SignIn   string            `json:"sign_in_url,omitempty"`
	Printers []anycubic.Status `json:"printers"`
	Alerts   []alert           `json:"alerts"`
	Cameras  []cameraView      `json:"cameras,omitempty"`
	Manage   bool              `json:"manage_cameras,omitempty"`
	Bambus   []bambuView       `json:"bambus,omitempty"`
	CanAdd   bool              `json:"manage_printers,omitempty"`
	ReadAt   int64             `json:"read_at,omitempty"`
	Expires  int64             `json:"expires,omitempty"`
	Failure  string            `json:"failure,omitempty"`
}

func (s *server) view(ctx context.Context) view {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	isCloudOpen := s.source.SignedIn() && !s.ended
	local := s.bambus.statuses()
	if (isCloudOpen || len(local) > 0) && time.Since(s.triedAt) >= readEvery {
		isCloudOpen = s.read(ctx, isCloudOpen, local)
	}
	result := view{SignedIn: isCloudOpen, Failure: s.failure}
	if !isCloudOpen {
		result.SignIn = anycubic.SignInURL(s.state)
		if len(local) == 0 {
			return result
		}
		result.Printers, result.Alerts, result.ReadAt = local, s.watch.alerts, s.triedAt.Unix()
		return result
	}
	result.Printers, result.Alerts = s.printers, s.watch.alerts
	if len(local) > 0 {
		result.Printers = slices.Concat(s.printers, local)
	}
	if !s.readAt.IsZero() {
		result.ReadAt = s.readAt.Unix()
	}
	if expires := s.source.Expires(); !expires.IsZero() {
		result.Expires = expires.Unix()
	}
	return result
}

// read asks the cloud, if signed in, and notes what changed on every printer it has news of. It reports whether the sign-in still holds.
func (s *server) read(ctx context.Context, isCloudOpen bool, fresh []anycubic.Status) bool {
	if isCloudOpen {
		printers, err := s.source.Status(ctx)
		switch {
		case errors.Is(err, anycubic.ErrSignInNeeded):
			s.ended, s.failure, isCloudOpen = true, "A sessão terminou. Entre de novo.", false
		case err != nil:
			fmt.Fprintln(os.Stderr, "3dprinter-status:", err)
			s.failure = "Sem resposta da Anycubic. Tentando de novo em 30 segundos."
		default:
			s.printers, s.readAt, s.failure = printers, time.Now(), ""
			fresh = slices.Concat(printers, fresh)
		}
	}
	s.triedAt = time.Now()
	if len(fresh) > 0 {
		s.watch.look(fresh, s.triedAt)
		s.record(fresh, s.triedAt)
	}
	return isCloudOpen
}

func (s *server) record(printers []anycubic.Status, now time.Time) {
	if s.history == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), recordTimeout)
	defer cancel()
	if err := s.history.record(ctx, printers, now); err != nil {
		fmt.Fprintln(os.Stderr, "3dprinter-status: history:", err)
	}
}

func (s *server) signIn(ctx context.Context, address string) error {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	if err := s.source.SignIn(ctx, address, s.state); err != nil {
		return err
	}
	s.state = anycubic.NewState()
	s.printers, s.readAt, s.triedAt, s.failure, s.ended = nil, time.Time{}, time.Time{}, "", false
	return nil
}

func explain(err error) string {
	switch {
	case errors.Is(err, anycubic.ErrOtherSignIn):
		return "Esse endereço é de uma tentativa antiga. Clique de novo em Abrir página da Anycubic e cole o endereço novo."
	case errors.Is(err, anycubic.ErrWrongAddress):
		return "Esse não é o endereço final. Ele começa com https://login/?code="
	}
	return "A Anycubic não aceitou. Clique de novo em Abrir página da Anycubic e cole o endereço novo. (" + err.Error() + ")"
}

func reply(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(body)
}

// cameraPolicy names the page's own address because a sandboxed page has no 'self'.
func cameraPolicy(host string) string {
	return "sandbox allow-scripts; default-src 'none'; style-src 'unsafe-inline'; script-src http://" + host + "/agora.js http://" + host + "/camera.js; worker-src blob:; media-src blob:; connect-src " + videoHosts + "; frame-ancestors 'self'; base-uri 'none'; form-action 'none'"
}

func isLocalName(host string) bool {
	if name, _, err := net.SplitHostPort(host); err == nil {
		host = name
	}
	host = strings.ToLower(host)
	return net.ParseIP(host) != nil || host != "" && !strings.Contains(host, ".") || strings.HasSuffix(host, ".lan") || strings.HasSuffix(host, ".local")
}

func sendFile(name, kind string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		content, err := web.ReadFile("web/" + name)
		if err != nil {
			http.Error(w, "missing file", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", kind)
		w.Write(content)
	}
}

func (s *server) isOwnAddress(host string) bool {
	return host == listenAddress || s.share != "" && host == s.share
}

func (s *server) isFromPage(r *http.Request) bool {
	return s.isOwnAddress(r.Host) && r.Header.Get("Origin") == "http://"+r.Host && r.Header.Get("Content-Type") == "application/json"
}

func (s *server) openCamera(w http.ResponseWriter, r *http.Request) {
	if !s.isFromPage(r) {
		reply(w, http.StatusForbidden, map[string]string{"error": "Pedido recusado."})
		return
	}
	var body struct {
		Printer int64 `json:"printer"`
	}
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<10)).Decode(&body) != nil {
		reply(w, http.StatusBadRequest, map[string]string{"error": "Impressora inválida."})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), readTimeout)
	defer cancel()
	s.mutex.Lock()
	defer s.mutex.Unlock()
	isOnline := slices.ContainsFunc(s.printers, func(status anycubic.Status) bool {
		return status.PrinterID == body.Printer && status.State != anycubic.Offline
	})
	if !isOnline {
		reply(w, http.StatusConflict, map[string]string{"error": "A impressora está desligada."})
		return
	}
	ticket, err := s.source.OpenCamera(ctx, body.Printer)
	if err != nil {
		fmt.Fprintln(os.Stderr, "3dprinter-status: camera:", err)
		reply(w, http.StatusBadGateway, map[string]string{"error": "A Anycubic não abriu a câmera. Se ela está aberta no celular ou no slicer, feche lá e tente de novo."})
		return
	}
	reply(w, http.StatusOK, ticket)
}

func (s *server) sendHistory(read func(ctx context.Context, from, to time.Time) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		days := usualDays
		if text := r.URL.Query().Get("days"); text != "" {
			var err error
			if days, err = strconv.Atoi(text); err != nil || days < 1 || days > mostDays {
				reply(w, http.StatusBadRequest, map[string]string{"error": "Número de dias inválido."})
				return
			}
		}
		if s.history == nil {
			reply(w, http.StatusServiceUnavailable, map[string]string{"error": "O histórico não abriu neste computador."})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), readTimeout)
		defer cancel()
		now := time.Now()
		found, err := read(ctx, now.AddDate(0, 0, -days), now)
		if err != nil {
			fmt.Fprintln(os.Stderr, "3dprinter-status: history:", err)
			reply(w, http.StatusInternalServerError, map[string]string{"error": "O histórico não pôde ser lido."})
			return
		}
		reply(w, http.StatusOK, found)
	}
}

func (s *server) mayWatch(isShared bool, r *http.Request) bool {
	if !isShared {
		return true
	}
	remote, err := netip.ParseAddrPort(r.RemoteAddr)
	return err == nil && slices.Contains(s.watchers, remote.Addr().Unmap())
}

func (s *server) handler(isShared bool) http.Handler {
	routes := http.NewServeMux()
	routes.Handle("GET /{$}", http.RedirectHandler("/printers", http.StatusFound))
	routes.HandleFunc("GET /printers", sendFile("page.html", "text/html; charset=utf-8"))
	routes.HandleFunc("GET /history", sendFile("history.html", "text/html; charset=utf-8"))
	routes.HandleFunc("GET /api/history", s.sendHistory(func(ctx context.Context, from, to time.Time) (any, error) {
		return s.history.summary(ctx, from, to)
	}))
	routes.HandleFunc("GET /api/changes", s.sendHistory(func(ctx context.Context, from, to time.Time) (any, error) {
		return s.history.changes(ctx, from, to)
	}))
	routes.HandleFunc("GET /manifest.webmanifest", sendFile("manifest.webmanifest", "application/manifest+json"))
	routes.HandleFunc("GET /icon-192.png", sendFile("icon-192.png", "image/png"))
	routes.HandleFunc("GET /icon-512.png", sendFile("icon-512.png", "image/png"))
	for _, weight := range []string{"regular", "semibold", "bold"} {
		routes.HandleFunc("GET /font/"+weight+".woff2", sendFile("font/"+weight+".woff2", "font/woff2"))
	}
	routes.HandleFunc("POST /mcp", s.mcp)
	routes.HandleFunc("GET /api/printers", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), readTimeout)
		defer cancel()
		result := s.view(ctx)
		if isShared {
			result.SignIn = ""
		}
		mayWatch := s.mayWatch(isShared, r)
		result.Camera = mayWatch && (result.SignedIn || len(result.Printers) > 0)
		if s.bambus != nil && !isShared {
			result.Bambus, result.CanAdd = s.bambus.views(), true
		}
		if s.live != nil && s.cameras != nil && mayWatch {
			result.Cameras, result.Manage = s.cameras.views(), !isShared
		}
		reply(w, http.StatusOK, result)
	})
	forWatchers := func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if !s.mayWatch(isShared, r) {
				http.NotFound(w, r)
				return
			}
			next(w, r)
		}
	}
	routes.HandleFunc("GET /camera", forWatchers(sendFile("camera.html", "text/html; charset=utf-8")))
	routes.HandleFunc("GET /camera.js", forWatchers(sendFile("camera.js", "text/javascript; charset=utf-8")))
	routes.HandleFunc("GET /agora.js", forWatchers(sendFile("agora.js", "text/javascript; charset=utf-8")))
	routes.HandleFunc("POST /api/camera", forWatchers(s.openCamera))
	fromPage := func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if !s.isFromPage(r) {
				reply(w, http.StatusForbidden, map[string]string{"error": "Pedido recusado."})
				return
			}
			next(w, r)
		}
	}
	if s.live != nil && s.cameras != nil {
		routes.HandleFunc("POST /api/cameras/{id}/watch", forWatchers(fromPage(s.watchCamera)))
		if !isShared {
			routes.HandleFunc("POST /api/cameras", fromPage(s.putCamera))
			routes.HandleFunc("DELETE /api/cameras/{id}", fromPage(s.removeCamera))
		}
	}
	routes.HandleFunc("POST /api/printers/{id}/files", forWatchers(fromPage(s.listFiles)))
	routes.HandleFunc("DELETE /api/printers/{id}/files", forWatchers(fromPage(s.deleteFiles)))
	routes.HandleFunc("PUT /api/printers/{id}/memory", forWatchers(fromPage(s.setMemory)))
	if s.bambus != nil {
		routes.HandleFunc("POST /api/bambu/{id}/watch", forWatchers(fromPage(s.watchBambu)))
		if !isShared {
			routes.HandleFunc("POST /api/bambu", fromPage(s.putBambu))
			routes.HandleFunc("DELETE /api/bambu/{id}", fromPage(s.removeBambu))
		}
	}
	routes.HandleFunc("POST /api/sign-in", func(w http.ResponseWriter, r *http.Request) {
		if isShared || !s.isFromPage(r) {
			reply(w, http.StatusForbidden, map[string]string{"error": "Pedido recusado."})
			return
		}
		var body struct {
			Address string `json:"address"`
		}
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&body) != nil {
			reply(w, http.StatusBadRequest, map[string]string{"error": "Endereço inválido."})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), time.Minute)
		defer cancel()
		if err := s.signIn(ctx, body.Address); err != nil {
			fmt.Fprintln(os.Stderr, "3dprinter-status: sign-in:", err)
			reply(w, http.StatusBadGateway, map[string]string{"error": explain(err)})
			return
		}
		reply(w, http.StatusOK, map[string]bool{"ok": true})
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isLocalName(r.Host) {
			http.Error(w, "wrong host", http.StatusForbidden)
			return
		}
		header := w.Header()
		policy := pagePolicy
		if r.URL.Path == "/camera" {
			policy = cameraPolicy(listenAddress)
			if s.isOwnAddress(r.Host) {
				policy = cameraPolicy(r.Host)
			}
		}
		header.Set("Content-Security-Policy", policy)
		header.Set("X-Content-Type-Options", "nosniff")
		header.Set("Referrer-Policy", "no-referrer")
		header.Set("Cache-Control", "no-store")
		routes.ServeHTTP(w, r)
	})
}

func (s *server) keepReading() {
	for {
		ctx, cancel := context.WithTimeout(context.Background(), readTimeout)
		s.view(ctx)
		cancel()
		time.Sleep(10 * time.Second)
	}
}

func listen(address string, handler http.Handler) error {
	fmt.Printf("http://%s/printers\n", address)
	listener := &http.Server{
		Addr: address, Handler: handler,
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 90 * time.Second, IdleTimeout: time.Minute,
		MaxHeaderBytes: 16 << 10,
	}
	return listener.ListenAndServe()
}

func serve(source source, past *history, cameras *cameraList, bambus *bambuList, share string, watchers []netip.Addr) error {
	service := &server{source: source, history: past, state: anycubic.NewState(), watchers: watchers, share: share, cameras: cameras, bambus: bambus}
	addresses := []string{listenAddress}
	if share != "" && len(watchers) > 0 {
		addresses = append(addresses, share)
	}
	var err error
	if service.live, err = newLive(addresses...); err != nil {
		fmt.Fprintln(os.Stderr, "3dprinter-status: RTSP cameras are off:", err)
	}
	ended := make(chan error, 2)
	go service.keepReading()
	go func() { ended <- listen(listenAddress, service.handler(false)) }()
	if share != "" {
		go func() { ended <- listen(share, service.handler(true)) }()
	}
	return <-ended
}
