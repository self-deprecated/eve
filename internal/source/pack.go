package source

import (
	"archive/tar"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/self-deprecated/eve/internal/api"
)

// PackInfo describes a packed source archive.
type PackInfo struct {
	SHA256 string // of the compressed archive: the content address
	Bytes  int64  // compressed size
	Stats  api.SourceStats
	// Entries are what the archive holds, in its order, hashed from the bytes that went into it.
	Entries []Entry
}

// Entry is one file or symlink as an archive records it.
type Entry struct {
	Rel    string
	Mode   int64 // 0644 or 0755; 0777 for a symlink
	Size   int64
	SHA256 [sha256.Size]byte // of a file's content
	Link   string            // a symlink's target; empty for a file
}

// header is the only form an entry takes in an archive, so that the server can rebuild one byte
// for byte (applyDelta).
func (e Entry) header() *tar.Header {
	hdr := &tar.Header{Typeflag: tar.TypeReg, Name: e.Rel, Size: e.Size, Mode: e.Mode, ModTime: epoch, Format: tar.FormatPAX}
	if e.Link != "" {
		hdr.Typeflag, hdr.Linkname = tar.TypeSymlink, e.Link
	}
	return hdr
}

// archiveWriter writes a zstd-compressed tar. Its settings decide every archive's digest: when
// changing them (or when TestPackGolden fails after an upgrade), bump api.SourceDelta.
type archiveWriter struct {
	*tar.Writer
	zw *zstd.Encoder
}

func newArchiveWriter(w io.Writer) (*archiveWriter, error) {
	zw, err := zstd.NewWriter(w, zstd.WithEncoderConcurrency(1), zstd.WithEncoderLevel(zstd.SpeedDefault))
	if err != nil {
		return nil, err
	}
	return &archiveWriter{tar.NewWriter(zw), zw}, nil
}

// Close finishes the archive.
func (a *archiveWriter) Close() error {
	if err := a.Writer.Close(); err != nil {
		_ = a.zw.Close()
		return err
	}
	return a.zw.Close()
}

// epoch is the modification time of every archive entry, so identical trees pack identically.
var epoch = time.Unix(0, 0).UTC()

// Pack writes files (relative to root) to w as a zstd-compressed PAX tar. The archive is
// deterministic: entries are sorted, directories are implied, and owners, times and modes are
// normalized (0644, or 0755 when any execute bit is set), so identical trees give identical
// SHA-256 digests. Symlinks are kept when their target stays inside root; anything else is an
// error, as is a file that changes type while being packed.
func Pack(root string, files []File, w io.Writer) (PackInfo, error) {
	sorted := append([]File(nil), files...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Rel < sorted[j].Rel })

	h := sha256.New()
	cw := &countWriter{w: io.MultiWriter(w, h)}
	aw, err := newArchiveWriter(cw)
	if err != nil {
		return PackInfo{}, err
	}

	packed := make([]File, 0, len(sorted))
	entries := make([]Entry, 0, len(sorted))
	for i, f := range sorted {
		if i > 0 && sorted[i-1].Rel == f.Rel {
			continue
		}
		e, err := packOne(aw.Writer, root, f.Rel)
		if err != nil {
			_ = aw.zw.Close()
			return PackInfo{}, err
		}
		packed = append(packed, File{Rel: e.Rel, Size: e.Size})
		entries = append(entries, e)
	}
	if err := aw.Close(); err != nil {
		return PackInfo{}, err
	}
	return PackInfo{SHA256: hex.EncodeToString(h.Sum(nil)), Bytes: cw.n, Stats: Stats(packed), Entries: entries}, nil
}

func packOne(tw *tar.Writer, root, rel string) (Entry, error) {
	if !validRel(rel) {
		return Entry{}, fmt.Errorf("pack: invalid path %q", rel)
	}
	f, ok, err := statFile(root, rel)
	if err != nil {
		return Entry{}, err
	}
	if !ok {
		return Entry{}, fmt.Errorf("pack: %s is no longer a regular file or symlink", rel)
	}
	if f.Mode&fs.ModeSymlink != 0 {
		if !linkInside(rel, f.Link) {
			return Entry{}, fmt.Errorf("pack: symlink %s -> %s points outside the source tree", rel, f.Link)
		}
		e := Entry{Rel: rel, Mode: 0o777, Link: f.Link}
		return e, tw.WriteHeader(e.header())
	}
	e := Entry{Rel: rel, Mode: 0o644, Size: f.Size}
	if f.Mode&0o111 != 0 {
		e.Mode = 0o755
	}
	e.SHA256, err = packFile(tw, root, e)
	return e, err
}

// packFile writes e's header and content, and returns the digest of the content it wrote.
func packFile(tw *tar.Writer, root string, e Entry) (sum [sha256.Size]byte, err error) {
	src, err := os.Open(filepath.Join(root, filepath.FromSlash(e.Rel)))
	if err != nil {
		return sum, err
	}
	defer func() { _ = src.Close() }()
	if err := tw.WriteHeader(e.header()); err != nil {
		return sum, err
	}
	h := sha256.New()
	if _, err := io.CopyN(io.MultiWriter(tw, h), src, e.Size); err != nil {
		return sum, fmt.Errorf("pack %s: %w (did it change while packing?)", e.Rel, err)
	}
	h.Sum(sum[:0])
	return sum, nil
}

// validRel reports whether rel is a clean, relative, slash-separated path inside the root.
func validRel(rel string) bool {
	if rel == "" || strings.HasPrefix(rel, "/") || strings.ContainsRune(rel, 0) {
		return false
	}
	for seg := range strings.SplitSeq(rel, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

// linkInside reports whether a symlink at rel with the given target stays inside the root,
// judged lexically: the target must be relative and must not climb above the root.
func linkInside(rel, target string) bool {
	if target == "" || path.IsAbs(target) || filepath.IsAbs(target) {
		return false
	}
	joined := path.Join(path.Dir(rel), target)
	return joined != ".." && !strings.HasPrefix(joined, "../")
}

type countWriter struct {
	w io.Writer
	n int64
}

func (c *countWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}
