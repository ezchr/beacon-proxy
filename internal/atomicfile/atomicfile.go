// Package atomicfile writes files so that a crash or a power loss leaves the old or the new content,
// never a part of it.
package atomicfile

import (
	"os"
	"path/filepath"
)

// WriteFile replaces path with data, through a synced temporary file next to it.
func WriteFile(path string, data []byte, perm os.FileMode) (err error) {
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = f.Close()
			_ = os.Remove(f.Name())
		}
	}()
	if _, err = f.Write(data); err != nil {
		return err
	}
	_ = f.Chmod(perm) // Windows has no such modes
	if err = f.Sync(); err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}
