package config

import (
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
)

const GenerationFile = ".rules.generation"

var ErrPending = errors.New("configuration transaction incomplete, restart serve to recover")
var ErrChanged = errors.New("configuration changed during read, retry")

func Generation(dir string) (string, error) {
	path := filepath.Join(dir, GenerationFile)
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Size() != 32 {
		return "", ErrPending
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	id := string(raw)
	if _, err = hex.DecodeString(id); err != nil || len(id) != 32 {
		return "", ErrPending
	}
	return id, nil
}

func CheckGeneration(dir, want string) error {
	current, err := Generation(dir)
	if err != nil {
		return err
	}
	if current != want {
		return ErrChanged
	}
	return nil
}
