package incremental

import (
	"bytes"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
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

func scan(root string) (tree, error) {
	t := tree{root: root, entries: map[string]entry{}}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		e := entry{mode: fi.Mode(), size: fi.Size(), mtime: fi.ModTime(), names: hardLinks(fi)}
		if e.mode&fs.ModeSymlink != 0 {
			if e.link, err = os.Readlink(p); err != nil {
				return err
			}
		}
		rel, err := filepath.Rel(root, p)
		t.entries[rel] = e
		return err
	})
	return t, err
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
	var (
		mu    sync.Mutex
		wg    sync.WaitGroup
		files = make(chan string)
	)
	for range max(runtime.GOMAXPROCS(0), 2) {
		wg.Go(func() {
			for rel := range files {
				e := cur.entries[rel]
				path := filepath.Join(cur.root, rel)
				at, same := stamp, false
				if old, ok := prev.entries[rel]; ok && old.mode == e.mode && old.size == e.size &&
					sameBytes(path, filepath.Join(prev.root, rel), e, old) {
					at, same = old.mtime, true
				}
				var ferr error
				if e.names > 1 {
					// The file's other names (pnpm's store, another slot's tree) share its time.
					ferr = ownCopy(path, e.mode)
				}
				if ferr == nil {
					ferr = os.Chtimes(path, at, at)
				}
				mu.Lock()
				if ferr != nil && err == nil {
					err = ferr
				}
				if !same {
					changed++
				}
				mu.Unlock()
			}
		})
	}
	for rel, e := range cur.entries {
		if e.mode.IsRegular() {
			files <- rel
		}
	}
	close(files)
	wg.Wait()
	for rel, e := range cur.entries { // after ownCopy, which changes them
		if e.mode.IsDir() && err == nil {
			err = os.Chtimes(filepath.Join(cur.root, rel), stamp, stamp)
		}
	}
	return changed, err
}

// onlyCode reports whether the changed files, which setTimes gave stamp, are all Swift code or in an
// Xcode project, and no others were added or removed: then no package manifest can come to another
// result than for prev. Projects don't count because generating one leaves out what xcodebuild added
// to the last one (Package.resolved).
func onlyCode(cur, prev tree, changed int, stamp time.Time) bool {
	for rel := range prev.entries {
		if _, ok := cur.entries[rel]; !ok && !inProject(rel) {
			return false
		}
	}
	harmless := 0
	for rel, e := range cur.entries {
		name, project := filepath.Base(rel), inProject(rel)
		if old, ok := prev.entries[rel]; !project && (!ok || old.mode != e.mode) {
			return false
		}
		code := filepath.Ext(name) == ".swift" && !strings.HasPrefix(name, "Package")
		if changed == 0 || !e.mode.IsRegular() || !project && !code {
			continue
		}
		if fi, err := os.Lstat(filepath.Join(cur.root, rel)); err == nil && fi.ModTime().Equal(stamp) {
			harmless++
		}
	}
	return harmless == changed
}

// inProject reports whether rel is an Xcode project or workspace, or in one.
func inProject(rel string) bool {
	for part := range strings.SplitSeq(filepath.ToSlash(rel), "/") {
		if ext := filepath.Ext(part); ext == ".xcodeproj" || ext == ".xcworkspace" {
			return true
		}
	}
	return false
}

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
	bufA, bufB := make([]byte, 64<<10), make([]byte, 64<<10)
	for {
		n, errA := io.ReadFull(fa, bufA)
		m, errB := io.ReadFull(fb, bufB)
		if n != m || !bytes.Equal(bufA[:n], bufB[:m]) {
			return false
		}
		if errA != nil || errB != nil {
			ended := func(err error) bool { return err == io.EOF || err == io.ErrUnexpectedEOF }
			return ended(errA) && ended(errB) && unchanged(fa, a) && unchanged(fb, b)
		}
	}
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
