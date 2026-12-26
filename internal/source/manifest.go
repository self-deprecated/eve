package source

import (
	"encoding/gob"
	"errors"
	"os"
	"path/filepath"
	"time"
)

// Manifest is what the client remembers of the last archive a server accepted from a checkout, so
// that the next upload can be a delta against it. It is only a hint: if it is missing, corrupt or
// wrong, the rebuilt archive's digest doesn't match and the client sends the whole archive.
type Manifest struct {
	SHA256  string
	Entries []Entry
	// Refused is when a delta from this checkout last failed for a reason that would recur.
	Refused time.Time
}

const (
	manifestExt = ".manifest"
	// manifestKeep is how long the server keeps an unused upload (queue.SourceRetention).
	manifestKeep = 7 * 24 * time.Hour
)

// LoadManifest reads the manifest at path; any problem with it is an error. It is gob rather than
// JSON because a file name need not be valid UTF-8.
func LoadManifest(path string) (m Manifest, err error) {
	f, err := os.Open(path)
	if err != nil {
		return m, err
	}
	defer func() { _ = f.Close() }()
	if err := gob.NewDecoder(f).Decode(&m); err != nil {
		return Manifest{}, err
	}
	if !ValidSHA256(m.SHA256) {
		return Manifest{}, errors.New("manifest names no archive")
	}
	return m, nil
}

// Save replaces the manifest at path atomically, and removes the directory's manifests too old for
// the server to still have the archive (checkouts come and go).
func (m Manifest) Save(path string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "*"+manifestExt) // 0600
	if err != nil {
		return err
	}
	err = gob.NewEncoder(tmp).Encode(m)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), path)
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
		return err
	}
	old, _ := os.ReadDir(dir)
	for _, e := range old {
		if fi, err := e.Info(); err == nil && filepath.Ext(e.Name()) == manifestExt && time.Since(fi.ModTime()) > manifestKeep {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
	return nil
}
