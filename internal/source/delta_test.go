package source

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// Archives must be the same bytes on every platform, or clients on one never use deltas with a
// server on another. After a compression or Go upgrade that changes them, update both digests.
func TestPackGolden(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs execute bits and symlinks")
	}
	root := t.TempDir()
	r := rand.New(rand.NewPCG(1, 2))
	noise := make([]byte, 300_000)
	for i := range noise {
		noise[i] = byte(r.Uint32())
	}
	var text strings.Builder
	for i := range 40_000 {
		fmt.Fprintf(&text, "let v%d = make(%d)\n", r.IntN(500), i%977)
	}
	writeTree(t, root, map[string]string{
		"a.bin": string(noise), "src/big.swift": text.String(), "src/empty": "", "run.sh*": "#!/bin/sh\n",
		"src/link": "->big.swift", "héllo/" + strings.Repeat("long", 40): "x",
	})
	const want = "a0cfb77423ae11ef487b8bc67ca499eb41f2dfece60e6de86f532850d6899d21"
	if info, _ := packTree(t, root); info.SHA256 != want {
		t.Errorf("archive digest %s, want %s", info.SHA256, want)
	}
	if got := DeltaFormat(); got != "1-dfbe4b5d7579243a" {
		t.Errorf("delta format %s", got)
	}
}

// upload packs root and stores it whole.
func upload(t *testing.T, s Store, root string) PackInfo {
	t.Helper()
	info, data := packTree(t, root)
	if err := s.Put(info.SHA256, bytes.NewReader(data)); err != nil {
		t.Fatal(err)
	}
	return info
}

// snapshot describes every path below root: its type, permissions and content.
func snapshot(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		var b []byte
		if d.Type().IsRegular() {
			b, err = os.ReadFile(p)
		} else if d.Type()&fs.ModeSymlink != 0 {
			var link string
			link, err = os.Readlink(p)
			b = []byte(link)
		}
		rel, _ := filepath.Rel(root, p)
		out[rel] = fi.Mode().String() + " " + digest(b)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func diff(a, b map[string]string) (out []string) {
	for k, v := range a {
		if b[k] != v {
			out = append(out, fmt.Sprintf("%q: %q != %q", k, v, b[k]))
		}
	}
	for k := range b {
		if _, ok := a[k]; !ok {
			out = append(out, fmt.Sprintf("%q: only in the second", k))
		}
	}
	return out
}

// mutate makes one random change below root and returns its kind.
func mutate(t *testing.T, r *rand.Rand, root string) string {
	t.Helper()
	must := func(err error) {
		if err != nil {
			t.Fatal(err)
		}
	}
	var files, dirs []string
	must(filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if d.IsDir() {
			dirs = append(dirs, p)
		} else {
			files = append(files, p)
		}
		return err
	}))
	// Names that sort around '/', differ only by case, or aren't ASCII (é composed and not).
	names := []string{"a", "A", "a-b", "a.swift", "a0", "b", "B", "ü", "日本", "e\u0301", "é", "sp ace", strings.Repeat("n", 120)}
	fresh := func() string { return filepath.Join(dirs[r.IntN(len(dirs))], names[r.IntN(len(names))]) }
	exists := func(p string) bool { _, err := os.Lstat(p); return err == nil }
	content := func() []byte {
		b := make([]byte, []int{0, 1, 511, 512, 513, 5000, 200_000}[r.IntN(7)])
		for i := range b {
			b[i] = "abcdefgh"[r.IntN(8)]
		}
		return b
	}
	perm := []fs.FileMode{0o644, 0o755}[r.IntN(2)]
	kind := r.IntN(9)
	if len(files) == 0 {
		kind = 0
	}
	var f string
	if len(files) > 0 {
		f = files[r.IntN(len(files))]
	}
	switch kind {
	case 0:
		if p := fresh(); !exists(p) {
			must(os.WriteFile(p, content(), perm))
			return "add"
		}
	case 1: // a new symlink, often dangling
		if p := fresh(); !exists(p) {
			must(os.Symlink(names[r.IntN(len(names))]+"-target", p))
			return "symlink"
		}
	case 2:
		must(os.Remove(f))
		return "delete"
	case 3:
		if p := fresh(); !exists(p) {
			must(os.Rename(f, p))
			return "rename"
		}
	case 4:
		if fi, err := os.Lstat(f); err == nil && fi.Mode().IsRegular() {
			must(os.Chmod(f, fi.Mode().Perm()^0o111))
			return "mode"
		}
	case 5: // a file becomes a directory
		must(os.Remove(f))
		must(os.Mkdir(f, 0o755))
		must(os.WriteFile(filepath.Join(f, "inner"), content(), perm))
		return "file to directory"
	case 6: // a directory becomes a file, or a symlink
		if d := dirs[r.IntN(len(dirs))]; d != root {
			must(os.RemoveAll(d))
			if r.IntN(2) == 0 {
				must(os.WriteFile(d, content(), perm))
				return "directory to file"
			}
			must(os.Symlink("elsewhere", d))
			return "directory to symlink"
		}
	case 7: // case-only rename, which a case-insensitive disk also allows
		p := filepath.Join(filepath.Dir(f), strings.ToUpper(filepath.Base(f)))
		if p == f {
			p = filepath.Join(filepath.Dir(f), strings.ToLower(filepath.Base(f)))
		}
		was, _ := os.Lstat(f)
		if now, err := os.Lstat(p); p != f && (err != nil || os.SameFile(was, now)) {
			must(os.Rename(f, p))
			return "case-only rename"
		}
	default: // rewrite as a regular file, whatever it was
		must(os.Remove(f))
		must(os.WriteFile(f, content(), perm))
		return "edit"
	}
	return ""
}

// The property everything rests on: a delta gives the archive, and the tree, a full upload would.
func TestDeltaEqualsFullUpload(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the upload store runs on the build Mac")
	}
	old := rebuildWait
	rebuildWait = 5 * time.Minute // the seeds share one slot
	defer func() { rebuildWait = old }()
	var mu sync.Mutex
	seen := map[string]int{}
	t.Run("seeds", func(t *testing.T) {
		for seed := range uint64(8) {
			t.Run(fmt.Sprint(seed), func(t *testing.T) {
				t.Parallel()
				for kind, n := range deltaWalk(t, seed) {
					mu.Lock()
					seen[kind] += n
					mu.Unlock()
				}
			})
		}
	})
	for _, kind := range []string{"add", "symlink", "delete", "rename", "mode", "file to directory", "directory to file", "directory to symlink", "case-only rename", "edit"} {
		if seen[kind] == 0 {
			t.Errorf("no %s was tried", kind)
		}
	}
}

// deltaWalk changes a tree at random, step by step, sending each step both ways, and returns how
// often each kind of change was made.
func deltaWalk(t *testing.T, seed uint64) map[string]int {
	seen := map[string]int{}
	r := rand.New(rand.NewPCG(seed, 7))
	root := t.TempDir()
	writeTree(t, root, map[string]string{"keep": "k", "dir/x": "x", "dir/sub/y*": "y", "dir-z": "z", "l": "->dir/x"})
	s := Store{Dir: t.TempDir()}
	base := upload(t, s, root)
	for step := range 6 {
		for range 1 + r.IntN(8) {
			seen[mutate(t, r, root)]++
		}
		info, full := packTree(t, root)
		if len(info.Entries) == 0 || info.SHA256 == base.SHA256 {
			continue
		}
		var delta, back bytes.Buffer
		if err := PackDelta(root, base.Entries, info.Entries, &delta, 1<<30); err != nil {
			t.Fatal(err)
		}
		if !s.Has(info.SHA256) { // a change undone gives an earlier tree
			if err := s.Rebuild(t.Context(), info.SHA256, base.SHA256, &delta, 1<<30); err != nil {
				t.Fatalf("seed %d step %d: %v", seed, step, err)
			}
		}
		f, err := s.Open(info.SHA256)
		if err != nil {
			t.Fatal(err)
		}
		_, err = back.ReadFrom(f)
		_ = f.Close()
		if err != nil || !bytes.Equal(back.Bytes(), full) {
			t.Fatalf("seed %d step %d: the rebuilt archive differs (%v)", seed, step, err)
		}
		viaDelta, viaFull := filepath.Join(t.TempDir(), "d"), filepath.Join(t.TempDir(), "f")
		if err := errors.Join(Extract(&back, viaDelta, Limits{}), Extract(bytes.NewReader(full), viaFull, Limits{})); err != nil {
			t.Fatalf("seed %d step %d: %v", seed, step, err)
		}
		if d := diff(snapshot(t, viaFull), snapshot(t, viaDelta)); len(d) > 0 {
			t.Fatalf("seed %d step %d: trees differ:\n%s", seed, step, strings.Join(d, "\n"))
		}
		base = info
	}
	return seen
}

func TestPackDeltaHoldsOnlyChanges(t *testing.T) {
	root := t.TempDir()
	writeTree(t, root, map[string]string{"a": strings.Repeat("a", 5000), "b": "b", "c": "c"})
	base, _ := packTree(t, root)
	writeTree(t, root, map[string]string{"b": "B", "d": "d"})
	if err := os.Remove(filepath.Join(root, "c")); err != nil {
		t.Fatal(err)
	}
	next, _ := packTree(t, root)
	var delta bytes.Buffer
	if err := PackDelta(root, base.Entries, next.Entries, &delta, 1<<20); err != nil {
		t.Fatal(err)
	}
	ar, err := newArchiveReader(&delta, DefaultLimits)
	if err != nil {
		t.Fatal(err)
	}
	defer ar.zr.Close()
	var got []string
	for {
		hdr, err := ar.Next()
		if err != nil {
			break
		}
		got = append(got, hdr.Name+hdr.PAXRecords[removedKey])
	}
	if strings.Join(got, " ") != "b c1 d" {
		t.Errorf("delta holds %q", got)
	}
	if err := PackDelta(root, base.Entries, next.Entries, &bytes.Buffer{}, 50); !errors.Is(err, ErrLimit) {
		t.Errorf("past its size cap: %v", err)
	}
	// Content that no longer matches what Pack hashed must not be sent under that digest.
	writeTree(t, root, map[string]string{"b": "X"})
	if err := PackDelta(root, base.Entries, next.Entries, &bytes.Buffer{}, 1<<20); err == nil {
		t.Error("a file that changed after packing was accepted")
	}
}

// rawArchive writes headers as given; a TypeReg entry's content is Size bytes of 'x'.
func rawArchive(t *testing.T, hdrs ...tar.Header) []byte {
	t.Helper()
	var buf bytes.Buffer
	aw, err := newArchiveWriter(&buf)
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range hdrs {
		if err := aw.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg {
			if _, err := aw.Write(bytes.Repeat([]byte("x"), int(h.Size))); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := aw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestApplyDeltaRefusesHostileInput(t *testing.T) {
	reg := func(name string, size int64) tar.Header {
		return tar.Header{Typeflag: tar.TypeReg, Name: name, Size: size, Mode: 0o644}
	}
	link := func(name, target string) tar.Header {
		return tar.Header{Typeflag: tar.TypeSymlink, Name: name, Linkname: target}
	}
	base := rawArchive(t, reg("a", 1), reg("dir/f", 1), link("l", "a"))
	for name, c := range map[string]struct {
		base, delta []byte
		want        error
	}{
		"traversal":            {base, rawArchive(t, reg("../x", 1)), ErrUnsafePath},
		"absolute":             {base, rawArchive(t, reg("/x", 1)), ErrUnsafePath},
		"not canonical":        {base, rawArchive(t, reg("./x", 1)), ErrUnsafePath},
		"secret":               {base, rawArchive(t, reg("ios/.env.local", 1)), ErrSecret},
		"secret in the base":   {rawArchive(t, reg("k.p8", 1)), rawArchive(t, reg("x", 1)), ErrSecret},
		"escaping symlink":     {base, rawArchive(t, link("x", "../../etc")), ErrUnsafePath},
		"absolute symlink":     {base, rawArchive(t, link("x", "/etc/passwd")), ErrUnsafePath},
		"empty symlink":        {base, rawArchive(t, link("x", "")), ErrUnsafePath},
		"beneath a symlink":    {base, rawArchive(t, reg("l/x", 1)), ErrUnsafePath},
		"escape via the base":  {rawArchive(t, link("dir/up", "..")), rawArchive(t, link("x", "dir/up/../y")), ErrUnsafePath},
		"beneath a file":       {base, rawArchive(t, reg("a-b", 1), reg("a/x", 1)), ErrUnsafePath},
		"directory now a file": {base, rawArchive(t, reg("dir", 1)), ErrUnsafePath},
		"hardlink":             {base, rawArchive(t, tar.Header{Typeflag: tar.TypeLink, Name: "x", Linkname: "a"}), ErrUnsafePath},
		"device":               {base, rawArchive(t, tar.Header{Typeflag: tar.TypeChar, Name: "x"}), ErrUnsafePath},
		"directory entry":      {base, rawArchive(t, tar.Header{Typeflag: tar.TypeDir, Name: "x/"}), ErrUnsafePath},
		"duplicate":            {base, rawArchive(t, reg("x", 1), reg("x", 2)), ErrUnsafePath},
		"out of order":         {base, rawArchive(t, reg("y", 1), reg("x", 1)), ErrUnsafePath},
		"too large a file":     {base, rawArchive(t, reg("x", 3000)), ErrLimit},
		"too large in total":   {base, rawArchive(t, reg("x", 1900), reg("y", 1900), reg("z", 1900)), ErrLimit},
		"too many entries":     {base, rawArchive(t, reg("m", 1), reg("n", 1), reg("o", 1), reg("p", 1)), ErrLimit},
		"too many in the base": {rawArchive(t, reg("1", 1), reg("2", 1), reg("3", 1), reg("4", 1), reg("5", 1), reg("6", 1), reg("7", 1)), rawArchive(t), ErrLimit},
		"long path":            {base, rawArchive(t, reg("x/"+strings.Repeat("y", 1100), 1)), ErrLimit},
		// Replaced entries never reach the output, but unpacking them costs the same.
		"bomb in the delta": {base, rawArchive(t, reg("x", 4<<20)), ErrLimit},
		"bomb in the base":  {rawArchive(t, reg("a", 4<<20)), rawArchive(t, reg("a", 1)), ErrLimit},
	} {
		lim := Limits{MaxBytes: 5000, MaxFileBytes: 2000, MaxEntries: 6}
		if err := applyDelta(bytes.NewReader(c.base), bytes.NewReader(c.delta), &bytes.Buffer{}, lim); !errors.Is(err, c.want) {
			t.Errorf("%s: %v, want %v", name, err, c.want)
		}
	}
}

func TestRebuildLeavesNothingBehindWhenItFails(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the upload store runs on the build Mac")
	}
	root := t.TempDir()
	writeTree(t, root, map[string]string{"a": "1", "b": "2"})
	s := Store{Dir: t.TempDir()}
	base := upload(t, s, root)
	writeTree(t, root, map[string]string{"a": "3"})
	next, _ := packTree(t, root)
	var buf bytes.Buffer
	if err := PackDelta(root, base.Entries, next.Entries, &buf, 1<<20); err != nil {
		t.Fatal(err)
	}
	delta := buf.Bytes()
	other := digest([]byte("other"))
	rebuild := func(ctx context.Context, sha, base string, delta []byte, max int64) error {
		return s.Rebuild(ctx, sha, base, bytes.NewReader(delta), max)
	}
	for name, c := range map[string]struct {
		err  error
		want error
	}{
		"another tree's digest": {rebuild(t.Context(), other, base.SHA256, delta, 1<<20), ErrBadDigest},
		"no such base":          {rebuild(t.Context(), next.SHA256, other, delta, 1<<20), fs.ErrNotExist},
		"base is no digest":     {rebuild(t.Context(), next.SHA256, "../x", delta, 1<<20), ErrBadDigest},
		"cut short":             {rebuild(t.Context(), next.SHA256, base.SHA256, delta[:len(delta)/2], 1<<20), nil},
		"empty":                 {rebuild(t.Context(), next.SHA256, base.SHA256, nil, 1<<20), nil},
		"garbage":               {rebuild(t.Context(), next.SHA256, base.SHA256, []byte("garbage"), 1<<20), nil},
		"result too large":      {rebuild(t.Context(), next.SHA256, base.SHA256, delta, 20), ErrLimit},
	} {
		if c.err == nil || c.want != nil && !errors.Is(c.err, c.want) {
			t.Errorf("%s: %v, want %v", name, c.err, c.want)
		}
	}

	// When it can't take on more it says so at once, and doesn't blame the delta.
	busy := func(name string) {
		t.Helper()
		if err := rebuild(t.Context(), next.SHA256, base.SHA256, delta, 1<<20); !errors.Is(err, ErrBusy) {
			t.Errorf("%s: %v", name, err)
		}
	}
	old := rebuildWait
	rebuildWait = time.Millisecond
	rebuildSlot <- struct{}{}
	busy("another rebuild is running")
	<-rebuildSlot
	rebuildWait = old
	for range cap(rebuildQueue) {
		rebuildQueue <- struct{}{}
	}
	busy("the queue is full")
	for range cap(rebuildQueue) {
		<-rebuildQueue
	}
	s.Free = func(string) (uint64, bool) { return rebuildMinFree - 1, true }
	busy("the disk is nearly full")
	s.Free = func(string) (uint64, bool) { return 0, false } // unknown: no reason to refuse
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	if err := rebuild(gone, next.SHA256, base.SHA256, delta, 1<<20); !errors.Is(err, context.Canceled) {
		t.Errorf("the client left: %v", err)
	}
	if err := s.Rebuild(t.Context(), next.SHA256, base.SHA256, zeros{}, 1<<20); !errors.Is(err, ErrLimit) {
		t.Errorf("an endless delta: %v", err)
	}

	entries, _ := os.ReadDir(s.Dir)
	if len(entries) != 1 || entries[0].Name() != base.SHA256+archiveExt {
		t.Errorf("left behind: %v", entries)
	}
	if err := rebuild(t.Context(), next.SHA256, base.SHA256, delta, 1<<20); err != nil || !s.Has(next.SHA256) {
		t.Errorf("the same delta, unharmed: %v", err)
	}
}

// Each link names the one before it twice, so following the last takes 2^n steps.
func TestSymlinkFanOutIsBounded(t *testing.T) {
	hdrs := []tar.Header{{Typeflag: tar.TypeSymlink, Name: "l00", Linkname: "."}}
	for i := 1; i < 40; i++ {
		prev := fmt.Sprintf("l%02d", i-1)
		hdrs = append(hdrs, tar.Header{Typeflag: tar.TypeSymlink, Name: fmt.Sprintf("l%02d", i), Linkname: prev + "/" + prev})
	}
	done := make(chan error, 1)
	go func() {
		done <- Extract(bytes.NewReader(rawArchive(t, hdrs...)), filepath.Join(t.TempDir(), "x"), Limits{})
	}()
	select {
	case err := <-done:
		if !errors.Is(err, ErrUnsafePath) {
			t.Errorf("got %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("still resolving symlinks")
	}
}

func TestManifest(t *testing.T) {
	root := t.TempDir()
	writeTree(t, root, map[string]string{"a": "1", "run.sh*": "x", "l": "->a"})
	info, _ := packTree(t, root)
	want := Manifest{SHA256: info.SHA256, Entries: info.Entries}
	dir := filepath.Join(t.TempDir(), "uploads")
	path := filepath.Join(dir, "x"+manifestExt)
	if _, err := LoadManifest(path); err == nil {
		t.Error("loaded a missing manifest")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	stale, unrelated := filepath.Join(dir, "old"+manifestExt), filepath.Join(dir, "notes.txt")
	for _, p := range []string{stale, unrelated} {
		if err := os.WriteFile(p, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, time.Unix(0, 0), time.Unix(0, 0)); err != nil {
			t.Fatal(err)
		}
	}
	if err := want.Save(path); err != nil {
		t.Fatal(err)
	}
	got, err := LoadManifest(path)
	if err != nil || fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("read back %v, %v", got, err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 2 {
		t.Errorf("want the manifest and the unrelated file, got %v", entries)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for name, bad := range map[string][]byte{"empty": nil, "cut short": b[:len(b)/2], "garbage": []byte("garbage")} {
		if err := os.WriteFile(path, bad, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadManifest(path); err == nil {
			t.Errorf("loaded a manifest that is %s", name)
		}
	}
}
