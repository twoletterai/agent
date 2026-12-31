// Package randfile keeps random values in files: the client token and the
// agent's id.
package randfile

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// LoadOrCreate reads the value in a file. If there is no such file it
// makes one with size random bytes, as hex, readable by this user only.
func LoadOrCreate(path string, size int) (value string, created bool, err error) {
	data, err := os.ReadFile(path)
	if err == nil {
		value = strings.TrimSpace(string(data))
		if value == "" {
			return "", false, fmt.Errorf("%s is empty; delete it to get a new value", path)
		}
		return value, false, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return "", false, err
	}

	random := make([]byte, size)
	rand.Read(random)
	value = hex.EncodeToString(random)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", false, err
	}
	return value, true, os.WriteFile(path, []byte(value+"\n"), 0o600)
}
