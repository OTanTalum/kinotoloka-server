package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
)

func writeJSON(path string, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return writeFile(path, data)
}

// writeFile пише в новий файл і лише тоді замінює старий: вимкнення живлення
// не зіпсує історію.
func writeFile(path string, data []byte) error {
	file, err := os.CreateTemp(filepath.Dir(path), "write-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, err = file.Write(data)
	if err == nil {
		err = file.Sync()
	}
	if err = errors.Join(err, file.Close()); err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
}
