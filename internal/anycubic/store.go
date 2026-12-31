package anycubic

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
)

func StoreFolder() (string, error) {
	folder, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(folder, "anycubic-status"), nil
}

// Load reads the plain session file that older versions kept.
func Load(path string) (Session, error) {
	content, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return Session{}, nil
	}
	if err != nil {
		return Session{}, err
	}
	var session Session
	if err := json.Unmarshal(content, &session); err != nil {
		return Session{}, errors.New("the saved Anycubic session is damaged: sign in again")
	}
	return session, nil
}
