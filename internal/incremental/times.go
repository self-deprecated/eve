package incremental

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type entry struct {
	mode  fs.FileMode
	size  int64
	mtime time.Time
	link  string // a symlink's target
	names int    // hard links to the file
}

// tree is a directory's contents by relative path; symlinks are never followed.
type tree struct {
	root    string
	entries map[string]entry
}

// scan reads the directories of one level at a time, all at once.
func scan(root string) (tree, error) {
	t := tree{root: root, entries: map[string]entry{}}
	fi, err := os.Lstat(root)
	if err != nil {
		return t, err
	}
	t.entries["."] = entryOf(fi)
	if !fi.IsDir() {
		return t, nil
	}
	var mu sync.Mutex
	for level := []string{"."}; len(level) > 0; {
		var next []string
		err := each(level, func(dir string) error {
			list, err := os.ReadDir(filepath.Join(root, dir))
			if err != nil {
				return err
			}
			found := make([]entry, len(list))
			for i, d := range list {
				fi, err := d.Info()
				if err != nil {
					return err
				}
				found[i] = entryOf(fi)
				if fi.Mode()&fs.ModeSymlink != 0 {
					if found[i].link, err = os.Readlink(filepath.Join(root, dir, d.Name())); err != nil {
						return err
					}
				}
			}
			mu.Lock()
			defer mu.Unlock()
			for i, d := range list {
				rel := filepath.Join(dir, d.Name())
				t.entries[rel] = found[i]
				if found[i].mode.IsDir() {
					next = append(next, rel)
				}
			}
			return nil
		})
		if err != nil {
			return t, err
		}
		level = next
	}
	return t, nil
}

func entryOf(fi fs.FileInfo) entry {
	return entry{mode: fi.Mode(), size: fi.Size(), mtime: fi.ModTime(), names: hardLinks(fi)}
}

// each calls f for every path, several at once, and returns one of the errors. There are more
// workers than CPUs because they mostly wait for the disk.
func each(paths []string, f func(string) error) error {
	var (
		wg    sync.WaitGroup
		next  atomic.Int64
		first = make(chan error, 1)
	)
	for range min(workers(), len(paths)) {
		wg.Go(func() {
			for i := next.Add(1) - 1; i < int64(len(paths)); i = next.Add(1) - 1 {
				if err := f(paths[i]); err != nil {
					select {
					case first <- err:
					default:
					}
				}
			}
		})
	}
	wg.Wait()
	select {
	case err := <-first:
		return err
	default:
		return nil
	}
}

func workers() int { return max(4*runtime.GOMAXPROCS(0), 8) }

// paths lists the entries that are of a kind, neighbours together, as they are on the disk.
func (t tree) paths(is func(fs.FileMode) bool) []string {
	var l []string
	for rel, e := range t.entries {
		if is(e.mode) {
			l = append(l, rel)
		}
	}
	slices.Sort(l)
	return l
}

// seconds is t in Unix seconds, rounded up.
func seconds(t time.Time) int64 {
	if t.Nanosecond() > 0 {
		return t.Unix() + 1
	}
	return t.Unix()
}

// newest is the newest time in t, in Unix seconds rounded up. Links' own times don't count.
func (t tree) newest() int64 {
	var n int64
	for _, e := range t.entries {
		if e.mode&fs.ModeSymlink == 0 {
			n = max(n, seconds(e.mtime))
		}
	}
	return n
}

func (t tree) files() int {
	n := 0
	for _, e := range t.entries {
		if e.mode.IsRegular() {
			n++
		}
	}
	return n
}

// closed reports whether every symlink leads to a path inside t. Each link counts by itself, so
// a chain of them stays inside too; one that can't be judged by its text counts as leading out.
func (t tree) closed() bool {
	for rel, e := range t.entries {
		if e.mode&fs.ModeSymlink == 0 {
			continue
		}
		target := e.link
		if filepath.IsAbs(target) {
			var err error
			if target, err = filepath.Rel(t.root, target); err != nil || target == ".." || strings.HasPrefix(target, "../") {
				return false
			}
			rel = "." // relative to the root now
		} else {
			rel = filepath.Dir(rel)
		}
		// "a/../b" means something else when a is itself a link.
		down := false
		for part := range strings.SplitSeq(filepath.ToSlash(e.link), "/") {
			if part == ".." && down {
				return false
			}
			down = down || part != ".." && part != "." && part != ""
		}
		if !filepath.IsLocal(filepath.Join(rel, target)) {
			return false
		}
	}
	return true
}

// sameLinks reports whether t and o have the same symlinks.
func (t tree) sameLinks(o tree) bool {
	links := func(t tree) map[string]string {
		m := map[string]string{}
		for rel, e := range t.entries {
			if e.mode&fs.ModeSymlink != 0 {
				m[rel] = e.link
			}
		}
		return m
	}
	a, b := links(t), links(o)
	if len(a) != len(b) {
		return false
	}
	for rel, target := range a {
		if other, ok := b[rel]; !ok || other != target {
			return false
		}
	}
	return true
}

// setTimes gives every file of cur that is the same in prev the time it has there, and every other
// one stamp. Directories always get stamp: writing to a file in one leaves its time alone, so that
// says nothing about what is in it. It returns how many files got stamp.
func setTimes(cur, prev tree, stamp time.Time) (changed int, err error) {
	var different atomic.Int64
	err = each(cur.paths(fs.FileMode.IsRegular), func(rel string) error {
		e := cur.entries[rel]
		path := filepath.Join(cur.root, rel)
		at := stamp
		if old, ok := prev.entries[rel]; ok && old.mode == e.mode && old.size == e.size &&
			sameBytes(path, filepath.Join(prev.root, rel), e, old) {
			at = old.mtime
		} else {
			different.Add(1)
		}
		if e.names > 1 {
			// The file's other names (pnpm's store, another slot's tree) share its time.
			if err := ownCopy(path, e.mode); err != nil {
				return err
			}
		}
		return os.Chtimes(path, at, at)
	})
	if err == nil { // after ownCopy, which changes them
		err = each(cur.paths(fs.FileMode.IsDir), func(rel string) error {
			return os.Chtimes(filepath.Join(cur.root, rel), stamp, stamp)
		})
	}
	return int(different.Load()), err
}

// shape stands for the paths and modes in t. Those the last build started from tell whether files were
// added or removed since; its tree doesn't, because xcodebuild and script phases add to it.
func (t tree) shape() string {
	h := sha256.New()
	for _, rel := range slices.Sorted(maps.Keys(t.entries)) {
		if !generated(rel) {
			_, _ = fmt.Fprintf(h, "%q %v\n", rel, t.entries[rel].mode)
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

// onlyCode reports whether the changed files, which setTimes gave stamp, are all Swift code or
// generated. If the shape is the same too, no package manifest can come to another result.
func onlyCode(cur tree, changed int, stamp time.Time) bool {
	if changed == 0 {
		return true
	}
	harmless := 0
	for rel, e := range cur.entries {
		name := filepath.Base(rel)
		code := filepath.Ext(name) == ".swift" && !strings.HasPrefix(name, "Package")
		if !e.mode.IsRegular() || !code && !generated(rel) {
			continue
		}
		if fi, err := os.Lstat(filepath.Join(cur.root, rel)); err == nil && fi.ModTime().Equal(stamp) {
			harmless++
		}
	}
	return harmless == changed
}

// generated reports whether rel is git's index, which looking at a checkout rewrites, or an Xcode
// project or workspace, or in one. No manifest depends on those.
func generated(rel string) bool {
	if filepath.Base(rel) == "index" && filepath.Base(filepath.Dir(rel)) == ".git" {
		return true
	}
	for part := range strings.SplitSeq(filepath.ToSlash(rel), "/") {
		if ext := filepath.Ext(part); ext == ".xcodeproj" || ext == ".xcworkspace" {
			return true
		}
	}
	return false
}

// buffers are for sameBytes: most files are far smaller than one.
var buffers = sync.Pool{New: func() any { return new([2][64 << 10]byte) }}

// sameBytes reports whether two files of the same size, listed as a and b, have the same
// contents and did not change while they were read. Whatever goes wrong means no.
func sameBytes(pathA, pathB string, a, b entry) bool {
	fa, err := os.Open(pathA)
	if err != nil {
		return false
	}
	defer func() { _ = fa.Close() }()
	fb, err := os.Open(pathB)
	if err != nil {
		return false
	}
	defer func() { _ = fb.Close() }()
	buf := buffers.Get().(*[2][64 << 10]byte)
	defer buffers.Put(buf)
	for left := a.size; left > 0; {
		n := min(left, int64(len(buf[0])))
		bufA, bufB := buf[0][:n], buf[1][:n]
		if _, err := io.ReadFull(fa, bufA); err != nil {
			return false
		}
		if _, err := io.ReadFull(fb, bufB); err != nil {
			return false
		}
		if !bytes.Equal(bufA, bufB) {
			return false
		}
		left -= n
	}
	// That was all of both only if neither has another size now.
	return a.size == b.size && unchanged(fa, a) && unchanged(fb, b)
}

func unchanged(f *os.File, e entry) bool {
	fi, err := f.Stat()
	return err == nil && fi.Mode() == e.mode && fi.Size() == e.size && fi.ModTime().Equal(e.mtime)
}

// ownCopy replaces a file by a copy of its own.
func ownCopy(path string, mode fs.FileMode) error {
	in, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.CreateTemp(filepath.Dir(path), ".eve-*")
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if cerr := out.Chmod(mode.Perm()); err == nil {
		err = cerr
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(out.Name(), path)
	}
	if err != nil {
		_ = os.Remove(out.Name())
	}
	return err
}

// within reports whether path is inside dir.
func within(dir, path string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != "." && filepath.IsLocal(rel)
}
