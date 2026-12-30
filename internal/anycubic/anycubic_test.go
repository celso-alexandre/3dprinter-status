package anycubic

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStates(t *testing.T) {
	cases := []struct {
		name, printer, job string
		state              State
		outcome            Outcome
	}{
		{"offline beats an old job", `{"device_status":2,"is_printing":2}`, `{"print_status":1}`, Offline, NoOutcome},
		{"idle without jobs", `{"device_status":1,"is_printing":1}`, ``, Idle, NoOutcome},
		{"idle after a finished job", `{"device_status":1,"is_printing":1}`, `{"print_status":2,"reason":0}`, Idle, Finished},
		{"idle after a stopped job", `{"device_status":1,"is_printing":1}`, `{"print_status":3,"reason":0}`, Idle, Stopped},
		{"idle after a failed job", `{"device_status":1,"is_printing":1}`, `{"print_status":3,"reason":"clogged"}`, Idle, Failed},
		{"printing with numbers as text", `{"device_status":"1","is_printing":"2"}`, `{"print_status":"1","pause":"0"}`, Printing, NoOutcome},
		{"heating", `{"device_status":1,"is_printing":2}`, `{"print_status":6}`, Preparing, NoOutcome},
		{"leveling", `{"device_status":1,"is_printing":2}`, `{"print_status":9}`, Preparing, NoOutcome},
		{"paused by a person", `{"device_status":1,"is_printing":2}`, `{"print_status":1,"pause":1,"reason":0}`, Paused, NoOutcome},
		{"paused with a reason", `{"device_status":1,"is_printing":2}`, `{"print_status":1,"pause":1,"reason":"out of filament"}`, Error, NoOutcome},
		{"paused with a reason number", `{"device_status":1,"is_printing":2}`, `{"print_status":1,"pause":1,"reason_id":10402}`, Error, NoOutcome},
		{"busy without a cloud job", `{"device_status":1,"is_printing":2}`, `{"print_status":2}`, Busy, Finished},
		{"free with a running job", `{"device_status":1,"is_printing":1}`, `{"print_status":1}`, Unclear, NoOutcome},
		{"undocumented job number while busy", `{"device_status":1,"is_printing":2}`, `{"print_status":27,"settings":{"state":"nozzle_purging"}}`, Preparing, NoOutcome},
		{"undocumented job number, paused", `{"device_status":1,"is_printing":2}`, `{"print_status":27,"pause":1}`, Paused, NoOutcome},
		{"undocumented job number while free", `{"device_status":1,"is_printing":1}`, `{"print_status":27}`, Idle, NoOutcome},
		{"failed with only a number", `{"device_status":2,"is_printing":1}`, `{"print_status":3,"pause":4,"reason":"11833"}`, Offline, Failed},
		{"unknown printer word", `{"device_status":1,"is_printing":7}`, ``, Unclear, NoOutcome},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			var machine printer
			if err := json.Unmarshal([]byte(test.printer), &machine); err != nil {
				t.Fatal(err)
			}
			var latest *job
			if test.job != "" {
				latest = new(job)
				if err := json.Unmarshal([]byte(test.job), latest); err != nil {
					t.Fatal(err)
				}
			}
			got := statusOf(machine, latest)
			if got.State != test.state || got.Outcome != test.outcome {
				t.Fatalf("got %s/%q, want %s/%q", got.State, got.Outcome, test.state, test.outcome)
			}
		})
	}
}

func TestSettingsAsTextObjectOrRubbish(t *testing.T) {
	for _, settings := range []string{`"{\"curr_layer\":12,\"total_layers\":240}"`, `{"curr_layer":"12","total_layers":240}`} {
		var found job
		if err := json.Unmarshal([]byte(`{"settings":`+settings+`}`), &found); err != nil {
			t.Fatal(err)
		}
		if found.Settings.Layer != 12 || found.Settings.Layers != 240 {
			t.Fatalf("%s gave %+v", settings, found.Settings)
		}
	}
	for _, settings := range []string{`""`, `null`, `[]`, `"rubbish"`} {
		var found job
		if err := json.Unmarshal([]byte(`{"settings":`+settings+`}`), &found); err != nil {
			t.Fatalf("%s: %v", settings, err)
		}
	}
}

func TestSignature(t *testing.T) {
	if got := signature("1790000000000", "11111111-2222-4333-a444-555555555555"); len(got) != 32 || got != strings.ToUpper(got) {
		t.Fatalf("got %q", got)
	}
}

func TestCodeOnlyFromOurSignIn(t *testing.T) {
	if code, err := codeFrom(" https://login/?code=abc123&state=mine\n", "mine"); err != nil || code != "abc123" {
		t.Fatalf("got %q, %v", code, err)
	}
	for _, address := range []string{
		"", "abc123", "https://login/?code=abc123", "https://login/?code=abc123&state=other",
		"https://login/?state=mine", "http://login/?code=abc123&state=mine", "https://evil.example/?code=abc123&state=mine",
	} {
		if _, err := codeFrom(address, "mine"); err == nil {
			t.Errorf("accepted %q", address)
		}
	}
}

type cloud struct {
	token     string
	exchanges int
	refuseAll bool
	camera    string
	order     string
	paths     map[string]int
}

func (c *cloud) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c.paths[r.Method+" "+r.URL.Path]++
	timestamp, nonce := r.Header.Get("XX-Timestamp"), r.Header.Get("XX-Nonce")
	if r.Header.Get("XX-Signature") != signature(timestamp, nonce) {
		w.Write([]byte(`{"code":0,"msg":"bad signature"}`))
		return
	}
	switch r.URL.Path {
	case pathCode:
		w.Write([]byte(`{"code":1,"data":{"access_token":"account"}}`))
		return
	case pathSession:
		c.exchanges++
		if c.refuseAll {
			w.Write([]byte(`{"code":0,"msg":"expired"}`))
			return
		}
		c.token = "fresh"
		w.Write([]byte(`{"code":1,"data":{"token":"fresh"}}`))
		return
	}
	if c.refuseAll || r.Header.Get("XX-Token") != c.token {
		w.Write([]byte(`{"code":10001,"msg":"token"}`))
		return
	}
	switch r.URL.Path {
	case pathPrinters:
		w.Write([]byte(`{"code":1,"data":[{"id":7,"name":"Four","machine_type":20030,"device_status":1,"is_printing":2},{"id":8,"name":"Seven","machine_type":20030,"device_status":1,"is_printing":1}]}`))
	case pathJobs:
		w.Write([]byte(`{"code":1,"data":[{"id":3,"printer_id":7,"gcode_name":"new.gcode","print_status":1,"pause":1,"progress":43,"remain_time":61,"reason":0,"settings":"{\"curr_layer\":5,\"total_layers\":9}"},{"id":2,"printer_id":7,"gcode_name":"old.gcode","print_status":2}]}`))
	case pathOrder:
		body, _ := io.ReadAll(r.Body)
		c.order = string(body)
		w.Write([]byte(c.camera))
	case pathJob:
		w.Write([]byte(`{"code":1,"data":{"id":3,"reason_id":10402}}`))
	default:
		http.NotFound(w, r)
	}
}

func start(t *testing.T, fake *cloud, session Session) (*Client, *Session) {
	t.Helper()
	fake.paths = map[string]int{}
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)
	saved := new(Session)
	client := New(session, func(session Session) error { *saved = session; return nil })
	client.base = server.URL
	return client, saved
}

func TestSignInThenStatus(t *testing.T) {
	fake := &cloud{}
	client, saved := start(t, fake, Session{})
	if err := client.SignIn(context.Background(), "https://login/?code=abc&state=mine", "mine"); err != nil {
		t.Fatal(err)
	}
	if saved.AccessToken != "account" || saved.Token != "fresh" || saved.ComputerID == "" {
		t.Fatal("the session was not saved whole")
	}
	got, err := client.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d printers", len(got))
	}
	first := got[0]
	if first.State != Error || first.ReasonID != 10402 || first.File != "new.gcode" || first.Percent != 43 || first.Layer != 5 || first.MinutesLeft != 61 {
		t.Fatalf("got %+v", first)
	}
	if got[1].State != Idle || got[1].File != "" {
		t.Fatalf("got %+v", got[1])
	}
	allowed := map[string]bool{"GET " + pathCode: true, "POST " + pathSession: true, "POST " + pathPrinters: true, "GET " + pathJobs: true, "GET " + pathJob: true}
	for path := range fake.paths {
		if !allowed[path] {
			t.Errorf("unexpected request %s", path)
		}
	}
}

func TestReplacedSessionIsRenewedOnce(t *testing.T) {
	fake := &cloud{token: "someone else"}
	client, saved := start(t, fake, Session{AccessToken: "account", Token: "stale", ComputerID: "PC"})
	if _, err := client.Status(context.Background()); err != nil {
		t.Fatal(err)
	}
	if fake.exchanges != 1 || saved.Token != "fresh" || saved.ComputerID != "PC" {
		t.Fatalf("%d exchanges", fake.exchanges)
	}
}

func TestRefusedSignInAsksForANewOne(t *testing.T) {
	fake := &cloud{refuseAll: true}
	client, _ := start(t, fake, Session{AccessToken: "account", Token: "stale"})
	if _, err := client.Status(context.Background()); !errors.Is(err, ErrSignInNeeded) {
		t.Fatalf("got %v", err)
	}
	if fake.exchanges != 1 {
		t.Fatalf("%d exchanges", fake.exchanges)
	}
	if _, err := New(Session{}, nil).Status(context.Background()); !errors.Is(err, ErrSignInNeeded) {
		t.Fatalf("got %v", err)
	}
}

func TestRenewalsStopInATugOfWar(t *testing.T) {
	fake := &cloud{token: "someone else"}
	client, _ := start(t, fake, Session{AccessToken: "account", Token: "stale"})
	for range renewalLimit {
		if _, err := client.Status(context.Background()); err != nil {
			t.Fatal(err)
		}
		fake.token = "someone else"
	}
	if _, err := client.Status(context.Background()); !errors.Is(err, ErrSignInNeeded) {
		t.Fatalf("got %v", err)
	}
	if fake.exchanges != renewalLimit {
		t.Fatalf("%d exchanges", fake.exchanges)
	}
}

func TestErrorsNeverCarryTheCode(t *testing.T) {
	client := New(Session{}, nil)
	client.base = "http://127.0.0.1:1"
	err := client.SignIn(context.Background(), "https://login/?code=topsecret&state=mine", "mine")
	if err == nil || strings.Contains(err.Error(), "topsecret") {
		t.Fatalf("got %v", err)
	}
}

func TestStoreIsPrivate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "folder", "session.json")
	if empty, err := Load(path); err != nil || empty != (Session{}) {
		t.Fatalf("got %v", err)
	}
	want := Session{AccessToken: "a", Token: "b", ComputerID: "c"}
	if err := Save(path, want); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v, %v", info.Mode(), err)
	}
	if got, err := Load(path); err != nil || got != want {
		t.Fatalf("round trip failed: %v", err)
	}
}

func TestOpenCamera(t *testing.T) {
	session := Session{AccessToken: "account", Token: "fresh"}
	good := `{"code":1,"data":{"shengwang":{"appid":"app","channel":"room","rtc_token":"pass","client_uid":"12","uid":34,"encryption_mode":"AES_256_GCM2","encryption_key":"key","encryption_kdf_salt":"c2FsdA=="}}}`
	fake := &cloud{token: "fresh", camera: good}
	client, _ := start(t, fake, session)
	ticket, err := client.OpenCamera(context.Background(), 7)
	if err != nil || ticket != (Ticket{AppID: "app", Channel: "room", Token: "pass", ViewerUID: 12, PrinterUID: 34, Mode: "aes-256-gcm2", Key: "key", Salt: "c2FsdA=="}) {
		t.Fatalf("got %+v, %v", ticket, err)
	}
	if fake.order != `{"order_id":"1001","printer_id":7,"shengwang_rtc_support":true}` {
		t.Fatalf("sent %s", fake.order)
	}
	for _, bad := range []string{`{"code":1,"data":{"msgid":"x"}}`, strings.Replace(good, `"encryption_key":"key",`, "", 1)} {
		fake.camera = bad
		if _, err := client.OpenCamera(context.Background(), 7); !errors.Is(err, ErrNoCamera) {
			t.Fatalf("got %v", err)
		}
	}
}
