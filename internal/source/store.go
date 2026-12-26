package source

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Store holds uploaded source archives on the server, addressed by the SHA-256 of their bytes
// (docs/design.md §4.3: sources/<sha256>.tar.zst).
type Store struct {
	Dir string
}

// ErrBadDigest is returned for a malformed digest or an upload whose content does not match it.
var ErrBadDigest = errors.New("source digest mismatch")

const (
	archiveExt = ".tar.zst"
	tempPrefix = ".upload-"
)

// ValidSHA256 reports whether s is a lowercase hex SHA-256 digest.
func ValidSHA256(s string) bool {
	if len(s) != sha256.Size*2 {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// Path returns where the archive for sha lives.
func (s Store) Path(sha string) string { return filepath.Join(s.Dir, sha+archiveExt) }

// Has reports whether the archive for sha is stored. A hit refreshes its modification time, so
// a source that is still being reused is not pruned.
func (s Store) Has(sha string) bool {
	if !ValidSHA256(sha) {
		return false
	}
	p := s.Path(sha)
	fi, err := os.Stat(p)
	if err != nil || !fi.Mode().IsRegular() {
		return false
	}
	now := time.Now()
	_ = os.Chtimes(p, now, now)
	return true
}

// Put stores the archive read from r under sha. The bytes go to a temporary file first and are
// renamed into place only when their SHA-256 matches, so readers never see a partial archive.
func (s Store) Put(sha string, r io.Reader) error {
	return s.publish(sha, func(w io.Writer) error {
		_, err := io.Copy(w, r)
		return err
	})
}

// rebuildSlots bounds how many archives are rebuilt at once: each takes a core for as long as
// compressing the whole tree does, on a machine that is also running builds.
var rebuildSlots = make(chan struct{}, 2)

// rebuildWait is how long Rebuild waits for a slot; after that a whole upload is the better way.
var rebuildWait = 15 * time.Second // a variable so tests can lower it

// ErrBusy means too many archives are being rebuilt already.
var ErrBusy = errors.New("too many rebuilds at once")

// Rebuild stores under sha the archive that delta (see PackDelta) makes of the stored archive
// base. Like Put it publishes nothing unless the bytes hash to sha, so the result is exactly the
// archive a full upload would have sent. maxBytes caps it, compressed.
func (s Store) Rebuild(ctx context.Context, sha, base string, delta io.Reader, maxBytes int64) error {
	// Received in full before taking a slot, so a slow upload doesn't hold one.
	spool, err := s.temp()
	if err != nil {
		return err
	}
	defer discard(spool)
	if _, err := io.Copy(spool, delta); err != nil {
		return err
	}
	if _, err := spool.Seek(0, io.SeekStart); err != nil {
		return err
	}
	select {
	case rebuildSlots <- struct{}{}:
		defer func() { <-rebuildSlots }()
	case <-time.After(rebuildWait):
		return ErrBusy
	case <-ctx.Done():
		return ctx.Err()
	}
	if s.Has(sha) {
		return nil // rebuilt while this one waited: a client retrying after a lost answer
	}
	old, err := s.Open(base) // once open, pruning it does no harm
	if err != nil {
		return err
	}
	defer func() { _ = old.Close() }()
	return s.publish(sha, func(w io.Writer) error {
		return applyDelta(old, spool, &limitWriter{w: w, left: maxBytes}, Limits{})
	})
}

// publish stores what write produces under sha, if that is its digest.
func (s Store) publish(sha string, write func(io.Writer) error) error {
	if !ValidSHA256(sha) {
		return fmt.Errorf("%w: %q is not a SHA-256 digest", ErrBadDigest, sha)
	}
	tmp, err := s.temp()
	if err != nil {
		return err
	}
	published := false
	defer func() {
		if !published {
			discard(tmp)
		}
	}()
	h := sha256.New()
	if err := write(io.MultiWriter(tmp, h)); err != nil {
		return err
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != sha {
		return fmt.Errorf("%w: content hashes to %s, not %s", ErrBadDigest, got, sha)
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), s.Path(sha)); err != nil {
		return err
	}
	published = true
	return nil
}

// temp creates a private temporary file in the store; Prune removes one a crash left behind.
func (s Store) temp() (*os.File, error) {
	if err := os.MkdirAll(s.Dir, 0o700); err != nil {
		return nil, err
	}
	return os.CreateTemp(s.Dir, tempPrefix+"*") // 0600
}

func discard(f *os.File) {
	_ = f.Close()
	_ = os.Remove(f.Name())
}

// Open opens the stored archive for sha.
func (s Store) Open(sha string) (*os.File, error) {
	if !ValidSHA256(sha) {
		return nil, fmt.Errorf("%w: %q is not a SHA-256 digest", ErrBadDigest, sha)
	}
	return os.Open(s.Path(sha))
}

// Prune removes archives (and abandoned temporary uploads) not used for longer than olderThan,
// and returns how many files it removed.
func (s Store) Prune(olderThan time.Duration) (int, error) {
	entries, err := os.ReadDir(s.Dir)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	cutoff := time.Now().Add(-olderThan)
	removed := 0
	var errs []error
	for _, e := range entries {
		name := e.Name()
		ours := strings.HasPrefix(name, tempPrefix) ||
			(strings.HasSuffix(name, archiveExt) && ValidSHA256(strings.TrimSuffix(name, archiveExt)))
		if !ours || !e.Type().IsRegular() {
			continue
		}
		fi, err := e.Info()
		if err != nil || !fi.ModTime().Before(cutoff) {
			continue
		}
		if err := os.Remove(filepath.Join(s.Dir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
			continue
		}
		removed++
	}
	return removed, errors.Join(errs...)
}
