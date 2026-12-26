package cli

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/self-deprecated/eve/internal/trace"

	"github.com/self-deprecated/eve/internal/api"
	"github.com/self-deprecated/eve/internal/client"
	"github.com/self-deprecated/eve/internal/config"
	"github.com/self-deprecated/eve/internal/ledger"
	"github.com/self-deprecated/eve/internal/sizeguard"
	"github.com/self-deprecated/eve/internal/source"
	"github.com/self-deprecated/eve/internal/store"
	"github.com/spf13/cobra"
)

type submitFlags struct {
	app, key, buildNumber, notes, device, path string
	acceptSource, expectSize                   string
	notifyURLs, tests                          []string
	release, wait                              bool
	reuse, noReuse, noSupersede                bool
	phone                                      bool
	follow                                     waitFlags
}

func submitCmd(env *Env) *cobra.Command {
	var f submitFlags
	cmd := &cobra.Command{
		Use:   "submit <testflight|check|device|exec> [-- command for exec]",
		Short: "Send the working tree to the build Mac and start a job; returns at once (or waits with --wait)",
		Long: "Uploads the repository (git-tracked and untracked-but-not-ignored files; never build output or\n" +
			"secrets) after the size guard's source check, then queues the job. With --wait it then follows\n" +
			"the job until it finishes or needs confirmation; the exit code is the outcome.\n\n" +
			"testflight uploads to TestFlight; device installs and launches on the paired iPhone (if the\n" +
			"phone is locked or asleep, it retries for up to 10 minutes until it's unlocked); check builds for the\n" +
			"Simulator (and tests with check.test); exec runs a repo command on the build Mac with $EVE_ARTIFACTS\n" +
			"set (fetch them with `eve artifacts <job>`). `eve apps` lists what the server allows for each\n" +
			"app (exec needs allowExec); submit refuses anything else with exit 64 before uploading.\n\n" +
			"A check runs eve.yml's \"default\" test group, plus any named with --tests. A new check cancels\n" +
			"this checkout's older checks that are still queued (--no-supersede keeps them), and joins a\n" +
			"queued or running check of the same tree from another checkout instead of running it twice.\n" +
			"If another checkout's check of the same tree passed its tests in the last 24 hours, with the\n" +
			"same Xcode, Simulator and server settings, the new one succeeds at once and its result names\n" +
			"that job in \"reused\". Submitting again from the same checkout always runs. check.reuse in\n" +
			"eve.yml, --reuse and --no-reuse decide.\n\n" +
			"Jobs run side by side, a few at a time. Only one job at a time uses the paired iPhone: device,\n" +
			"and exec with --phone or a script eve.yml's exec.phone names. After one ends, the same checkout\n" +
			"keeps the phone for a few minutes, so its next phone job goes before other checkouts'.",
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error { return runSubmit(cmd.Context(), env, f, args) },
	}
	fl := cmd.Flags()
	fl.StringVar(&f.app, "app", "", "app name (default: from eve.yml)")
	fl.StringArrayVar(&f.notifyURLs, "notify-url", nil, "webhook to POST the result to (repeatable; must be allow-listed on the server)")
	fl.StringVar(&f.key, "idempotency-key", "", "retry key: the same key returns the same job")
	fl.StringVar(&f.buildNumber, "build-number", "", "explicit build number (default: allocated by eve)")
	fl.StringVar(&f.notes, "notes", "", "\"What to Test\" text for TestFlight")
	fl.StringVar(&f.device, "device", "", "phone for `device`: name or UDID (default: the server's, else the paired iPhone)")
	fl.BoolVar(&f.release, "release", false, "Release configuration for `device`")
	fl.StringVar(&f.acceptSource, "accept-source-size", "", "upload despite the source check, with a reason")
	fl.StringVar(&f.expectSize, "expect-size-change", "", "pre-approve app bundle growth for this job, with a reason")
	fl.StringVar(&f.path, "path", "", "build this checkout in place on the build Mac instead of uploading (owner token only)")
	fl.BoolVar(&f.wait, "wait", false, "then follow the job like `eve wait`; the exit code is the outcome")
	fl.StringSliceVar(&f.tests, "tests", nil, "check: eve.yml test groups to run besides \"default\" (comma-separated or repeated; all = every group)")
	fl.BoolVar(&f.reuse, "reuse", false, "check: join or reuse another checkout's check of the same tree (overrides check.reuse)")
	fl.BoolVar(&f.noReuse, "no-reuse", false, "check: always run, even if another checkout's check of the same tree is queued, running or passed")
	fl.BoolVar(&f.noSupersede, "no-supersede", false, "check: keep this checkout's older queued checks instead of cancelling them")
	fl.BoolVar(&f.phone, "phone", false, "exec: the command uses the paired iPhone, so it waits for the phone and runs alone on it (eve.yml exec.phone does this for named scripts)")
	f.follow.register(cmd)
	return cmd
}

func runSubmit(ctx context.Context, env *Env, f submitFlags, args []string) error {
	verb := api.Verb(args[0])
	if !verb.Valid() {
		return &ExitError{Code: api.ExitUsage, Err: fmt.Errorf("unknown verb %q: want testflight, check, device or exec", args[0])}
	}
	c, err := env.client()
	if err != nil {
		return err
	}
	req := api.JobRequest{
		Verb: verb, NotifyURLs: f.notifyURLs,
		Options: api.JobOptions{BuildNumber: f.buildNumber, Notes: f.notes, Device: f.device, Release: f.release, ExpectSizeChange: f.expectSize},
	}
	if verb == api.VerbExec {
		req.Options.Command = args[1:]
		if len(req.Options.Command) == 0 {
			return &ExitError{Code: api.ExitUsage, Err: errors.New("exec needs a command: eve submit exec -- scripts/screenshots.sh")}
		}
	}
	req.IdempotencyKey = f.key
	if req.IdempotencyKey == "" {
		req.IdempotencyKey = store.NewKey()
	}
	lg := ledger.Default()

	var root string
	if f.path != "" {
		root, err = filepath.Abs(f.path)
	} else {
		root, err = config.FindRepoRoot(".")
	}
	if err != nil {
		return &ExitError{Code: api.ExitUsage, Err: err}
	}
	repo, err := config.LoadRepo(root)
	if err != nil {
		return &ExitError{Code: api.ExitUsage, Err: err}
	}
	if err := checkOptions(&req, repo, f); err != nil {
		return &ExitError{Code: api.ExitUsage, Err: err}
	}
	req.App = pick(f.app, repo.App)
	server, err := c.CheckServer(ctx)
	if err != nil {
		return &ExitError{Code: api.ExitUnavailable, Err: fmt.Errorf("%w; nothing was uploaded", err)}
	}
	if err := checkVerb(ctx, c, req.App, verb); err != nil {
		return err
	}
	workspace, label, err := client.Workspace(root)
	if err != nil {
		return fmt.Errorf("identifying this checkout: %w", err)
	}
	if f.path != "" {
		req.Source = api.JobSource{Path: root}
	} else {
		last := loadLastUpload(c.BaseURL, workspace, server)
		src, err := upload(ctx, env, c, root, repo, req.App, f.acceptSource, last)
		if err != nil {
			return err
		}
		req.Source = src
	}
	req.Source.Workspace, req.Source.WorkspaceLabel = workspace, label

	// Known before the server answers: if the response is lost, the same key returns the same job.
	_, _ = fmt.Fprintf(env.Err, "eve: submitting %s for %s (idempotency key %s; if this command dies, rerun it with --idempotency-key %s)\n",
		verb, req.App, req.IdempotencyKey, req.IdempotencyKey)
	if err := lg.Intend(ledger.Entry{Server: c.BaseURL, Key: req.IdempotencyKey, App: req.App, Verb: verb, Dir: workDir()}); err != nil {
		_, _ = fmt.Fprintln(env.Err, "eve: could not record the submission locally:", err)
	}
	created, err := c.Submit(ctx, req)
	if err != nil {
		return err
	}
	_ = lg.Resolve(c.BaseURL, req.IdempotencyKey, created.ID)
	if !f.wait {
		if env.JSON {
			return env.printJSON(created)
		}
		verbWord := map[api.Verb]string{api.VerbTestflight: "TestFlight", api.VerbDevice: "device", api.VerbCheck: "check", api.VerbExec: "exec"}[verb]
		state := "queued"
		switch {
		case created.Joined:
			state = "joined another checkout's " + string(created.State) + " check of the same tree:"
		case created.Reused != "":
			state = "succeeded without rerunning tests (reused " + created.Reused + "):"
		case created.Existing:
			state = "already submitted (" + string(created.State) + ")"
		}
		_, _ = fmt.Fprintf(env.Out, "%s %s %s for %s (idempotency key %s)\n", state, created.ID, verbWord, req.App, created.IdempotencyKey)
		printSuperseded(env, created)
		_, _ = fmt.Fprintf(env.Out, "Follow it with: eve wait %s\n", created.ID)
		return nil
	}
	switch {
	case created.Joined:
		_, _ = fmt.Fprintf(env.Err, "eve: joined %s, another checkout's %s check of the same tree; following it\n", created.ID, created.State)
	case created.Reused != "":
		_, _ = fmt.Fprintf(env.Err, "eve: job %s succeeded without rerunning tests: %s already passed on the same tree\n", created.ID, created.Reused)
	default:
		_, _ = fmt.Fprintf(env.Err, "eve: job %s accepted; following it\n", created.ID)
	}
	printSuperseded(env, created)
	return follow(ctx, env, c, created.ID, f.follow)
}

// checkOptions validates and fills in the check-only switches from the flags and eve.yml.
func checkOptions(req *api.JobRequest, repo *config.Repo, f submitFlags) error {
	if req.Verb == api.VerbExec {
		req.Options.Phone = f.phone || repo.Exec.UsesPhone(req.Options.Command)
	} else if f.phone {
		return errors.New("--phone is for exec (device jobs always use the phone)")
	}
	if req.Verb != api.VerbCheck {
		if len(f.tests) > 0 || f.reuse || f.noReuse || f.noSupersede {
			return errors.New("--tests, --reuse, --no-reuse and --no-supersede are for check")
		}
		return nil
	}
	if f.reuse && f.noReuse {
		return errors.New("--reuse and --no-reuse contradict each other")
	}
	if _, err := repo.Check.TestGroupNames(f.tests); err != nil {
		return err
	}
	req.Options.Tests = f.tests
	req.Options.NoReuse = f.noReuse || (!f.reuse && !repo.Check.ReuseOrDefault())
	req.Options.NoSupersede = f.noSupersede
	return nil
}

func printSuperseded(env *Env, created api.JobCreated) {
	if len(created.Superseded) > 0 {
		_, _ = fmt.Fprintf(env.Err, "eve: cancelled this checkout's older queued check(s), now superseded: %s\n", strings.Join(created.Superseded, ", "))
	}
}

// checkVerb refuses, before anything is uploaded, a verb the server cannot run for app. An app
// server.yml doesn't name is judged by the server's entry for every other app, if it has one.
func checkVerb(ctx context.Context, c *client.Client, app string, verb api.Verb) error {
	apps, err := c.Apps(ctx)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(apps, func(a api.App) bool { return a.Name == app })
	if i < 0 {
		i = slices.IndexFunc(apps, func(a api.App) bool { return a.Name == api.OtherApps })
	}
	if i < 0 {
		return &ExitError{Code: api.ExitUsage, Err: fmt.Errorf("app %q is not configured on the server (see eve apps)", app)}
	}
	a := apps[i]
	if slices.Contains(a.Verbs, verb) {
		return nil
	}
	avail := make([]string, len(a.Verbs))
	for i, v := range a.Verbs {
		avail[i] = string(v)
	}
	return &ExitError{Code: api.ExitUsage, Err: fmt.Errorf("%s is not available for %s on this server (available: %s); nothing was uploaded",
		verb, app, strings.Join(avail, ", "))}
}

// upload lists, size-checks, packs and uploads the tree; it returns the job's source.
func upload(ctx context.Context, env *Env, c *client.Client, root string, repo *config.Repo, app, accept string, last *lastUpload) (api.JobSource, error) {
	stepDone := trace.Span("step", "client: list files")
	list, err := source.List(root, repo.Ignore)
	stepDone()
	if err != nil {
		return api.JobSource{}, err
	}
	if len(list.Files) == 0 {
		return api.JobSource{}, &ExitError{Code: api.ExitUsage, Err: errors.New("nothing to upload")}
	}
	in := sizeguard.SourceInput{Files: sourceFiles(list.Files), Excluded: sourceFiles(list.Excluded)}
	in.Stats = sizeguard.SourceStatsOf(in.Files)
	accepted, err := c.SourceStats(ctx, app)
	if err != nil {
		return api.JobSource{}, err
	}
	// The server owns the thresholds; the client uses the defaults merged with nothing, which is
	// what every app runs with unless server.yml overrides them (the server re-checks nothing
	// here: the point is to stop before uploading).
	verdict := sizeguard.CheckSource(in, accepted, config.DefaultSizeGuard().Source)
	if verdict.Tripped && strings.TrimSpace(accept) == "" {
		_, _ = fmt.Fprint(env.Err, verdict.Render())
		_, _ = fmt.Fprintln(env.Err, "Nothing was uploaded.")
		return api.JobSource{}, &ExitError{Code: api.ExitConfirmationRequired}
	}

	tmp, err := os.CreateTemp("", "eve-source-*.tar.zst")
	if err != nil {
		return api.JobSource{}, err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	defer func() { _ = tmp.Close() }()
	stepDone = trace.Span("step", "client: pack")
	info, err := source.Pack(root, list.Files, tmp)
	stepDone()
	if err != nil {
		return api.JobSource{}, err
	}
	have, err := c.HasSource(ctx, info.SHA256)
	if err != nil {
		return api.JobSource{}, err
	}
	up := c.Upload(info.SHA256)
	if !have && !last.sendDelta(ctx, env, up, root, info) {
		if !env.JSON {
			_, _ = fmt.Fprintf(env.Err, "uploading %s (%d files)\n", sizeguard.FormatBytes(info.Bytes), info.Stats.Files)
		}
		if err := up.Whole(ctx, tmp, info.Bytes, func(err error, wait time.Duration) {
			// Also with --json: it can be minutes.
			_, _ = fmt.Fprintf(env.Err, "eve: the upload broke off (%v); trying again in %s, sending all %s again unless the server has it\n",
				cause(err), wait, sizeguard.FormatBytes(info.Bytes))
		}); err != nil {
			return api.JobSource{}, err
		}
	}
	if err := (source.Manifest{SHA256: info.SHA256, Entries: info.Entries, Refused: last.base.Refused}).Save(last.path); err != nil {
		_, _ = fmt.Fprintln(env.Err, "eve: could not record this upload, so the next one will be a full one:", err)
	}
	src := api.JobSource{SHA256: info.SHA256, Stats: info.Stats, AcceptedSize: accept}
	defer trace.Span("step", "client: git info")()
	if commit, branch, dirty, ok := source.GitInfo(root); ok {
		src.Commit, src.Branch, src.Dirty = commit, branch, dirty
	}
	return src, nil
}

// cause is what broke the connection, without the hint about the build Mac and the request's URL.
func cause(err error) error {
	var un *client.ErrUnreachable
	if errors.As(err, &un) {
		err = un.Err
	}
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err
	}
	return err
}

func sourceFiles(fs []source.File) []sizeguard.SourceFile {
	out := make([]sizeguard.SourceFile, 0, len(fs))
	for _, f := range fs {
		out = append(out, sizeguard.SourceFile{Path: f.Rel, Size: f.Size})
	}
	return out
}

func pick(flag, fromRepo string) string {
	if flag != "" {
		return flag
	}
	return fromRepo
}

func workDir() string {
	d, _ := os.Getwd()
	return d
}
