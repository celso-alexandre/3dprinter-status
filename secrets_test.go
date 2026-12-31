package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/celso-alexandre/3dprinter-status/internal/anycubic"
)

func TestSessionMovesIntoTheDatabaseEncrypted(t *testing.T) {
	folder := t.TempDir()
	oldPath := filepath.Join(folder, "session.json")
	if err := os.WriteFile(oldPath, []byte(`{"access_token":"old-access","token":"old-token","computer_id":"c"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	list := newTestList(t, folder)
	store, session, err := openSession(list.db, list.secret, oldPath)
	if err != nil || session.Token != "old-token" {
		t.Fatalf("got %+v, %v", session, err)
	}
	if _, err := os.Stat(oldPath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the plain file is still there: %v", err)
	}
	want := anycubic.Session{AccessToken: "new-access", Token: "new-token", ComputerID: "c"}
	if err := store.save(want); err != nil {
		t.Fatal(err)
	}
	if _, got, err := openSession(list.db, list.secret, oldPath); err != nil || got != want {
		t.Fatalf("got %+v, %v", got, err)
	}
	files, _ := filepath.Glob(filepath.Join(folder, "*"))
	if len(files) < 2 {
		t.Fatalf("got %v", files)
	}
	for _, file := range files {
		content, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, plain := range []string{"old-access", "old-token", "new-access", "new-token"} {
			if bytes.Contains(content, []byte(plain)) {
				t.Errorf("%s holds %s in plain text", file, plain)
			}
		}
	}
}

func TestSessionWithAnotherKeyAsksToSignInAgain(t *testing.T) {
	folder := t.TempDir()
	list := newTestList(t, folder)
	store, session, err := openSession(list.db, list.secret, filepath.Join(folder, "none"))
	if err != nil || session != (anycubic.Session{}) {
		t.Fatalf("got %+v, %v", session, err)
	}
	if err := store.save(anycubic.Session{Token: "secret"}); err != nil {
		t.Fatal(err)
	}
	other, err := openKey(filepath.Join(folder, "other"))
	if err != nil {
		t.Fatal(err)
	}
	store, session, err = openSession(list.db, other, filepath.Join(folder, "none"))
	if err == nil || session != (anycubic.Session{}) {
		t.Fatalf("got %+v, %v", session, err)
	}
	want := anycubic.Session{Token: "again"}
	if err := store.save(want); err != nil {
		t.Fatal(err)
	}
	if got, _, err := store.load(); err != nil || got != want {
		t.Fatalf("got %+v, %v", got, err)
	}
}

func TestOpenOrDamagedKeyIsRefused(t *testing.T) {
	path := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(path, make([]byte, 5), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := openKey(path); err == nil {
		t.Error("a short key was accepted")
	}
	if err := os.WriteFile(path, make([]byte, keySize), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := openKey(path); err != nil {
		t.Error(err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := openKey(path); err == nil {
		t.Error("a key open to other users was accepted")
	}
}
