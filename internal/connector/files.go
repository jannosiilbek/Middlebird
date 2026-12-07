package connector

import (
	"errors"
	"fmt"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/jannosiilbek/Middlebird/internal/api"
)

// LocalFile is a checked local file that a tool was asked to send.
type LocalFile struct {
	// Path is the cleaned path with symlinks resolved.
	Path     string
	Name     string
	MIMEType string
	Size     int64
}

// CheckLocalFile validates a file the caller wants sent (field names the
// input, e.g. "attachment"): an absolute path to a non-empty regular file of
// at most maxBytes, outside forbiddenDir (Middlebird's own data: sessions, keys).
// Its MIME type comes from the extension, else from the first 512 bytes.
func CheckLocalFile(field, path, forbiddenDir string, maxBytes int64) (LocalFile, error) {
	p := path
	if !filepath.IsAbs(p) {
		return LocalFile{}, api.Invalid("%s.path must be an absolute path, got %q", field, p)
	}
	p = filepath.Clean(p)
	if real, err := filepath.EvalSymlinks(p); err == nil {
		p = real
	}
	if forbiddenDir != "" {
		if forbidden, err := filepath.EvalSymlinks(forbiddenDir); err == nil {
			if rel, err := filepath.Rel(forbidden, p); err == nil && !strings.HasPrefix(rel, "..") {
				return LocalFile{}, api.Invalid("%s.path is inside Middlebird's own data directory, which is never sent", field)
			}
		}
	}
	fi, err := os.Stat(p)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return LocalFile{}, api.NotFound("attachment %q does not exist", path)
	case err != nil:
		return LocalFile{}, fmt.Errorf("attachment %q cannot be read: %w", path, err)
	case !fi.Mode().IsRegular():
		return LocalFile{}, api.Invalid("attachment %q is not a regular file", path)
	case fi.Size() == 0:
		return LocalFile{}, api.Invalid("attachment %q is empty", path)
	case fi.Size() > maxBytes:
		return LocalFile{}, api.Invalid("attachment is %d MB; the limit is %d MB", fi.Size()>>20, maxBytes>>20)
	}
	mt := mime.TypeByExtension(strings.ToLower(filepath.Ext(p)))
	if mt == "" {
		f, err := os.Open(p) // #nosec G304 -- path validated above
		if err != nil {
			return LocalFile{}, err
		}
		head := make([]byte, 512)
		n, _ := f.Read(head)
		_ = f.Close()
		mt = http.DetectContentType(head[:n])
	}
	mt, _, _ = strings.Cut(mt, ";")
	return LocalFile{Path: p, Name: filepath.Base(p), MIMEType: mt, Size: fi.Size()}, nil
}
