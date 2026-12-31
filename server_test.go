package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/celso-alexandre/3dprinter-status/internal/anycubic"
)

type fakeSource struct {
	signedIn bool
	reads    int
	opened   []int64
	files    []anycubic.File
	deleted  []string
	printers []anycubic.Status
	err      error
}

func (f *fakeSource) SignedIn() bool     { return f.signedIn }
func (f *fakeSource) Expires() time.Time { return time.Time{} }
func (f *fakeSource) SignIn(_ context.Context, address, _ string) error {
	if address != "good" {
		return errors.New("bad address")
	}
	f.signedIn, f.err = true, nil
	return nil
}
func (f *fakeSource) OpenCamera(_ context.Context, printerID int64) (anycubic.Ticket, error) {
	f.opened = append(f.opened, printerID)
	return anycubic.Ticket{Channel: "secret channel"}, f.err
}
func (f *fakeSource) Files(context.Context, int64) ([]anycubic.File, error) {
	return f.files, f.err
}
func (f *fakeSource) DeleteFiles(_ context.Context, printerID int64, paths []string) (int, error) {
	f.deleted = append(f.deleted, paths...)
	return len(paths), f.err
}
func (f *fakeSource) Status(context.Context) ([]anycubic.Status, error) {
	f.reads++
	if f.printers != nil {
		return f.printers, f.err
	}
	return []anycubic.Status{{Printer: "Four", State: anycubic.Printing}}, f.err
}

func ask(service *server, method, path, body string, change func(*http.Request)) *httptest.ResponseRecorder {
	return askOn(service, false, method, path, body, change)
}

func askOn(service *server, isShared bool, method, path, body string, change func(*http.Request)) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, "http://"+listenAddress+path, strings.NewReader(body))
	request.Header.Set("Origin", "http://"+listenAddress)
	request.Header.Set("Content-Type", "application/json")
	if change != nil {
		change(request)
	}
	recorder := httptest.NewRecorder()
	service.handler(isShared).ServeHTTP(recorder, request)
	return recorder
}

func status(t *testing.T, service *server) view {
	t.Helper()
	var got view
	if err := json.Unmarshal(ask(service, "GET", "/api/printers", "", nil).Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	return got
}

func TestSignInAndCachedStatus(t *testing.T) {
	source := &fakeSource{}
	service := &server{source: source, state: "mine"}
	if got := status(t, service); got.SignedIn || !strings.Contains(got.SignIn, "state=mine") || source.reads != 0 {
		t.Fatalf("got %+v", got)
	}
	if answer := ask(service, "POST", "/api/sign-in", `{"address":"bad"}`, nil); answer.Code != http.StatusBadGateway {
		t.Fatalf("got %d", answer.Code)
	}
	if answer := ask(service, "POST", "/api/sign-in", `{"address":"good"}`, nil); answer.Code != http.StatusOK {
		t.Fatalf("got %d", answer.Code)
	}
	for range 3 {
		if got := status(t, service); !got.SignedIn || len(got.Printers) != 1 {
			t.Fatalf("got %+v", got)
		}
	}
	if source.reads != 1 {
		t.Fatalf("%d reads", source.reads)
	}
}

func TestFailuresKeepTheLastReading(t *testing.T) {
	source := &fakeSource{signedIn: true}
	service := &server{source: source, state: "mine"}
	status(t, service)
	source.err, service.triedAt = errors.New("network"), time.Time{}
	if got := status(t, service); !got.SignedIn || len(got.Printers) != 1 || got.Failure == "" {
		t.Fatalf("got %+v", got)
	}
	source.err, service.triedAt = anycubic.ErrSignInNeeded, time.Time{}
	for range 2 {
		if got := status(t, service); got.SignedIn || got.SignIn == "" {
			t.Fatalf("got %+v", got)
		}
	}
	if source.reads != 3 {
		t.Fatalf("%d reads", source.reads)
	}
}

func TestOtherSitesAreRefused(t *testing.T) {
	service := &server{source: &fakeSource{}, state: "mine"}
	changes := map[string]func(*http.Request){
		"origin": func(r *http.Request) { r.Header.Set("Origin", "https://evil.example") },
		"host":   func(r *http.Request) { r.Host = "evil.example" },
		"local":  func(r *http.Request) { r.Host = "computer.lan:8377" },
		"type":   func(r *http.Request) { r.Header.Set("Content-Type", "text/plain") },
	}
	for name, change := range changes {
		if answer := ask(service, "POST", "/api/sign-in", `{"address":"good"}`, change); answer.Code != http.StatusForbidden {
			t.Errorf("%s: got %d", name, answer.Code)
		}
	}
}

func TestReadingNeedsALocalName(t *testing.T) {
	service := &server{source: &fakeSource{signedIn: true}, state: "mine"}
	for host, want := range map[string]int{
		"127.0.0.1": 200, "192.0.2.10:8377": 200, "computer": 200, "computer.lan:8377": 200, "Computer.local": 200, "[::1]:8377": 200,
		"": 403, "evil.example": 403, "evil.example:8377": 403, "192.0.2.10.evil.example": 403, "lan.evil.example": 403,
	} {
		if answer := askOn(service, true, "GET", "/api/printers", "", func(r *http.Request) { r.Host = host }); answer.Code != want {
			t.Errorf("%q: got %d, want %d", host, answer.Code, want)
		}
	}
}

func TestSharedAddressReadsButNeverSignsIn(t *testing.T) {
	source := &fakeSource{}
	service := &server{source: source, state: "mine"}
	if answer := askOn(service, true, "GET", "/api/printers", "", nil); answer.Code != http.StatusOK || strings.Contains(answer.Body.String(), "mine") {
		t.Fatalf("got %d %s", answer.Code, answer.Body)
	}
	if answer := askOn(service, true, "POST", "/api/sign-in", `{"address":"good"}`, nil); answer.Code != http.StatusForbidden || source.signedIn {
		t.Fatalf("got %d", answer.Code)
	}
	source.signedIn = true
	if answer := askOn(service, true, "GET", "/api/printers", "", nil); !strings.Contains(answer.Body.String(), `"state":"printing"`) {
		t.Fatalf("got %s", answer.Body)
	}
}

func TestInstallFiles(t *testing.T) {
	service := &server{source: &fakeSource{}, state: "mine"}
	var manifest struct {
		Start string `json:"start_url"`
		Icons []struct {
			Source string `json:"src"`
			Kind   string `json:"type"`
		} `json:"icons"`
	}
	if err := json.Unmarshal(askOn(service, true, "GET", "/manifest.webmanifest", "", nil).Body.Bytes(), &manifest); err != nil {
		t.Fatal(err)
	}
	if answer := askOn(service, true, "GET", manifest.Start, "", nil); answer.Code != http.StatusOK || len(manifest.Icons) == 0 {
		t.Fatalf("got %d with %d icons", answer.Code, len(manifest.Icons))
	}
	for _, icon := range manifest.Icons {
		answer := askOn(service, true, "GET", icon.Source, "", nil)
		if answer.Code != http.StatusOK || http.DetectContentType(answer.Body.Bytes()) != icon.Kind {
			t.Errorf("%s: got %d", icon.Source, answer.Code)
		}
	}
}

func TestOldSignInIsExplained(t *testing.T) {
	service := &server{source: anycubic.New(anycubic.Session{}, nil), state: "new"}
	answer := ask(service, "POST", "/api/sign-in", `{"address":"https://login/?code=abc&state=old"}`, nil)
	if answer.Code != http.StatusBadGateway || !strings.Contains(answer.Body.String(), "tentativa antiga") {
		t.Fatalf("got %d %s", answer.Code, answer.Body)
	}
}

func TestFontsAreServed(t *testing.T) {
	service := &server{source: &fakeSource{}, state: "mine"}
	page := askOn(service, true, "GET", "/printers", "", nil).Body.String()
	for _, weight := range []string{"regular", "semibold", "bold"} {
		path := "/font/" + weight + ".woff2"
		answer := askOn(service, true, "GET", path, "", nil)
		if !strings.Contains(page, path) || answer.Code != http.StatusOK || !strings.HasPrefix(answer.Body.String(), "wOF2") {
			t.Errorf("%s: got %d", path, answer.Code)
		}
	}
}

func TestAlertsReachEveryReader(t *testing.T) {
	source := &fakeSource{signedIn: true, printers: []anycubic.Status{{PrinterID: 1, JobID: 5, Printer: "Four", State: anycubic.Printing}}}
	service := &server{source: source, state: "mine"}
	status(t, service)
	source.printers = []anycubic.Status{{PrinterID: 1, JobID: 5, Printer: "Four", State: anycubic.Idle, Outcome: anycubic.Finished}}
	service.triedAt = time.Time{}
	for range 2 {
		if got := status(t, service); len(got.Alerts) != 1 || got.Alerts[0].Kind != "finished" || got.Alerts[0].Printer != "Four" {
			t.Fatalf("got %+v", got.Alerts)
		}
	}
}

func TestCameraOpensOnlyOnThisComputer(t *testing.T) {
	source := &fakeSource{signedIn: true, printers: []anycubic.Status{{PrinterID: 1, State: anycubic.Printing}, {PrinterID: 2, State: anycubic.Offline}}}
	service := &server{source: source, state: "mine"}
	if got := status(t, service); !got.Camera {
		t.Fatal("no camera on this computer")
	}
	if answer := askOn(service, true, "GET", "/api/printers", "", nil); strings.Contains(answer.Body.String(), `"camera"`) {
		t.Fatal("camera offered to the network")
	}
	for _, path := range []string{"/camera", "/camera.js", "/agora.js"} {
		if answer := askOn(service, true, "GET", path, "", nil); answer.Code != http.StatusNotFound {
			t.Errorf("network got %s: %d", path, answer.Code)
		}
		if answer := ask(service, "GET", path, "", nil); answer.Code != http.StatusOK {
			t.Errorf("%s: got %d", path, answer.Code)
		}
	}
	if answer := askOn(service, true, "POST", "/api/camera", `{"printer":1}`, nil); answer.Code == http.StatusOK {
		t.Error("the network opened a camera")
	}
	for name, change := range map[string]func(*http.Request){
		"another site": func(r *http.Request) { r.Header.Set("Origin", "https://evil.example") },
		"sandbox":      func(r *http.Request) { r.Header.Set("Origin", "null") },
		"another name": func(r *http.Request) { r.Host = "computer.lan:8377" },
	} {
		if answer := ask(service, "POST", "/api/camera", `{"printer":1}`, change); answer.Code != http.StatusForbidden {
			t.Errorf("%s: got %d", name, answer.Code)
		}
	}
	for _, printer := range []string{"2", "3"} {
		if answer := ask(service, "POST", "/api/camera", `{"printer":`+printer+`}`, nil); answer.Code != http.StatusConflict {
			t.Errorf("printer %s: got %d", printer, answer.Code)
		}
	}
	if len(source.opened) != 0 {
		t.Fatalf("opened %v", source.opened)
	}
	if answer := ask(service, "POST", "/api/camera", `{"printer":1}`, nil); answer.Code != http.StatusOK || len(source.opened) != 1 {
		t.Fatalf("got %d, opened %v", answer.Code, source.opened)
	}
}

func TestCameraPageIsSandboxed(t *testing.T) {
	service := &server{source: &fakeSource{}, state: "mine"}
	policy := ask(service, "GET", "/camera", "", nil).Header().Get("Content-Security-Policy")
	if !strings.Contains(policy, "sandbox allow-scripts;") || strings.Contains(policy, "allow-same-origin") || strings.Contains(policy, "connect-src 'self'") {
		t.Fatalf("got %s", policy)
	}
	if policy := ask(service, "GET", "/printers", "", nil).Header().Get("Content-Security-Policy"); strings.Contains(policy, "agora") || !strings.Contains(policy, "frame-ancestors 'none'") {
		t.Fatalf("got %s", policy)
	}
}

func TestCameraOpensOnTheAllowedComputer(t *testing.T) {
	source := &fakeSource{signedIn: true, printers: []anycubic.Status{{PrinterID: 1, State: anycubic.Printing}}}
	service := &server{source: source, state: "mine", watchers: []netip.Addr{netip.MustParseAddr("192.0.2.20")}}
	from := func(address string) func(*http.Request) {
		return func(r *http.Request) { r.RemoteAddr = address }
	}
	for _, test := range []struct {
		address   string
		isAllowed bool
	}{{"192.0.2.20:5000", true}, {"[::ffff:192.0.2.20]:5000", true}, {"192.0.2.21:5000", false}, {"nonsense", false}} {
		opened := len(source.opened)
		answer := askOn(service, true, "GET", "/api/printers", "", from(test.address))
		if got := strings.Contains(answer.Body.String(), `"camera":true`); got != test.isAllowed {
			t.Errorf("%s: camera offered: %v", test.address, got)
		}
		for _, path := range []string{"/camera", "/camera.js", "/agora.js"} {
			if answer := askOn(service, true, "GET", path, "", from(test.address)); (answer.Code == http.StatusOK) != test.isAllowed {
				t.Errorf("%s %s: got %d", test.address, path, answer.Code)
			}
		}
		answer = askOn(service, true, "POST", "/api/camera", `{"printer":1}`, from(test.address))
		if (answer.Code == http.StatusOK) != test.isAllowed || (len(source.opened) != opened) != test.isAllowed {
			t.Errorf("%s: got %d, opened %v", test.address, answer.Code, source.opened)
		}
	}
	opened := len(source.opened)
	forged := func(r *http.Request) {
		r.RemoteAddr = "192.0.2.20:5000"
		r.Header.Set("Origin", "https://evil.example")
	}
	if answer := askOn(service, true, "POST", "/api/camera", `{"printer":1}`, forged); answer.Code != http.StatusForbidden || len(source.opened) != opened {
		t.Errorf("another site: got %d", answer.Code)
	}
	if answer := askOn(service, true, "POST", "/api/sign-in", `{"address":"good"}`, from("192.0.2.20:5000")); answer.Code != http.StatusForbidden {
		t.Errorf("sign-in: got %d", answer.Code)
	}
}

func TestCameraWorksAtTheSharedAddress(t *testing.T) {
	const share = "192.0.2.10:8377"
	source := &fakeSource{signedIn: true, printers: []anycubic.Status{{PrinterID: 1, State: anycubic.Printing}}}
	watchers, err := parseWatchers("192.0.2.20, 192.0.2.21")
	if err != nil {
		t.Fatal(err)
	}
	service := &server{source: source, state: "mine", watchers: watchers, share: share}
	status(t, service)
	from := func(address, host, origin string) func(*http.Request) {
		return func(r *http.Request) {
			r.RemoteAddr, r.Host = address, host
			r.Header.Set("Origin", origin)
		}
	}
	for _, test := range []struct {
		address, host, origin string
		code                  int
	}{
		{"192.0.2.20:5000", share, "http://" + share, http.StatusOK},
		{"192.0.2.21:5000", share, "http://" + share, http.StatusOK},
		{"192.0.2.21:5000", listenAddress, "http://" + listenAddress, http.StatusOK},
		{"192.0.2.22:5000", share, "http://" + share, http.StatusNotFound},
		{"192.0.2.20:5000", share, "http://" + listenAddress, http.StatusForbidden},
		{"192.0.2.20:5000", "192.0.2.99:8377", "http://192.0.2.99:8377", http.StatusForbidden},
	} {
		if answer := askOn(service, true, "POST", "/api/camera", `{"printer":1}`, from(test.address, test.host, test.origin)); answer.Code != test.code {
			t.Errorf("%+v: got %d", test, answer.Code)
		}
	}
	page := askOn(service, true, "GET", "/camera", "", from("192.0.2.20:5000", share, ""))
	if policy := page.Header().Get("Content-Security-Policy"); !strings.Contains(policy, "http://"+share+"/camera.js") {
		t.Errorf("got %s", policy)
	}
	if answer := askOn(service, true, "POST", "/api/sign-in", `{"address":"good"}`, from("192.0.2.20:5000", share, "http://"+share)); answer.Code != http.StatusForbidden {
		t.Errorf("sign-in: got %d", answer.Code)
	}
}

func TestWatcherList(t *testing.T) {
	if got, err := parseWatchers(""); err != nil || len(got) != 0 {
		t.Errorf("empty: got %v, %v", got, err)
	}
	if _, err := parseWatchers("192.0.2.20,nonsense"); err == nil {
		t.Error("nonsense was accepted")
	}
}
