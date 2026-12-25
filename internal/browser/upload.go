package browser

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
)

// File is something to upload: either the given data or an earlier download.
type File struct {
	Name     string
	Data     []byte
	Download string // id
}

// saveUploads writes the files where Chromium can read them, until the session
// closes: a page may read a chosen file at any time. Each gets a directory of
// its own, since the page sees the file's name.
func (s *Session) saveUploads(files []File) ([]string, error) {
	if len(files) == 0 {
		return nil, errors.New("no files given")
	}
	var paths []string
	for _, f := range files {
		name := safeName(f.Name)
		var src io.ReadCloser
		if f.Download != "" {
			file, d, err := s.OpenDownload(f.Download)
			if err != nil {
				return nil, err
			}
			if src = file; f.Name == "" {
				name = d.Name
			}
		}
		if name == "" {
			return nil, errors.New("the file needs a name")
		}
		path, err := s.saveUpload(name, f.Data, src)
		if err != nil {
			return nil, fmt.Errorf("saving %q: %w", name, err)
		}
		paths = append(paths, path)
	}
	return paths, nil
}

func (s *Session) saveUpload(name string, data []byte, src io.ReadCloser) (string, error) {
	if src != nil {
		defer src.Close()
	}
	s.mu.Lock()
	s.nextUpload++
	dir := filepath.Join(s.uploads, strconv.Itoa(s.nextUpload))
	s.mu.Unlock()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	path := filepath.Join(dir, name)
	if src == nil {
		return path, os.WriteFile(path, data, 0o600)
	}
	dst, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
	if err != nil {
		return "", err
	}
	_, err = io.Copy(dst, src)
	return path, errors.Join(err, dst.Close())
}
