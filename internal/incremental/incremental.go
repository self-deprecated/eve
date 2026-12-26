// Package incremental lets Xcode reuse derived data from job to job without ever building old code
// (docs/design.md §5.6). Xcode takes a file for unchanged when its path, size and modification time
// are what they were, so each derived data directory gets one source directory beside it, and one
// rule: a path never has the same modification time with other contents. Every job's tree is
// new; just before xcodebuild, a file gets the previous tree's time if it is the same byte for byte,
// and otherwise a time newer than any the derived data has seen.
package incremental

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/self-deprecated/eve/internal/flock"
)

const (
	// CleanAfter and CleanBuilds force a build from clean derived data now and then, whatever
	// the records say.
	CleanAfter  = 24 * time.Hour
	CleanBuilds = 50
	// clockSlack is how far times may run ahead of the clock, a second or two per build when builds
	// follow at once, before it means the clock went back.
	clockSlack = time.Minute

	// WorkExt ends the name of the directory beside a derived data directory.
	WorkExt   = ".work"
	stateFile = "state.json"
	format    = 1
)

// state is what is known about a derived data directory and the tree beside it.
type state struct {
	Format int `json:"format"`
	// Built says xcodebuild ran to its end on the tree in src, and nothing has happened since.
	Built bool `json:"built"`
	// Stamp (Unix seconds) is at least as new as any time given to, or found on, a source file.
	Stamp int64 `json:"stamp"`
	// Good is Stamp as of the last build to be believed, one that succeeded or did not rely on
	// earlier ones: a file changed since then is newer. Failing are the files with errors in it.
	Good    int64    `json:"good"`
	Failing []string `json:"failing"`
	// Unverified says the last build failed and was reported without building again from clean.
	Unverified bool      `json:"unverified"`
	Builds     int       `json:"builds"`  // since CleanAt
	CleanAt    time.Time `json:"cleanAt"` // when the derived data was last emptied
	Database   string    `json:"database"`
	Boot       string    `json:"boot"`
	Salt       string    `json:"salt"`
	Inputs     string    `json:"inputs"`
	Checkout   string    `json:"checkout"` // whose tree was built last
	Temp       string    `json:"temp"`     // the name of xcodebuild's temporary directory: see TempDir
	Shape      string    `json:"shape"`    // tree.shape of the source before it was last built
}

// cleanDue reports whether the derived data must be emptied before the next build, whatever changed.
func (s state) cleanDue(now time.Time) bool {
	return now.Sub(s.CleanAt) >= CleanAfter || s.CleanAt.After(now) || s.Builds >= CleanBuilds
}

// Tree is one job's source directory, and the derived data it is built into.
type Tree struct {
	Src      string // where the job puts its source; absent after Open
	Checkout string // which checkout the source is from, if known; for Look

	work, derived string
	lock          *os.File
	st, opened    state // now, and as Open found it
	known         bool  // the state was there and readable
	begun, ready  bool  // Ready was called, and succeeded
	incremental   bool
	closed        bool
	removed       chan struct{} // closed once the last tree is gone; nil before Ready removes it
}

// Plan says how a build will use its derived data.
type Plan struct {
	Incremental    bool
	Clean          bool   // the derived data was emptied
	Reason         string // why the build is not incremental
	Files, Changed int
}

func (p Plan) String() string {
	switch {
	case p.Incremental:
		return fmt.Sprintf("building incrementally: %d of %d source files are new or changed since the last build here", p.Changed, p.Files)
	case p.Clean:
		return "building from clean derived data: " + p.Reason
	}
	return "building every source file again: " + p.Reason
}

// Open takes the source directory that belongs to derived, for one job, and moves the last job's
// tree aside. The caller fills Src, calls Ready before the first xcodebuild and Built after each
// that ran to its end, and always calls Close.
func Open(ctx context.Context, derived string) (*Tree, error) {
	work := derived + WorkExt
	t := &Tree{Src: filepath.Join(work, "src"), work: work, derived: derived}
	if err := os.MkdirAll(work, 0o700); err != nil {
		return nil, err
	}
	var err error
	if t.lock, err = lockFile(work); err != nil {
		return nil, err
	}
	if err := flock.LockContext(ctx, t.lock); err != nil {
		_ = t.lock.Close()
		return nil, err
	}
	if err := t.open(); err != nil {
		t.unlock()
		return nil, err
	}
	return t, nil
}

func (t *Tree) open() error {
	t.st, t.known = readState(t.work)
	t.opened = t.st
	// From here until Built, a crash leaves a pair nobody may trust.
	t.st.Built = false
	if err := t.save(); err != nil {
		return err
	}
	if err := removeAll(t.temp()); err != nil { // a killed job's
		return err
	}
	if err := removeAll(t.prev()); err != nil {
		return err
	}
	if err := os.Rename(t.Src, t.prev()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func (t *Tree) prev() string { return filepath.Join(t.work, "prev") }

// Ready sets the source files' times and decides how much of the derived data the next build may
// use. inputs is everything else the build depends on that Xcode may not notice changing; nil
// means it could not be determined. Only the first call does anything.
func (t *Tree) Ready(inputs []byte, now time.Time) (Plan, error) {
	if t.ready {
		return Plan{Incremental: t.incremental}, nil
	}
	t.begun = true
	cur, err := scan(t.Src)
	if err != nil {
		return Plan{}, fmt.Errorf("reading the source: %w", err)
	}
	prev, prevErr := scan(t.prev())
	newest := max(t.st.Stamp, prev.newest())
	digest := t.digest(inputs)
	boot := bootID()

	p := Plan{Clean: true}
	switch {
	case !t.known:
		p.Reason = "nothing is known about what is there"
	case prevErr != nil && !errors.Is(prevErr, os.ErrNotExist):
		p.Reason = "the last tree is unreadable"
	case newest > now.Add(clockSlack).Unix():
		p.Reason = "the clock went back"
	case boot == "" || boot != t.st.Boot:
		p.Reason = "the Mac restarted since the last build"
	case inputs == nil || digest != t.st.Inputs:
		p.Reason = "Xcode, the server's settings or a secret changed"
	case t.st.CleanAt.IsZero():
		p.Reason = "the last clean build was cut short"
	case t.st.cleanDue(now):
		p.Reason = "eve does so once a day and every 50 builds"
	case !cur.closed():
		p.Reason = "a symlink leads out of the source, where eve can't tell what changed"
	default:
		p.Clean = false
		switch {
		case !t.opened.Built:
			p.Reason = "the last build here did not run to its end"
		case prevErr != nil:
			p.Reason = "the last tree is gone"
		case t.st.Database == "" || t.st.Database != database(t.derived):
			p.Reason = "something else used the derived data"
		case !cur.sameLinks(prev):
			// A link that now leads to another file of the same size and time would go unnoticed.
			p.Reason = "a symlink changed"
		default:
			p.Incremental = true
		}
	}

	// The clock may have gone back since a build that was killed, but then newest is ahead of it
	// and nothing old is left to confuse with: start again from the clock.
	if p.Clean {
		newest = 0
	}
	stamp := nextStamp(newest, now)
	t.st.Stamp, t.st.Inputs, t.st.Boot, t.st.Checkout = stamp, digest, boot, t.Checkout
	if p.Clean {
		if err := t.empty(now); err != nil { // saves the state too
			return Plan{}, err
		}
	} else if err := t.save(); err != nil {
		return Plan{}, err
	}
	if !p.Incremental {
		prev = tree{}
	}
	changed, err := setTimes(cur, prev, time.Unix(stamp, 0))
	if err != nil {
		// Without the times nothing may be relied on, by this build or the next.
		p = Plan{Clean: true, Reason: "a source file's time could not be set: " + err.Error()}
		if err := t.empty(now); err != nil {
			return Plan{}, err
		}
		t.st.CleanAt = time.Time{}
		if err := t.save(); err != nil {
			return Plan{}, err
		}
	}
	if shape := cur.shape(); !p.Incremental || t.st.Temp == "" || shape != t.st.Shape || !onlyCode(cur, changed, time.Unix(stamp, 0)) {
		t.st.Temp, t.st.Shape = newName(), shape
		if err := t.save(); err != nil {
			return Plan{}, err
		}
	}
	p.Files, p.Changed = cur.files(), changed
	t.ready, t.incremental = true, p.Incremental
	// The build need not wait for this. If it is cut short, the next Open removes the rest.
	t.removed = make(chan struct{})
	go func() {
		defer close(t.removed)
		_ = removeAll(t.prev())
	}()
	return p, nil
}

// TempDir makes and returns the temporary directory for xcodebuild, after Ready; "" if it can't be
// made. It is empty for every job, but keeps its path while only code changes. The path matters:
// Swift packages' manifests are evaluated again, and the build is planned again, whenever TMPDIR
// differs. A manifest may look at other files, which nothing would notice, so whatever else in the
// source changes (shape, onlyCode), and any build that may not rely on earlier ones, gets a path not used before.
func (t *Tree) TempDir() string {
	if t.st.Temp == "" {
		return ""
	}
	dir := filepath.Join(t.temp(), t.st.Temp)
	if os.MkdirAll(dir, 0o700) != nil {
		return ""
	}
	return dir
}

func (t *Tree) temp() string { return filepath.Join(t.work, "tmp") }

func newName() string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// Recheck is what it takes to believe a failed incremental build.
type Recheck int

const (
	Believe   Recheck = iota // report it as it is
	Recompile                // compile every source file again
	Clean                    // build from clean derived data
)

// Recheck decides about a failed incremental build from the files with errors. Errors in files that
// changed since the last build to be believed, or had errors in that one too, are the code's own.
// That is said once in a row, so a failure that keeps coming back is checked. Other errors in the
// source could come from something out of date: compiling all of it again is what every job did
// before builds were incremental. Any other failure may be the derived data's.
func (t *Tree) Recheck(files []string) Recheck {
	src, err := filepath.EvalSymlinks(t.Src)
	if err != nil || len(files) == 0 {
		return Clean
	}
	own := t.st.Good != 0 && !t.st.Unverified
	for _, f := range files {
		fi, err := os.Lstat(f)
		if err != nil || !within(t.Src, f) && !within(src, f) {
			return Clean // generated in the derived data, or a package's
		}
		own = own && (fi.ModTime().Unix() > t.st.Good || slices.Contains(t.st.Failing, f))
	}
	if !own {
		return Recompile
	}
	t.st.Unverified = true
	if t.save() != nil {
		return Recompile
	}
	return Believe
}

// Again prepares one more build of the same tree that does not rely on earlier ones.
func (t *Tree) Again(how Recheck, now time.Time) error {
	t.incremental, t.st.Built, t.st.Temp = false, false, newName()
	if how == Clean {
		return t.empty(now)
	}
	cur, err := scan(t.Src)
	if err != nil {
		return err
	}
	t.st.Stamp = nextStamp(max(t.st.Stamp, cur.newest()), now)
	if err := t.save(); err != nil {
		return err
	}
	_, err = setTimes(cur, tree{}, time.Unix(t.st.Stamp, 0))
	return err
}

// nextStamp is newer than newest and not older than now. Even whole seconds survive any
// filesystem's rounding.
func nextStamp(newest int64, now time.Time) int64 { return (max(newest, now.Unix()) + 2) &^ 1 }

// empty removes everything from the derived data except the Swift packages' checkouts, which
// may need the network and are pinned by revision.
func (t *Tree) empty(now time.Time) error {
	t.st.CleanAt, t.st.Builds, t.st.Good, t.st.Failing, t.st.Unverified = time.Time{}, 0, 0, nil, false
	if err := t.save(); err != nil { // a crash half-way starts over
		return err
	}
	entries, err := os.ReadDir(t.derived)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for _, e := range entries {
		if e.Name() == "SourcePackages" {
			continue
		}
		if err := removeAll(filepath.Join(t.derived, e.Name())); err != nil {
			return err
		}
	}
	t.st.CleanAt = now.Round(0)
	return t.save()
}

// Incremental reports whether the next build relies on earlier ones.
func (t *Tree) Incremental() bool { return t.incremental }

// Built records that xcodebuild ran to its end. failing are the source files it found errors in, if
// it did not succeed.
func (t *Tree) Built(succeeded bool, failing []string, now time.Time) error {
	t.st.Built, t.st.Database = true, database(t.derived)
	t.st.Stamp = max(t.st.Stamp, seconds(now)) // script phases may have written to the tree
	t.st.Builds++
	if succeeded || !t.incremental {
		t.st.Good, t.st.Failing, t.st.Unverified = t.st.Stamp, nil, false
		if !succeeded {
			t.st.Failing = failing
		}
	}
	return t.save()
}

// Close gives the directory up. If the job never got as far as building, the derived data still
// belongs to the last job's tree, which goes back. Closing again does nothing.
func (t *Tree) Close() {
	if t.closed {
		return
	}
	t.closed = true
	defer t.unlock()
	_ = removeAll(t.temp())
	if t.removed != nil {
		<-t.removed // the next job moves its own last tree there
	}
	if t.begun || !t.opened.Built {
		return
	}
	if _, err := os.Lstat(t.prev()); err != nil {
		return
	}
	if removeAll(t.Src) == nil && os.Rename(t.prev(), t.Src) == nil {
		t.st = t.opened
		_ = t.save()
	}
}

func (t *Tree) unlock() {
	_ = flock.Unlock(t.lock)
	_ = t.lock.Close()
}

// Warmth is how much a build may save by using a derived data directory, as far as its records say.
type Warmth struct {
	Level Level
	Last  int64 // when it was last built, in Unix seconds; 0 if never
}

// Level is what a build in a derived data directory would compile.
type Level int

const (
	Cold Level = iota // everything
	Warm              // what differs from another checkout's tree
	Own               // what changed in the same checkout
)

// Look judges a derived data directory no job is using, for a build from checkout. It is a guess:
// Ready decides.
func Look(derived, checkout string, now time.Time) Warmth {
	st, known := readState(derived + WorkExt)
	if !known {
		return Warmth{}
	}
	w := Warmth{Last: st.Stamp}
	if st.Built && st.Boot == bootID() && !st.cleanDue(now) {
		w.Level = Warm
		if checkout != "" && checkout == st.Checkout {
			w.Level = Own
		}
	}
	return w
}

// Better reports whether w promises a faster build than o; of equals, the last built is closest.
func (w Warmth) Better(o Warmth) bool {
	return w.Level > o.Level || w.Level == o.Level && w.Last > o.Last
}

// Discard removes a derived data directory and its tree, and what is known about them, unless a job
// has them. If it is cut short, the records say that nothing there can be used.
func Discard(derived string) (removed bool, err error) {
	work := derived + WorkExt
	l, err := lockFile(work)
	if err != nil {
		return false, err
	}
	defer func() { _ = l.Close() }()
	if flock.Lock(l, false) != nil {
		return false, nil
	}
	defer func() { _ = flock.Unlock(l) }()
	t := Tree{work: work, derived: derived}
	t.st, _ = readState(work)
	t.st.Built, t.st.CleanAt = false, time.Time{}
	if err := t.save(); err != nil {
		return false, err
	}
	for _, p := range []string{derived, filepath.Join(work, "src"), filepath.Join(work, "src.tmp"), t.prev(), t.temp(), filepath.Join(work, stateFile)} {
		if err := removeAll(p); err != nil {
			return false, err
		}
	}
	return true, nil
}

// Remove forgets the source directory that belongs to derived: the next Open starts clean.
func Remove(derived string) error { return removeAll(derived + WorkExt) }

// Prune removes the trees under root (<dataDir>/derived) that no job has used for idle: of apps no
// longer built, or of slots the server no longer has. What is known about the derived data stays.
func Prune(root string, now time.Time, idle time.Duration) (trees int, bytes int64) {
	works, _ := filepath.Glob(filepath.Join(root, "*", "*"+WorkExt))
	for _, work := range works {
		if prune(work, now, idle, &bytes) {
			trees++
		}
	}
	return trees, bytes
}

func prune(work string, now time.Time, idle time.Duration, bytes *int64) bool {
	used := func() bool {
		fi, err := os.Stat(filepath.Join(work, stateFile))
		return err != nil || now.Sub(fi.ModTime()) < idle
	}
	if used() {
		return false
	}
	l, err := lockFile(work)
	if err != nil {
		return false
	}
	defer func() { _ = l.Close() }()
	if flock.Lock(l, false) != nil {
		return false // a job has it
	}
	defer func() { _ = flock.Unlock(l) }()
	if used() {
		return false
	}
	found := false
	for _, name := range []string{"src", "src.tmp", "prev", "tmp"} {
		p := filepath.Join(work, name)
		if t, err := scan(p); err == nil {
			found = true
			for _, e := range t.entries {
				if e.mode.IsRegular() {
					*bytes += e.size
				}
			}
			_ = removeAll(p)
		}
	}
	return found
}

// removeAll is os.RemoveAll for trees with read-only directories in them, as some package managers
// leave: one of those must not block every later job.
func removeAll(path string) error {
	if err := os.RemoveAll(path); err == nil {
		return nil
	}
	_ = filepath.WalkDir(path, func(p string, d fs.DirEntry, _ error) error {
		if d != nil && d.IsDir() {
			_ = os.Chmod(p, 0o700)
		}
		return nil
	})
	return os.RemoveAll(path)
}

func lockFile(work string) (*os.File, error) {
	return os.OpenFile(filepath.Join(work, "lock"), os.O_CREATE|os.O_RDWR, 0o600)
}

func readState(work string) (state, bool) {
	var st state
	b, err := os.ReadFile(filepath.Join(work, stateFile))
	if err == nil && json.Unmarshal(b, &st) == nil && st.Format == format && st.Salt != "" {
		return st, true
	}
	salt := make([]byte, 16)
	_, _ = rand.Read(salt)
	return state{Format: format, Salt: hex.EncodeToString(salt)}, false
}

// save writes the state whole or not at all. It needs no fsync: nothing from before a power cut
// is trusted (bootID).
func (t *Tree) save() error {
	b, err := json.Marshal(t.st)
	if err != nil {
		return err
	}
	path := filepath.Join(t.work, stateFile)
	if err := os.WriteFile(path+".tmp", b, 0o600); err != nil {
		return err
	}
	return os.Rename(path+".tmp", path)
}

// digest is keyed: the inputs hold secrets, and a plain hash of a short one could be guessed.
func (t *Tree) digest(inputs []byte) string {
	m := hmac.New(sha256.New, []byte(t.st.Salt))
	m.Write(inputs)
	return hex.EncodeToString(m.Sum(nil))
}

// database identifies the build database as the last build left it, so that a build by anything
// else (an older eve, a person) shows.
func database(derived string) string {
	fi, err := os.Stat(filepath.Join(derived, "Build", "Intermediates.noindex", "XCBuildData", "build.db"))
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%d %d", fi.Size(), fi.ModTime().UnixNano())
}
