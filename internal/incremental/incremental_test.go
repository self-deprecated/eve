//go:build unix

package incremental

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"math/rand"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/self-deprecated/eve/internal/flock"
)

// fakeXcode trusts a path's size and modification time, as Xcode does, and keeps what it read in
// the derived data. What it "builds" is every file's contents and every directory's listing.
type fakeXcode struct{ derived string } // "" remembers nothing: a clean build

type seen struct {
	Size, Mtime int64
	Out         string
}

func (x fakeXcode) db() string {
	return filepath.Join(x.derived, "Build", "Intermediates.noindex", "XCBuildData", "build.db")
}

// build returns what it built, how many files it read, and whether it got to the end: it stops
// after limit files.
func (x fakeXcode) build(t *testing.T, src string, limit int) (out map[string]string, read int, ended bool) {
	t.Helper()
	cache := map[string]seen{}
	if b, err := os.ReadFile(x.db()); err == nil {
		if err := json.Unmarshal(b, &cache); err != nil {
			t.Fatal(err)
		}
	}
	out, ended = map[string]string{}, true
	err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		fi, err := os.Stat(p) // through symlinks
		if errors.Is(err, fs.ErrNotExist) {
			return nil // a dangling link
		}
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		size := fi.Size()
		if fi.IsDir() {
			size = 0
		}
		c, ok := cache[rel]
		if !ok || c.Size != size || c.Mtime != fi.ModTime().UnixNano() {
			if read == limit {
				ended = false
				return filepath.SkipAll
			}
			c = seen{Size: size, Mtime: fi.ModTime().UnixNano(), Out: contents(t, p, fi)}
			if !fi.IsDir() {
				read++
			}
			cache[rel] = c
		}
		out[rel] = c.Out
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if x.derived != "" {
		b, _ := json.Marshal(cache)
		mustWrite(t, x.db(), string(b))
	}
	return out, read, ended
}

func contents(t *testing.T, p string, fi fs.FileInfo) string {
	t.Helper()
	if !fi.IsDir() {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	var out []string // the whole subtree, as Xcode signs a folder it copies
	_ = filepath.WalkDir(p, func(q string, d fs.DirEntry, _ error) error {
		rel, _ := filepath.Rel(p, q)
		s := rel
		if d.Type().IsRegular() {
			b, _ := os.ReadFile(q)
			s += "=" + string(b)
		} else if d.Type()&fs.ModeSymlink != 0 {
			link, _ := os.Readlink(q)
			s += "->" + link
		}
		out = append(out, s)
		return nil
	})
	return strings.Join(out, ";")
}

func mustWrite(t *testing.T, p, s string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
		t.Fatal(err)
	}
}

// put writes files (a value "->x" is a symlink to x) under dir, all with the time at.
func put(t *testing.T, dir string, files map[string]string, at time.Time) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range files {
		p := filepath.Join(dir, name)
		if link, ok := strings.CutPrefix(body, "->"); ok {
			_ = os.MkdirAll(filepath.Dir(p), 0o755)
			if err := os.Symlink(link, p); err != nil {
				t.Fatal(err)
			}
			continue
		}
		mustWrite(t, p, body)
		if err := os.Chtimes(p, at, at); err != nil {
			t.Fatal(err)
		}
	}
}

func open(t *testing.T, derived string) *Tree {
	t.Helper()
	tr, err := Open(context.Background(), derived)
	if err != nil {
		t.Fatal(err)
	}
	return tr
}

// job builds files the way eve does and returns the plan and how many files Xcode read again.
func job(t *testing.T, derived string, files map[string]string, inputs string, now time.Time) (Plan, int) {
	t.Helper()
	tr := open(t, derived)
	defer tr.Close()
	put(t, tr.Src, files, now)
	p, err := tr.Ready([]byte(inputs), now)
	if err != nil {
		t.Fatal(err)
	}
	out, read, _ := fakeXcode{derived}.build(t, tr.Src, -1)
	want, _, _ := fakeXcode{}.build(t, tr.Src, -1)
	if !maps.Equal(out, want) {
		t.Fatalf("built %v, a clean build gives %v", out, want)
	}
	if err := tr.Built(true, nil, now); err != nil {
		t.Fatal(err)
	}
	return p, read
}

var start = time.Now().Truncate(time.Second)

func abc() map[string]string {
	return map[string]string{"App/a.swift": "aaaa", "App/b.swift": "bbbb", "Res/c.txt": "cccc"}
}

func TestOnlyChangedFilesAreReadAgain(t *testing.T) {
	derived := filepath.Join(t.TempDir(), "check")
	mustWrite(t, filepath.Join(derived, "Build", "old"), "from an older eve")
	mustWrite(t, filepath.Join(derived, "SourcePackages", "checkouts"), "kept")
	files := abc()
	p, read := job(t, derived, files, "x", start)
	if !p.Clean || read != 3 {
		t.Fatalf("first build: %+v, read %d", p, read)
	}
	if _, err := os.Stat(filepath.Join(derived, "Build", "old")); err == nil {
		t.Fatal("derived data nothing is known about was kept")
	}
	if _, err := os.Stat(filepath.Join(derived, "SourcePackages", "checkouts")); err != nil {
		t.Fatal("the package checkouts went too")
	}
	if p, read = job(t, derived, files, "x", start); !p.Incremental || p.Changed != 0 || read != 0 {
		t.Fatalf("same tree: %+v, read %d", p, read)
	}
	files["App/a.swift"] = "AAAA" // the same size, and in the same second
	if p, read = job(t, derived, files, "x", start); p.Changed != 1 || p.Files != 3 || read != 1 {
		t.Fatalf("one edit: %+v, read %d", p, read)
	}
	files["App/a.swift"] = "aaaa" // back again: neither older time may return
	if p, read = job(t, derived, files, "x", start); p.Changed != 1 || read != 1 {
		t.Fatalf("switched back: %+v, read %d", p, read)
	}
	delete(files, "App/b.swift")
	files["App/d.swift"] = "bbbb"
	if p, read = job(t, derived, files, "x", start); p.Changed != 1 || read != 1 {
		t.Fatalf("renamed: %+v, read %d", p, read)
	}
	files["App/b.swift"] = "BBBB"
	if p, read = job(t, derived, files, "x", start); p.Changed != 1 || read != 1 {
		t.Fatalf("a deleted file came back with other contents: %+v, read %d", p, read)
	}
}

func TestWhateverIsUnclearIsNotReused(t *testing.T) {
	later := start.Add(time.Minute)
	for name, tt := range map[string]struct {
		between func(t *testing.T, derived string, files map[string]string)
		inputs  string
		at      time.Time
		clean   bool
	}{
		"other inputs": {inputs: "y", at: later, clean: true},
		"a day later":  {inputs: "x", at: start.Add(CleanAfter), clean: true},
		"clock back":   {inputs: "x", at: start.Add(-time.Hour), clean: true},
		"state lost": {inputs: "x", at: later, clean: true, between: func(t *testing.T, derived string, _ map[string]string) {
			_ = os.Remove(filepath.Join(derived+WorkExt, stateFile))
		}},
		"state damaged": {inputs: "x", at: later, clean: true, between: func(t *testing.T, derived string, _ map[string]string) {
			mustWrite(t, filepath.Join(derived+WorkExt, stateFile), `{"format":1,"bui`)
		}},
		"restarted Mac": {inputs: "x", at: later, clean: true, between: func(t *testing.T, derived string, _ map[string]string) {
			st, _ := readState(derived + WorkExt)
			st.Boot = "another"
			if err := (&Tree{work: derived + WorkExt, st: st}).save(); err != nil {
				t.Fatal(err)
			}
		}},
		"link out of the source": {inputs: "x", at: later, clean: true, between: func(t *testing.T, _ string, files map[string]string) {
			files["gen"] = "->" + t.TempDir()
		}},
		"link by way of a link": {inputs: "x", at: later, clean: true, between: func(t *testing.T, _ string, files map[string]string) {
			files["up"], files["gen"] = "->App", "->up/../App/a.swift"
		}},
		"changed link": {inputs: "x", at: later, between: func(t *testing.T, _ string, files map[string]string) {
			files["current"] = "->App/b.swift"
		}},
		"tree gone": {inputs: "x", at: later, between: func(t *testing.T, derived string, _ map[string]string) {
			_ = os.RemoveAll(filepath.Join(derived+WorkExt, "src"))
		}},
		"built by something else": {inputs: "x", at: later, between: func(t *testing.T, derived string, _ map[string]string) {
			fakeXcode{derived}.build(t, t.TempDir(), -1)
			_ = os.Chtimes(fakeXcode{derived}.db(), later, later)
		}},
		"killed": {inputs: "x", at: later, between: func(t *testing.T, derived string, files map[string]string) {
			tr := open(t, derived)
			put(t, tr.Src, files, later)
			if _, err := tr.Ready([]byte("x"), later); err != nil {
				t.Fatal(err)
			}
			tr.Close() // without Built
		}},
	} {
		t.Run(name, func(t *testing.T) {
			derived := filepath.Join(t.TempDir(), "check")
			files := abc()
			files["current"] = "->App/a.swift"
			job(t, derived, files, "x", start)
			if tt.between != nil {
				tt.between(t, derived, files)
			}
			p, _ := job(t, derived, files, tt.inputs, tt.at)
			if p.Incremental || p.Clean != tt.clean || p.Reason == "" || p.Changed != 3 {
				t.Fatalf("%+v, want clean %v and every file changed", p, tt.clean)
			}
			if name == "link out of the source" || name == "link by way of a link" {
				return
			}
			if p, _ := job(t, derived, files, tt.inputs, tt.at); !p.Incremental {
				t.Fatalf("afterwards: %+v", p)
			}
		})
	}
	t.Run("unknown inputs", func(t *testing.T) {
		derived := filepath.Join(t.TempDir(), "check")
		for range 2 {
			tr := open(t, derived)
			put(t, tr.Src, abc(), start)
			if p, err := tr.Ready(nil, start); err != nil || !p.Clean {
				t.Fatalf("%+v %v", p, err)
			}
			_ = tr.Built(true, nil, start)
			tr.Close()
		}
	})
	t.Run("many builds", func(t *testing.T) {
		derived := filepath.Join(t.TempDir(), "check")
		cleans := 0
		for i := range CleanBuilds + 1 {
			if p, _ := job(t, derived, abc(), "x", start.Add(time.Duration(i)*time.Minute)); p.Clean {
				cleans++
			}
		}
		if cleans != 2 {
			t.Fatalf("%d clean builds in %d", cleans, CleanBuilds+1)
		}
	})
}

// Whatever happens between jobs, a build that trusts sizes and times must give what a clean one does.
func TestNeverBuildsOldCode(t *testing.T) {
	names := []string{"a.swift", "b.swift", "Sub/c.swift", "Sub/Deep/d.swift", "Gen/e.swift"}
	bodies := []string{"one1", "two2", "six6", "longer"}
	links := []string{"->a.swift", "->b.swift", "->Sub/c.swift"}
	var reused atomic.Int64
	t.Cleanup(func() {
		if n := reused.Load(); n < 200 {
			t.Errorf("only %d incremental builds: the test tests nothing", n)
		}
	})
	run := func(t *testing.T, seed int64) {
		r := rand.New(rand.NewSource(seed))
		derived := filepath.Join(t.TempDir(), "check")
		now := start
		files := map[string]string{"a.swift": "one1", "b.swift": "two2", "Sub/c.swift": "six6"}
		for step := range 25 {
			for range r.Intn(3) {
				n := names[r.Intn(len(names))]
				if r.Intn(4) == 0 && len(n) > 7 {
					delete(files, n)
				} else {
					files[n] = bodies[r.Intn(len(bodies))]
				}
			}
			if r.Intn(6) == 0 {
				files["link"] = links[r.Intn(len(links))]
			}
			switch r.Intn(8) {
			case 0:
				now = now.Add(-time.Duration(r.Intn(7200)) * time.Second)
			case 1, 2:
				now = now.Add(time.Duration(r.Intn(3000)) * time.Millisecond)
			case 3:
				now = now.Add(time.Duration(r.Intn(7200)) * time.Second)
			}
			tr := open(t, derived)
			// The client's idea of the time: anything, often the same.
			put(t, tr.Src, files, start.Add(time.Duration(r.Intn(2)*r.Intn(100000))*time.Second))
			if r.Intn(8) == 0 {
				tr.Close() // failed while preparing
				continue
			}
			p, err := tr.Ready([]byte("x"), now)
			if err != nil {
				t.Fatal(err)
			}
			if p.Incremental {
				reused.Add(1)
			}
			limit := -1
			if r.Intn(6) == 0 {
				limit = r.Intn(3)
			}
			out, _, ended := fakeXcode{derived}.build(t, tr.Src, limit)
			want, _, _ := fakeXcode{}.build(t, tr.Src, -1)
			if ended && !maps.Equal(out, want) {
				t.Fatalf("seed %d step %d (%s): built %v, a clean build gives %v", seed, step, p, out, want)
			}
			if r.Intn(4) == 0 { // a script phase or a test writes to the source
				put(t, tr.Src, map[string]string{"Gen/e.swift": bodies[r.Intn(len(bodies))]}, now)
			}
			if ended && r.Intn(8) != 0 {
				if err := tr.Built(r.Intn(3) != 0, nil, now); err != nil {
					t.Fatal(err)
				}
			}
			tr.Close()
		}
	}
	for seed := range int64(40) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			run(t, seed)
		})
	}
}

func TestAJobThatNeverBuildsLeavesTheLastPairAlone(t *testing.T) {
	derived := filepath.Join(t.TempDir(), "check")
	job(t, derived, abc(), "x", start)
	tr := open(t, derived)
	if _, err := os.Lstat(tr.Src); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the last tree is still there: %v", err)
	}
	put(t, tr.Src, map[string]string{"App/a.swift": "broken pre step"}, start)
	tr.Close()
	if p, read := job(t, derived, abc(), "x", start); !p.Incremental || read != 0 {
		t.Fatalf("%+v, read %d", p, read)
	}
}

func TestHardLinksAndReadOnlyDirectories(t *testing.T) {
	derived, store := filepath.Join(t.TempDir(), "check"), filepath.Join(t.TempDir(), "pkg.js")
	mustWrite(t, store, "pkg")
	old := start.Add(-time.Hour)
	if err := os.Chtimes(store, old, old); err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		tr := open(t, derived)
		put(t, tr.Src, abc(), start)
		mustWrite(t, filepath.Join(tr.Src, "mod", "x.go"), "x")
		if err := os.Link(store, filepath.Join(tr.Src, "mod", "pkg.js")); err != nil {
			t.Fatal(err)
		}
		p, err := tr.Ready([]byte("x"), start)
		if err != nil || p.Incremental != (i > 0) || i > 0 && p.Changed != 0 {
			t.Fatalf("%d: %+v %v", i, p, err)
		}
		if fi, _ := os.Stat(store); !fi.ModTime().Equal(old) {
			t.Fatal("changed the time of a file outside the source, through a hard link")
		}
		fakeXcode{derived}.build(t, tr.Src, -1)
		_ = tr.Built(true, nil, start)
		_ = os.Chmod(filepath.Join(tr.Src, "mod"), 0o555)
		tr.Close()
	}
	_ = os.Chmod(filepath.Join(derived+WorkExt, "src", "mod"), 0o755)
}

func TestRecheck(t *testing.T) {
	derived := filepath.Join(t.TempDir(), "check")
	files := abc()
	// fail builds files with errors in some of them, as pipeline does.
	fail := func(errorsIn ...string) Recheck {
		t.Helper()
		tr := open(t, derived)
		defer tr.Close()
		put(t, tr.Src, files, start)
		if _, err := tr.Ready([]byte("x"), start); err != nil {
			t.Fatal(err)
		}
		if !tr.Incremental() {
			t.Fatal("not incremental")
		}
		fakeXcode{derived}.build(t, tr.Src, -1)
		var failing []string
		for _, n := range errorsIn {
			failing = append(failing, filepath.Join(tr.Src, n))
		}
		_ = tr.Built(false, failing, start)
		how := tr.Recheck(failing)
		if how == Believe {
			return how
		}
		if err := tr.Again(how, start); err != nil {
			t.Fatal(err)
		}
		if _, read, _ := (fakeXcode{derived}).build(t, tr.Src, -1); read != 3 {
			t.Fatalf("the second build relied on the first: it read %d files", read)
		}
		_ = tr.Built(false, failing, start)
		return how
	}
	job(t, derived, files, "x", start)
	for i, step := range []struct {
		edit   string
		errors []string
		want   Recheck
		pass   bool // a build that succeeds first
	}{
		{"App/a.swift", []string{"App/a.swift"}, Believe, false},
		{"", []string{"App/a.swift"}, Recompile, false},                          // the same failure again
		{"App/b.swift", []string{"App/a.swift", "App/b.swift"}, Believe, false},  // one changed, one failed before
		{"App/a.swift", []string{"App/a.swift", "App/b.swift"}, Recompile, true}, // b built, and did not change
		{"App/a.swift", nil, Clean, true},
		{"App/a.swift", []string{"App/a.swift", "../../elsewhere.swift"}, Clean, true},
	} {
		if step.pass {
			job(t, derived, files, "x", start)
		}
		if step.edit != "" {
			files[step.edit] = fmt.Sprint("err", i)
		}
		if got := fail(step.errors...); got != step.want {
			t.Fatalf("step %d: %v, want %v", i, got, step.want)
		}
	}
}

func TestPruneLeavesTreesInUse(t *testing.T) {
	root := t.TempDir()
	slots := []string{"check", "check-2", "check-3"}
	for _, s := range slots {
		job(t, filepath.Join(root, "app", s), abc(), "x", start)
	}
	long := start.Add(-10 * 24 * time.Hour)
	for _, s := range slots[1:] {
		_ = os.Chtimes(filepath.Join(root, "app", s+WorkExt, stateFile), long, long)
	}
	l, _ := lockFile(filepath.Join(root, "app", "check-3"+WorkExt))
	defer func() { _ = l.Close() }()
	busy := &Tree{lock: l}
	if err := lockNow(l); err != nil {
		t.Fatal(err)
	}
	if n, bytes := Prune(root, start, 7*24*time.Hour); n != 1 || bytes != 12 {
		t.Fatalf("pruned %d trees, %d bytes", n, bytes)
	}
	busy.unlock()
	var left []string
	for _, s := range slots {
		if _, err := os.Stat(filepath.Join(root, "app", s+WorkExt, "src")); err == nil {
			left = append(left, s)
		}
	}
	if !slices.Equal(left, []string{"check", "check-3"}) {
		t.Fatalf("left %v", left)
	}
	if p, _ := job(t, filepath.Join(root, "app", "check-2"), abc(), "x", start); p.Incremental || p.Clean {
		t.Fatalf("after pruning: %+v", p)
	}
}

func TestPlanString(t *testing.T) {
	for want, p := range map[string]Plan{
		"building incrementally: 1 of 3 source files are new or changed since the last build here": {Incremental: true, Files: 3, Changed: 1},
		"building from clean derived data: why":                                                    {Clean: true, Reason: "why"},
		"building every source file again: why":                                                    {Reason: "why"},
	} {
		if got := fmt.Sprint(p); got != want {
			t.Errorf("%q", got)
		}
	}
}

func lockNow(f *os.File) error { return flock.Lock(f, false) }

func TestSameBytes(t *testing.T) {
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	list := func(p string) entry {
		fi, err := os.Lstat(p)
		if err != nil {
			t.Fatal(err)
		}
		return entryOf(fi)
	}
	for _, size := range []int{0, 1, 64<<10 - 1, 64 << 10, 64<<10 + 1, 200_000} {
		body := strings.Repeat("x", size)
		mustWrite(t, a, body)
		mustWrite(t, b, body)
		ea, eb := list(a), list(b)
		if !sameBytes(a, b, ea, eb) {
			t.Errorf("%d equal bytes count as different", size)
		}
		mustWrite(t, b, body+"y")
		if sameBytes(a, b, ea, eb) || sameBytes(b, a, eb, ea) || sameBytes(a, b, ea, list(b)) {
			t.Errorf("a file that grew past %d bytes counts as the same", size)
		}
		for _, at := range []int{0, size / 2, size - 1} {
			if size == 0 {
				break
			}
			other := []byte(body)
			other[at] = 'y'
			mustWrite(t, b, string(other))
			if sameBytes(a, b, ea, list(b)) {
				t.Errorf("a difference in byte %d of %d is missed", at, size)
			}
			mustWrite(t, b, body[:at])
			if sameBytes(a, b, ea, eb) {
				t.Errorf("a file cut from %d to %d bytes counts as the same", size, at)
			}
		}
	}
	if sameBytes(a, filepath.Join(dir, "none"), list(a), list(a)) {
		t.Error("a missing file counts as the same")
	}
}

func TestScanSeesWhatAWalkSees(t *testing.T) {
	root := filepath.Join(t.TempDir(), "src")
	files := map[string]string{"top": "1", "empty/x/link": "->../../d0", "out": "->/etc"}
	for i := range 200 {
		files[fmt.Sprintf("d%d/e%d/f%d", i%7, i%31, i)] = fmt.Sprint(i)
	}
	put(t, root, files, start)
	if err := os.MkdirAll(filepath.Join(root, "bare/dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	want := map[string]entry{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		e := entryOf(fi)
		if e.mode&fs.ModeSymlink != 0 {
			e.link, err = os.Readlink(p)
		}
		rel, _ := filepath.Rel(root, p)
		want[rel] = e
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := scan(root)
	if err != nil || !maps.Equal(got.entries, want) {
		t.Fatalf("scan found %d entries, a walk %d: %v", len(got.entries), len(want), err)
	}
	if _, err := scan(filepath.Join(root, "none")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a missing tree gives %v", err)
	}
	if os.Getuid() != 0 {
		shut := filepath.Join(root, "bare")
		_ = os.Chmod(shut, 0)
		defer func() { _ = os.Chmod(shut, 0o755) }()
		if _, err := scan(root); err == nil {
			t.Error("an unreadable directory is passed over")
		}
	}
}

// The last tree goes while Xcode builds. A crash meanwhile leaves some of it behind.
func TestWhatIsLeftOfAnOlderTreeIsNotUsed(t *testing.T) {
	derived := filepath.Join(t.TempDir(), "check")
	files := abc()
	job(t, derived, files, "x", start)
	job(t, derived, files, "x", start)
	prev := filepath.Join(derived+WorkExt, "prev")
	if _, err := os.Lstat(prev); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the older tree outlived its job: %v", err)
	}
	put(t, prev, map[string]string{"App/a.swift": "AAAA", "App/gone.swift": "gone"}, start)
	files["App/a.swift"] = "AAAA" // what the leftover has, but not the last build
	if p, read := job(t, derived, files, "x", start); !p.Incremental || p.Changed != 1 || read != 1 {
		t.Fatalf("after a crash: %+v, read %d", p, read)
	}
}

func TestLookPrefersWhatSavesMost(t *testing.T) {
	dir := t.TempDir()
	build := func(name, checkout string, now time.Time) string {
		t.Helper()
		derived := filepath.Join(dir, name)
		tr := open(t, derived)
		defer tr.Close()
		tr.Checkout = checkout
		put(t, tr.Src, abc(), now)
		if _, err := tr.Ready([]byte("in"), now); err != nil {
			t.Fatal(err)
		}
		fakeXcode{derived}.build(t, tr.Src, -1)
		if err := tr.Built(true, nil, now); err != nil {
			t.Fatal(err)
		}
		return derived
	}
	own, recent := build("own", "ws/a", start), build("recent", "ws/b", start.Add(time.Hour))
	cut := build("cut", "ws/a", start.Add(2*time.Hour))
	open(t, cut).Close() // opened and closed without building: as it was
	now := start.Add(3 * time.Hour)
	look := func(derived, checkout string) Warmth { return Look(derived, checkout, now) }
	better := func(what string, a, b Warmth) {
		t.Helper()
		if !a.Better(b) || b.Better(a) {
			t.Errorf("%s: %+v is not better than %+v", what, a, b)
		}
	}
	never := look(filepath.Join(dir, "never"), "ws/a")
	better("the same checkout, built last", look(cut, "ws/a"), look(own, "ws/a"))
	better("the same checkout before a later build of another", look(own, "ws/a"), look(recent, "ws/a"))
	better("the last built for a new checkout", look(recent, "ws/c"), look(own, "ws/c"))
	better("the last built for a client that names no checkout", look(recent, ""), look(own, ""))
	better("any build before none", look(own, "ws/c"), never)

	tr := open(t, cut)
	put(t, tr.Src, abc(), now)
	if _, err := tr.Ready([]byte("in"), now); err != nil {
		t.Fatal(err)
	}
	tr.Close() // killed while building: everything compiles again
	better("a finished build before one cut short", look(recent, "ws/a"), look(cut, "ws/a"))

	now = start.Add(CleanAfter) // own is due to be emptied, recent is not
	better("what will not be emptied", look(recent, "ws/a"), look(own, "ws/a"))
}

func TestDiscard(t *testing.T) {
	derived := filepath.Join(t.TempDir(), "check-2")
	job(t, derived, abc(), "in", start)
	mustWrite(t, filepath.Join(derived+WorkExt, "tmp", "x", "left"), "by a killed job")
	tr := open(t, derived)
	if removed, err := Discard(derived); removed || err != nil {
		t.Fatalf("a job has it: %t, %v", removed, err)
	}
	tr.Close()
	if removed, err := Discard(derived); !removed || err != nil {
		t.Fatalf("%t, %v", removed, err)
	}
	for _, p := range []string{derived, filepath.Join(derived+WorkExt, "src"), filepath.Join(derived+WorkExt, "tmp")} {
		if _, err := os.Stat(p); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s is still there", p)
		}
	}
	if w := Look(derived, "", start); w != (Warmth{}) {
		t.Errorf("still known: %+v", w)
	}
	if p, _ := job(t, derived, abc(), "in", start.Add(time.Minute)); !p.Clean {
		t.Errorf("the next build is %v", p)
	}
}

// TestTempDirStaysOnlyWhileCodeChanges: Swift packages' manifests are not evaluated again while the
// path stays, so it may not stay when one could come to another result.
func TestTempDirStaysOnlyWhileCodeChanges(t *testing.T) {
	derived := filepath.Join(t.TempDir(), "check")
	files := map[string]string{"App/a.swift": "aaaa", "App/b.swift": "bbbb", "Kit/Package.swift": "pppp", "Kit/flag.txt": "cccc", "A.xcodeproj/project.pbxproj": "xxxx", ".git/index": "1", ".git/HEAD": "main"}
	now, inputs := start, "in"
	build := func(built bool) string {
		t.Helper()
		now = now.Add(time.Minute)
		tr := open(t, derived)
		defer tr.Close()
		if d := tr.TempDir(); tr.st.Temp == "" && d != "" {
			t.Fatalf("%q before Ready", d)
		}
		put(t, tr.Src, files, now)
		if _, err := tr.Ready([]byte(inputs), now); err != nil {
			t.Fatal(err)
		}
		dir := tr.TempDir()
		if left, err := os.ReadDir(dir); err != nil || len(left) != 0 {
			t.Fatalf("%q has %v, %v", dir, left, err)
		}
		mustWrite(t, filepath.Join(dir, "left"), "x")
		fakeXcode{derived}.build(t, tr.Src, -1)
		// xcodebuild adds this to the project, which the next job generates without it.
		mustWrite(t, filepath.Join(tr.Src, "A.xcodeproj/project.xcworkspace/xcshareddata/swiftpm/Package.resolved"), "{}")
		mustWrite(t, filepath.Join(tr.Src, "Kit/.added/by/xcodebuild"), "x")
		if built {
			if err := tr.Built(true, nil, now); err != nil {
				t.Fatal(err)
			}
		}
		return dir
	}
	last, used := build(true), map[string]bool{}
	for _, c := range []struct {
		name string
		do   func()
		same bool
	}{
		{"nothing", func() {}, true},
		{"code", func() { files["App/a.swift"] = "AAAA" }, true},
		{"code of another size", func() { files["App/a.swift"] = "a"; files["App/b.swift"] = "b" }, true},
		{"the project", func() { files["A.xcodeproj/project.pbxproj"] = "XXXX" }, true},
		{"the project and code", func() { files["A.xcodeproj/project.pbxproj"] = "x"; files["App/a.swift"] = "xx" }, true},
		{"git's index", func() { files[".git/index"] = "2" }, true},
		{"the branch", func() { files[".git/HEAD"] = "other" }, false},
		{"a file named index", func() { files["App/index"] = "x" }, false},
		{"a manifest", func() { files["Kit/Package.swift"] = "PPPP" }, false},
		{"a versioned manifest", func() { files["Kit/Package@swift-6.0.swift"] = "x" }, false},
		{"its contents", func() { files["Kit/Package@swift-6.0.swift"] = "y" }, false},
		{"another file", func() { files["Kit/flag.txt"] = "CCCC" }, false},
		{"another file and code", func() { files["Kit/flag.txt"] = "c"; files["App/a.swift"] = "c" }, false},
		{"a new file", func() { files["Kit/new.swift"] = "x" }, false},
		{"a renamed file", func() { delete(files, "Kit/new.swift"); files["Kit/old.swift"] = "x" }, false},
		{"a file gone", func() { delete(files, "Kit/old.swift") }, false},
		{"nothing again", func() {}, true},
		{"a setting", func() { inputs = "other" }, false},
	} {
		c.do()
		dir := build(true)
		if (dir == last) != c.same {
			t.Errorf("%s: %s after %s", c.name, dir, last)
		}
		if !c.same && used[dir] {
			t.Errorf("%s: %s was used before", c.name, dir)
		}
		last = dir
		used[dir] = true
	}
	if _, err := os.Stat(filepath.Dir(last)); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("left behind after the job: %v", err)
	}
	// The state an eve without temporary directories left has no name for one.
	path := filepath.Join(derived+WorkExt, stateFile)
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var old map[string]any
	if err := json.Unmarshal(b, &old); err != nil || old["temp"] == nil {
		t.Fatalf("%s, %v", b, err)
	}
	delete(old, "temp")
	if b, err = json.Marshal(old); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, path, string(b))
	files["App/a.swift"] = "after the update"
	if first := build(true); build(true) != first {
		t.Error("the directory chosen after an update did not stay")
	}
	cut := build(false) // not known to have ended
	if dir := build(true); dir == cut {
		t.Error("relied on a build that did not end")
	}

	tr := open(t, derived)
	defer tr.Close()
	put(t, tr.Src, files, now)
	if _, err := tr.Ready([]byte(inputs), now); err != nil {
		t.Fatal(err)
	}
	for _, how := range []Recheck{Recompile, Clean} {
		before := tr.TempDir()
		if err := tr.Again(how, now); err != nil {
			t.Fatal(err)
		}
		if tr.TempDir() == before {
			t.Errorf("building again (%d) kept %s", how, before)
		}
	}
	// A directory that can't be made is no reason to fail.
	mustWrite(t, tr.temp()+"x", "")
	blocked := Tree{work: tr.temp() + "x", st: tr.st}
	if d := blocked.TempDir(); d != "" {
		t.Errorf("%q can't exist", d)
	}
}
