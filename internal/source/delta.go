package source

import (
	"archive/tar"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
)

// removedKey is the PAX record on a delta entry that stands for a path the new tree lacks.
const removedKey = "EVE.removed"

// DeltaFormat names what client and server must have in common for deltas to work: the layout of a
// delta (the number, to be raised when that changes) and the exact bytes archiveWriter produces,
// for which it hashes a sample archive. Builds that compress differently thus never try a delta.
var DeltaFormat = sync.OnceValue(func() string {
	h := sha256.New()
	aw, err := newArchiveWriter(h)
	if err != nil {
		return ""
	}
	// Text with repeats near and far, then noise: every kind of block the compressor writes.
	x := uint32(1)
	next := func() uint32 {
		x ^= x << 13
		x ^= x >> 17
		x ^= x << 5
		return x
	}
	var text, noise []byte
	for i := range 20_000 {
		text = fmt.Appendf(text, "let v%d = make(%d)\n", next()%500, i%977)
	}
	for range 150_000 {
		noise = append(noise, byte(next()))
	}
	for _, f := range []struct {
		rel  string
		data []byte
	}{{"a.swift", text}, {"b.png", noise}, {"c/" + strings.Repeat("é", 80), text[:1000]}} {
		e := Entry{Rel: f.rel, Mode: 0o644, Size: int64(len(f.data))}
		if err := aw.WriteHeader(e.header()); err != nil {
			return ""
		}
		if _, err := aw.Write(f.data); err != nil {
			return ""
		}
	}
	if err := errors.Join(aw.WriteHeader(Entry{Rel: "d", Mode: 0o777, Link: "a.swift"}.header()), aw.Close()); err != nil {
		return ""
	}
	return "1-" + hex.EncodeToString(h.Sum(nil)[:8])
})

// MaxDeltaBytes is the largest delta a server accepts: what many clients can have it hold at once
// stays small.
const MaxDeltaBytes = 64 << 20

// PackDelta writes to w what turns an archive holding base into the one holding next, the tree at
// root as Pack just read it: an archive of the entries that are new or differ, and a marker for
// each path that is gone, sorted by path. Both lists must be sorted, as PackInfo.Entries is. It
// gives up with ErrLimit once the delta exceeds maxBytes.
func PackDelta(root string, base, next []Entry, w io.Writer, maxBytes int64) error {
	aw, err := newArchiveWriter(&limitWriter{w: w, left: maxBytes})
	if err != nil {
		return err
	}
	if err := packDelta(aw.Writer, root, base, next); err != nil {
		_ = aw.zw.Close()
		return err
	}
	return aw.Close()
}

func packDelta(tw *tar.Writer, root string, base, next []Entry) error {
	// remove marks the base entries before rel ("" for all that are left) as gone.
	remove := func(rel string) error {
		for ; len(base) > 0 && (rel == "" || base[0].Rel < rel); base = base[1:] {
			hdr := Entry{Rel: base[0].Rel, Mode: 0o644}.header()
			hdr.PAXRecords = map[string]string{removedKey: "1"}
			if err := tw.WriteHeader(hdr); err != nil {
				return err
			}
		}
		return nil
	}
	for _, e := range next {
		if err := remove(e.Rel); err != nil {
			return err
		}
		if len(base) > 0 && base[0].Rel == e.Rel {
			same := base[0] == e
			base = base[1:]
			if same {
				continue
			}
		}
		if e.Link != "" {
			if err := tw.WriteHeader(e.header()); err != nil {
				return err
			}
			continue
		}
		sum, err := packFile(tw, root, e)
		if err != nil {
			return err
		}
		if sum != e.SHA256 {
			return fmt.Errorf("pack %s: it changed while packing", e.Rel)
		}
	}
	return remove("")
}

// applyDelta merges delta into base and writes the archive Pack makes of the resulting tree. Both
// are hostile: the result passes every check Extract makes, and the caller compares its digest.
// It streams, so memory doesn't grow with the size of the files.
func applyDelta(base, delta io.Reader, w io.Writer, lim Limits) error {
	lim = lim.withDefaults()
	old, err := newEntryStream(base, lim)
	if err != nil {
		return err
	}
	defer old.zr.Close()
	changes, err := newEntryStream(delta, lim)
	if err != nil {
		return err
	}
	defer changes.zr.Close()
	aw, err := newArchiveWriter(w)
	if err != nil {
		return err
	}
	m := merger{x: extractor{lim: lim, links: map[string]string{}}, tw: aw.Writer}
	if err := m.merge(old, changes); err != nil {
		_ = aw.zw.Close()
		return err
	}
	return aw.Close()
}

type merger struct {
	x    extractor // for its checks; it extracts nothing
	tw   *tar.Writer
	open []string // paths written so far that the latest one starts with
}

func (m *merger) merge(old, changes *entryStream) error {
	if err := errors.Join(old.next(), changes.next()); err != nil {
		return err
	}
	for old.hdr != nil || changes.hdr != nil {
		from := changes
		if changes.hdr == nil || old.hdr != nil && old.hdr.Name < changes.hdr.Name {
			from = old
		} else if old.hdr != nil && old.hdr.Name == changes.hdr.Name {
			if err := old.next(); err != nil {
				return err
			}
		}
		// A marker for a path base never had is no different: the digest decides.
		if from == old || from.hdr.PAXRecords[removedKey] == "" {
			if err := m.write(from); err != nil {
				return from.explain(err)
			}
		}
		if err := from.next(); err != nil {
			return err
		}
	}
	_, err := m.x.checkLinks()
	return err
}

func (m *merger) write(s *entryStream) error {
	name, err := m.x.check(s.hdr)
	if err != nil {
		return err
	}
	// Extract finds a file that is also a directory by failing to create one of them. Paths
	// arrive sorted, so those starting with an earlier path follow it directly.
	for len(m.open) > 0 && !strings.HasPrefix(name, m.open[len(m.open)-1]) {
		m.open = m.open[:len(m.open)-1]
	}
	for _, p := range m.open {
		if name[len(p)] == '/' {
			return refuse(ErrUnsafePath, name, "lies beneath "+p+", which is not a directory")
		}
	}
	m.open = append(m.open, name)

	e := Entry{Rel: name, Mode: 0o644, Size: s.hdr.Size}
	switch {
	case s.hdr.Typeflag == tar.TypeSymlink:
		e = Entry{Rel: name, Mode: 0o777, Link: s.hdr.Linkname}
	case s.hdr.Mode&0o111 != 0:
		e.Mode = 0o755
	}
	if err := m.tw.WriteHeader(e.header()); err != nil {
		return err
	}
	if e.Link != "" {
		return nil
	}
	_, err = io.Copy(m.tw, s)
	return err
}

// entryStream steps through an archive that must be laid out as Pack and PackDelta do: files and
// symlinks only, in strictly ascending order.
type entryStream struct {
	*archiveReader
	max   int
	n     int
	names int         // bytes of paths and symlink targets so far
	links int         // bytes of symlink targets so far
	hdr   *tar.Header // the current entry; nil at the end
}

// maxNames caps the paths and symlink targets of one archive, which the checks keep in memory:
// room for 200,000 entries of 300 bytes. maxLinks caps the targets alone, each of which takes
// work to resolve. maxName is macOS's PATH_MAX.
const (
	maxNames = 64 << 20
	maxLinks = 4 << 20
	maxName  = 1024
)

func newEntryStream(r io.Reader, lim Limits) (*entryStream, error) {
	ar, err := newArchiveReader(r, lim)
	return &entryStream{archiveReader: ar, max: lim.MaxEntries}, err
}

func (s *entryStream) next() error {
	prev := s.hdr
	hdr, err := s.Next()
	if errors.Is(err, io.EOF) {
		s.hdr = nil
		return nil
	}
	if err != nil {
		return s.explain(fmt.Errorf("delta: %w", err))
	}
	s.n++
	s.names += len(hdr.Name) + len(hdr.Linkname)
	s.links += len(hdr.Linkname)
	switch {
	case s.n > s.max:
		return refuse(ErrLimit, "", fmt.Sprintf("more than %d entries", s.max))
	case len(hdr.Name) > maxName || len(hdr.Linkname) > maxName || s.names > maxNames || s.links > maxLinks:
		return refuse(ErrLimit, "", "paths too long")
	case hdr.Typeflag != tar.TypeReg && hdr.Typeflag != tar.TypeSymlink:
		return refuse(ErrUnsafePath, hdr.Name, fmt.Sprintf("unsupported entry type %q", hdr.Typeflag))
	case !validRel(hdr.Name):
		return refuse(ErrUnsafePath, hdr.Name, "absolute or non-canonical path")
	case prev != nil && hdr.Name <= prev.Name:
		return refuse(ErrUnsafePath, hdr.Name, "duplicate or out of order")
	}
	s.hdr = hdr
	return nil
}

// limitWriter fails with ErrLimit instead of writing more than left bytes.
type limitWriter struct {
	w    io.Writer
	left int64
}

func (l *limitWriter) Write(p []byte) (int, error) {
	if int64(len(p)) > l.left {
		return 0, ErrLimit
	}
	n, err := l.w.Write(p)
	l.left -= int64(n)
	return n, err
}
