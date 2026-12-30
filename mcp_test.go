package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/celso-alexandre/3dprinter-status/internal/anycubic"
)

func askTool(t *testing.T, service *server, body string) (int, string, map[string]any) {
	t.Helper()
	answer := askOn(service, true, "POST", "/mcp", body, func(r *http.Request) { r.Header.Del("Origin") })
	var found map[string]any
	if answer.Body.Len() > 0 {
		if err := json.Unmarshal(answer.Body.Bytes(), &found); err != nil {
			t.Fatalf("%s: %v", answer.Body, err)
		}
	}
	return answer.Code, answer.Body.String(), found
}

func TestToolConversation(t *testing.T) {
	service := &server{source: &fakeSource{signedIn: true}, state: "mine"}
	for asked, want := range map[string]string{"2025-06-18": "2025-06-18", "1999-01-01": protocolVersions[0]} {
		_, _, found := askTool(t, service, `{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"protocolVersion":"`+asked+`"}}`)
		if got := found["result"].(map[string]any)["protocolVersion"]; got != want || found["id"] != 0.0 {
			t.Fatalf("got %v", found)
		}
	}
	if code, body, _ := askTool(t, service, `{"jsonrpc":"2.0","method":"notifications/initialized"}`); code != http.StatusAccepted || body != "" {
		t.Fatalf("got %d %q", code, body)
	}
	if _, body, _ := askTool(t, service, `{"jsonrpc":"2.0","id":"a","method":"tools/list"}`); !strings.Contains(body, toolName) || !strings.Contains(body, `"readOnlyHint":true`) {
		t.Fatalf("got %s", body)
	}
	_, body, found := askTool(t, service, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"printers_status","arguments":{}}}`)
	if found["result"].(map[string]any)["isError"] != false || !strings.Contains(body, "printing") || strings.Contains(body, "device_status") {
		t.Fatalf("got %s", body)
	}
	for _, bad := range []string{`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"print"}}`, `{"jsonrpc":"2.0","id":3,"method":"resources/list"}`} {
		if _, body, found := askTool(t, service, bad); found["error"] == nil {
			t.Errorf("got %s", body)
		}
	}
	for _, bad := range []string{``, `[]`, `rubbish`, `{"id":1}`} {
		if code, _, _ := askTool(t, service, bad); code != http.StatusBadRequest {
			t.Errorf("%q: got %d", bad, code)
		}
	}
}

func TestToolSaysWhenItCannotRead(t *testing.T) {
	ask := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"printers_status"}}`
	if _, body, _ := askTool(t, &server{source: &fakeSource{}, state: "mine"}, ask); !strings.Contains(body, `"isError":true`) || strings.Contains(body, "mine") {
		t.Fatalf("got %s", body)
	}
	service := &server{source: &fakeSource{signedIn: true, err: errors.New("network")}, state: "mine"}
	if _, body, _ := askTool(t, service, ask); !strings.Contains(body, `"isError":true`) {
		t.Fatalf("got %s", body)
	}
}

func TestToolRefusesWebPages(t *testing.T) {
	service := &server{source: &fakeSource{signedIn: true}, state: "mine"}
	body := `{"jsonrpc":"2.0","id":1,"method":"ping"}`
	for name, change := range map[string]func(*http.Request){
		"origin": func(r *http.Request) {},
		"type":   func(r *http.Request) { r.Header.Del("Origin"); r.Header.Set("Content-Type", "text/plain") },
		"host":   func(r *http.Request) { r.Header.Del("Origin"); r.Host = "evil.example" },
	} {
		if answer := askOn(service, true, "POST", "/mcp", body, change); answer.Code != http.StatusForbidden {
			t.Errorf("%s: got %d", name, answer.Code)
		}
	}
	if answer := askOn(service, true, "GET", "/mcp", "", nil); answer.Code != http.StatusMethodNotAllowed {
		t.Errorf("got %d", answer.Code)
	}
}

func TestFinishTime(t *testing.T) {
	now := time.Unix(1790000000, 0)
	found := readingOf(view{SignedIn: true, ReadAt: now.Unix() - 10, Printers: []anycubic.Status{
		{State: anycubic.Printing, MinutesLeft: 90}, {State: anycubic.Paused, MinutesLeft: 90},
	}}, now)
	if want := now.Add(90*time.Minute - 10*time.Second).Format(time.RFC3339); found.Printers[0].FinishesAt != want || found.Printers[1].FinishesAt != "" {
		t.Fatalf("got %+v", found)
	}
}
