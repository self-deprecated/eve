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
	// Free returns the bytes free on dir's disk, if known. Nil: Rebuild doesn't check.
	Free func(dir string) (uint64, bool)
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

// Limits on rebuilding, which shares the machine with builds. Past any of them the client sends
// the whole archive, which costs the server next to nothing.
const (
	rebuildMinFree = 5e9 // bytes free on disk: a small delta makes a whole new archive
	// RebuildMaxTime is for one rebuild; a 47 MB archive takes about one second. Clients wait longer
	// than this for the answer.
	RebuildMaxTime = 60 * time.Second
)

var (
	// rebuildQueue bounds the deltas being received or waiting, each at most MaxDeltaBytes on disk.
	rebuildQueue = make(chan struct{}, 8)
	// rebuildSlot makes rebuilds take turns: each keeps a core busy.
	rebuildSlot = make(chan struct{}, 1)
	// rebuildWait is how long one waits for its turn. A variable so tests can lower it.
	rebuildWait = 5 * time.Second
)

// ErrBusy means the server can't rebuild an archive now; the delta may be fine.
var ErrBusy = errors.New("can't rebuild an archive now")

// Rebuild stores under sha the archive that delta (see PackDelta) makes of the stored archive
// base. Like Put it publishes nothing unless the bytes hash to sha, so the result is exactly the
// archive a full upload would have sent. maxBytes caps it, compressed. It stops when ctx ends.
func (s Store) Rebuild(ctx context.Context, sha, base string, delta io.Reader, maxBytes int64) error {
	select {
	case rebuildQueue <- struct{}{}:
		defer func() { <-rebuildQueue }()
	default:
		return fmt.Errorf("%w: too many at once", ErrBusy)
	}
	if s.Free != nil {
		if free, ok := s.Free(s.Dir); ok && free < rebuildMinFree {
			return fmt.Errorf("%w: only %d MB of disk left", ErrBusy, free>>20)
		}
	}
	// Received in full before its turn, so a slow upload doesn't hold up others.
	spool, err := s.temp()
	if err != nil {
		return err
	}
	defer discard(spool)
	if _, err := io.Copy(&limitWriter{w: spool, left: MaxDeltaBytes}, delta); err != nil {
		return err
	}
	if _, err := spool.Seek(0, io.SeekStart); err != nil {
		return err
	}
	select {
	case rebuildSlot <- struct{}{}:
		defer func() { <-rebuildSlot }()
	case <-time.After(rebuildWait):
		return fmt.Errorf("%w: others are first", ErrBusy)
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
	ctx, cancel := context.WithTimeoutCause(ctx, RebuildMaxTime, fmt.Errorf("%w: it takes too long", ErrBusy))
	defer cancel()
	return s.publish(sha, func(w io.Writer) error {
		return applyDelta(ctxReader{ctx, old}, ctxReader{ctx, spool}, &limitWriter{w: w, left: maxBytes}, Limits{})
	})
}

// ctxReader fails once ctx has ended.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if c.ctx.Err() != nil {
		return 0, context.Cause(c.ctx)
	}
	return c.r.Read(p)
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
