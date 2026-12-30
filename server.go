package main

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/celso-alexandre/anycubic-status/internal/anycubic"
)

const (
	listenAddress = "127.0.0.1:8377"
	readEvery     = 30 * time.Second
	readTimeout   = 20 * time.Second
)

//go:embed web
var web embed.FS

type source interface {
	SignedIn() bool
	Expires() time.Time
	SignIn(ctx context.Context, address, state string) error
	Status(ctx context.Context) ([]anycubic.Status, error)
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
}

type view struct {
	SignedIn bool              `json:"signed_in"`
	SignIn   string            `json:"sign_in_url,omitempty"`
	Printers []anycubic.Status `json:"printers"`
	Alerts   []alert           `json:"alerts"`
	ReadAt   int64             `json:"read_at,omitempty"`
	Expires  int64             `json:"expires,omitempty"`
	Failure  string            `json:"failure,omitempty"`
}

func (s *server) view(ctx context.Context) view {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	if !s.source.SignedIn() || s.ended {
		return view{SignIn: anycubic.SignInURL(s.state), Failure: s.failure}
	}
	if time.Since(s.triedAt) >= readEvery {
		printers, err := s.source.Status(ctx)
		s.triedAt = time.Now()
		switch {
		case errors.Is(err, anycubic.ErrSignInNeeded):
			s.ended, s.failure = true, "A sessão terminou. Entre de novo."
			return view{SignIn: anycubic.SignInURL(s.state), Failure: s.failure}
		case err != nil:
			fmt.Fprintln(os.Stderr, "anycubic-status:", err)
			s.failure = "Sem resposta da Anycubic. Tentando de novo em 30 segundos."
		default:
			s.printers, s.readAt, s.failure = printers, s.triedAt, ""
			s.watch.look(printers, s.triedAt)
		}
	}
	result := view{SignedIn: true, Printers: s.printers, Alerts: s.watch.alerts, Failure: s.failure}
	if !s.readAt.IsZero() {
		result.ReadAt = s.readAt.Unix()
	}
	if expires := s.source.Expires(); !expires.IsZero() {
		result.Expires = expires.Unix()
	}
	return result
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

func (s *server) handler(isShared bool) http.Handler {
	routes := http.NewServeMux()
	routes.Handle("GET /{$}", http.RedirectHandler("/printers", http.StatusFound))
	routes.HandleFunc("GET /printers", sendFile("page.html", "text/html; charset=utf-8"))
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
		reply(w, http.StatusOK, result)
	})
	routes.HandleFunc("POST /api/sign-in", func(w http.ResponseWriter, r *http.Request) {
		if isShared || r.Host != listenAddress || r.Header.Get("Origin") != "http://"+listenAddress || r.Header.Get("Content-Type") != "application/json" {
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
			fmt.Fprintln(os.Stderr, "anycubic-status: sign-in:", err)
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
		header.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; connect-src 'self'; img-src 'self'; font-src 'self'; manifest-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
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

func serve(source source, share string) error {
	service := &server{source: source, state: anycubic.NewState()}
	ended := make(chan error, 2)
	go service.keepReading()
	go func() { ended <- listen(listenAddress, service.handler(false)) }()
	if share != "" {
		go func() { ended <- listen(share, service.handler(true)) }()
	}
	return <-ended
}
