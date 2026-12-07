// Package atomicfile writes files so that readers see either the old or the
// new content, never a partly written file.
package atomicfile

import (
	"os"
	"path/filepath"
)

// Write replaces the file at path with data, owner-only (0600): it writes a
// temporary file next to it and renames that over path.
func Write(path string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp*") // created 0600
	if err != nil {
		return err
	}
	tmp := f.Name()
	_, err = f.Write(data)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		_ = os.Remove(tmp)
	}
	return err
}
