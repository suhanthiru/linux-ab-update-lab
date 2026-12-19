// Package atomicfile implements the Linux lab's durable file replacement.
package atomicfile

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// Write publishes data with rename followed by a sync of the parent directory.
func Write(path string, data []byte, mode os.FileMode) error {
	return Replace(path, mode, func(w io.Writer) error {
		_, err := w.Write(data)
		return err
	})
}

// Replace publishes a complete file or leaves the previous file in place if
// writing fails before the rename. A sync failure after rename is ambiguous.
func Replace(path string, mode os.FileMode, fill func(io.Writer) error) error {
	parent := filepath.Dir(path)
	tmp, err := os.CreateTemp(parent, ".new-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	if err := tmp.Chmod(mode); err != nil {
		return err
	}
	if err := fill(tmp); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return err
	}
	return SyncDir(parent)
}

// Rename moves a synced file between directories on the same filesystem and
// makes both directory entries durable.
func Rename(source, dest string) error {
	if err := os.Rename(source, dest); err != nil {
		return err
	}
	return errors.Join(SyncDir(filepath.Dir(dest)), SyncDir(filepath.Dir(source)))
}

func SyncDir(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	defer dir.Close()
	if err := dir.Sync(); err != nil {
		return fmt.Errorf("sync directory %s: %w", path, err)
	}
	return nil
}

func Remove(path string) error {
	if err := os.Remove(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	return SyncDir(filepath.Dir(path))
}
