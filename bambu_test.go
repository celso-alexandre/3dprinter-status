package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/celso-alexandre/3dprinter-status/internal/anycubic"
	"github.com/celso-alexandre/3dprinter-status/internal/bambu"
)

func newBambuServer(t *testing.T, folder string) *server {
	t.Helper()
	cameras := newTestList(t, folder)
	list, err := openBambuList(cameras.db, cameras.secret)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, printer := range list.all {
			printer.stop()
		}
	})
	list.check = func(_ context.Context, _, code string) (string, string, error) {
		if code != "s3cret99" {
			return "", "", bambu.ErrCode
		}
		return "0300TEST0000001", "pin", nil
	}
	return &server{source: &fakeSource{}, state: "mine", bambus: list, watchers: []netip.Addr{netip.MustParseAddr("192.0.2.20")}}
}

func TestBambuIsAddedChangedAndRemoved(t *testing.T) {
	folder := t.TempDir()
	service := newBambuServer(t, folder)
	for body, code := range map[string]int{
		`{"name":"","address":"192.168.0.9","code":"s3cret99"}`:         http.StatusBadRequest,
		`{"name":"Mini","address":"8.8.8.8","code":"s3cret99"}`:         http.StatusBadRequest,
		`{"name":"Mini","address":"printer.example","code":"s3cret99"}`: http.StatusBadRequest,
		`{"name":"Mini","address":"192.168.0.9","code":""}`:             http.StatusBadRequest,
		`{"name":"Mini","address":"192.168.0.9","code":"other"}`:        http.StatusBadGateway,
	} {
		if answer := ask(service, "POST", "/api/bambu", body, nil); answer.Code != code {
			t.Errorf("%s: got %d", body, answer.Code)
		}
	}
	if answer := ask(service, "POST", "/api/bambu", `{"name":"Mini","address":"192.168.0.9","code":"s3cret99"}`, nil); answer.Code != http.StatusOK {
		t.Fatalf("got %d %s", answer.Code, answer.Body)
	}
	got := status(t, service)
	if got.SignedIn || got.SignIn == "" || len(got.Printers) != 1 || got.Printers[0].Brand != "bambu" || len(got.Bambus) != 1 {
		t.Fatalf("without Anycubic: %+v", got)
	}
	if id := got.Printers[0].PrinterID; id != got.Bambus[0].ID || id >= 1<<53 {
		t.Fatalf("got ID %d", id)
	}
	for _, name := range []string{"history.db", "history.db-wal"} {
		if content, err := os.ReadFile(filepath.Join(folder, name)); err == nil && bytes.Contains(content, []byte("s3cret99")) {
			t.Errorf("%s has the access code", name)
		}
	}
	if page := ask(service, "GET", "/api/printers", "", nil).Body.String(); strings.Contains(page, "s3cret99") {
		t.Error("the page got the access code")
	}
	change, _ := json.Marshal(bambuView{ID: got.Bambus[0].ID, Name: "Baby", Address: "192.168.0.10"})
	if answer := ask(service, "POST", "/api/bambu", string(change), nil); answer.Code != http.StatusOK {
		t.Fatalf("change: %d %s", answer.Code, answer.Body)
	}
	again := newBambuServer(t, folder)
	if len(again.bambus.all) != 1 || again.bambus.all[0].Name != "Baby" || again.bambus.all[0].Code != "s3cret99" {
		t.Fatalf("after a restart: %+v", again.bambus.all)
	}
	source := &fakeSource{signedIn: true}
	service.source, service.triedAt = source, service.triedAt.Add(-readEvery)
	if got := status(t, service); !got.SignedIn || len(got.Printers) != 2 {
		t.Fatalf("with Anycubic: %+v", got)
	}
	path := "/api/bambu/" + strings.Trim(strings.Split(strings.SplitN(string(change), `"id":`, 2)[1], ",")[0], " ")
	if answer := ask(service, "DELETE", path, "", nil); answer.Code != http.StatusOK || len(service.bambus.views()) != 0 {
		t.Fatalf("remove: %d", answer.Code)
	}
}

func TestOnlyTheRightPlacesUseBambu(t *testing.T) {
	service := newBambuServer(t, t.TempDir())
	evil := func(r *http.Request) { r.Header.Set("Origin", "https://evil.example") }
	allowed := func(r *http.Request) { r.RemoteAddr = "192.0.2.20:5000" }
	for _, test := range []struct {
		method, path string
		isForWatcher bool
	}{{"POST", "/api/bambu", false}, {"DELETE", "/api/bambu/1", false}, {"POST", "/api/bambu/1/watch", true}} {
		if answer := ask(service, test.method, test.path, "{}", evil); answer.Code != http.StatusForbidden {
			t.Errorf("another site, %s %s: got %d", test.method, test.path, answer.Code)
		}
		if answer := askOn(service, true, test.method, test.path, "{}", nil); !strings.Contains(answer.Body.String(), "not found") && answer.Code != http.StatusMethodNotAllowed {
			t.Errorf("network, %s %s: got %d %s", test.method, test.path, answer.Code, answer.Body)
		}
		reached := strings.Contains(askOn(service, true, test.method, test.path, "{}", allowed).Body.String(), "não existe mais")
		if reached != test.isForWatcher {
			t.Errorf("allowed computer, %s %s: reached %v", test.method, test.path, reached)
		}
	}
	if page := askOn(service, true, "GET", "/api/printers", "", allowed).Body.String(); strings.Contains(page, "manage_printers") {
		t.Errorf("got %s", page)
	}
}

func TestFilesOfAnyPrinter(t *testing.T) {
	service := newBambuServer(t, t.TempDir())
	source := &fakeSource{signedIn: true, files: []anycubic.File{{Path: "/a.gcode", Size: 5, Kind: anycubic.Model}, {Path: "/b", Size: 2, Kind: anycubic.Other}}}
	service.source, service.history = source, &history{db: service.bambus.db}
	allowed := func(r *http.Request) { r.RemoteAddr = "192.0.2.20:5000" }
	evil := func(r *http.Request) { allowed(r); r.Header.Set("Origin", "https://evil.example") }
	remove := `{"paths":["/a.gcode"]}`
	for _, test := range []struct{ method, path, body string }{{"POST", "/api/printers/7/files", "{}"}, {"DELETE", "/api/printers/7/files", remove}, {"PUT", "/api/printers/7/memory", `{"gb":8}`}} {
		if answer := askOn(service, true, test.method, test.path, test.body, nil); answer.Code != http.StatusNotFound {
			t.Errorf("network, %s %s: got %d", test.method, test.path, answer.Code)
		}
		if answer := askOn(service, true, test.method, test.path, test.body, evil); answer.Code != http.StatusForbidden {
			t.Errorf("another site, %s %s: got %d", test.method, test.path, answer.Code)
		}
	}
	if len(source.deleted) != 0 {
		t.Fatalf("deleted %v", source.deleted)
	}
	if answer := askOn(service, true, "PUT", "/api/printers/7/memory", `{"gb":-1}`, allowed); answer.Code != http.StatusBadRequest {
		t.Errorf("wrong size: got %d", answer.Code)
	}
	askOn(service, true, "PUT", "/api/printers/7/memory", `{"gb":7.5}`, allowed)
	if got := askOn(service, true, "POST", "/api/printers/7/files", "{}", allowed).Body.String(); !strings.Contains(got, `"used":7`) || !strings.Contains(got, `"memory_gb":7.5`) {
		t.Errorf("got %s", got)
	}
	if answer := askOn(service, true, "DELETE", "/api/printers/7/files", `{"paths":[]}`, allowed); answer.Code != http.StatusBadRequest {
		t.Errorf("nothing chosen: got %d", answer.Code)
	}
	if answer := askOn(service, true, "DELETE", "/api/printers/7/files", remove, allowed); answer.Code != http.StatusOK || len(source.deleted) != 1 {
		t.Errorf("delete: got %d, %v", answer.Code, source.deleted)
	}
	source.err = anycubic.ErrNotFree
	if answer := askOn(service, true, "DELETE", "/api/printers/7/files", remove, allowed); answer.Code != http.StatusConflict {
		t.Errorf("busy: got %d", answer.Code)
	}
}
