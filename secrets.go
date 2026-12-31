package main

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"

	"github.com/celso-alexandre/3dprinter-status/internal/anycubic"
)

const keySize = 32

// openKey reads the key that encrypts the sign-in and the camera addresses, or makes it on the first run.
// It stays out of the database, so a copy of the database alone gives nothing away.
func openKey(path string) (cipher.AEAD, error) {
	key, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		key = make([]byte, keySize)
		rand.Read(key)
		err = writeKey(path, key)
	}
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("other users can read %s: run chmod 600 on it", path)
	}
	if len(key) != keySize {
		return nil, fmt.Errorf("%s is damaged", path)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCMWithRandomNonce(block)
}

func writeKey(path string, key []byte) error {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = file.Write(key)
	if err := errors.Join(err, file.Sync(), file.Close()); err != nil {
		os.Remove(path)
		return err
	}
	return nil
}

const sessionSchema = `
CREATE TABLE IF NOT EXISTS session (
	id      INTEGER PRIMARY KEY CHECK (id = 1),
	content BLOB NOT NULL
);
`

var sessionLabel = []byte("session")

type sessionStore struct {
	db     *sql.DB
	secret cipher.AEAD
}

func (s sessionStore) save(session anycubic.Session) error {
	content, err := json.Marshal(session)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`INSERT INTO session (id, content) VALUES (1, ?) ON CONFLICT (id) DO UPDATE SET content = excluded.content`,
		s.secret.Seal(nil, nil, content, sessionLabel))
	return err
}

func (s sessionStore) load() (session anycubic.Session, isSaved bool, err error) {
	var sealed []byte
	err = s.db.QueryRow(`SELECT content FROM session WHERE id = 1`).Scan(&sealed)
	if errors.Is(err, sql.ErrNoRows) {
		return session, false, nil
	}
	if err != nil {
		return session, false, err
	}
	content, err := s.secret.Open(nil, nil, sealed, sessionLabel)
	if err != nil || json.Unmarshal(content, &session) != nil {
		return anycubic.Session{}, true, errors.New("the saved Anycubic session does not open with this key: sign in again")
	}
	return session, true, nil
}

// openSession also moves in the plain file older versions kept, and removes it once the database gives the same session back.
func openSession(db *sql.DB, secret cipher.AEAD, oldPath string) (sessionStore, anycubic.Session, error) {
	store := sessionStore{db: db, secret: secret}
	if _, err := db.Exec(sessionSchema); err != nil {
		return store, anycubic.Session{}, err
	}
	session, isSaved, err := store.load()
	if isSaved || err != nil {
		return store, session, err
	}
	old, err := anycubic.Load(oldPath)
	if err != nil || old == (anycubic.Session{}) {
		return store, old, err
	}
	if err := store.save(old); err != nil {
		return store, old, err
	}
	if moved, _, err := store.load(); err != nil || moved != old {
		return store, old, errors.Join(errors.New("the Anycubic session was not moved into the database"), err)
	}
	return store, old, os.Remove(oldPath)
}
