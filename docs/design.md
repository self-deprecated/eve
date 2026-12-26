# eve: design and delivery plan

This is the design record eve was built from: the goals, the decisions and the reviews behind
them. It is written for one setup and names its machines. **Quartz** is the build Mac (a Mac Mini
running `eve serve`), **Lattice** and **Prism** are workstations that submit builds, and Driver,
BodyDiff, Lineage, ScreenGate and others are the apps it was first used for. For setting eve up
yourself, start with the [README](../README.md) and [setup.md](setup.md).

**Status (2026-10-18):** M0–M3 are done and in daily use, and M4 and M5 are mostly done (§16).
The original plan went through four drafts: v2 after reviews by Claude Fable 5.1 and GPT-6 Astra,
v3 adding the size guard (§6.7) and the operator decisions (§18), and v4 replacing T3/webhook
delivery with client-side streaming (§8, §19).

**Name:** eve, the one who takes the apple. **One binary:** `eve` is the CLI on every machine and,
as `eve serve`, the build server on the Mac. **Module:** `github.com/self-deprecated/eve`.

## 1. Purpose

Eve gives the user and their agents the part of Expo EAS they miss: send a build off from
anywhere, walk away, and be told when it is on the phone or in TestFlight. It runs on the user's
own Mac Mini (Quartz), with Apple's tools, for their iOS apps: native ones, and Expo apps through
the Xcode workspace `expo prebuild` generates (§18.10).

The design target is **agent cost**, not build speed. Session mining (Lineage, BodyDiff,
ScreenGate on Quartz, 2026-10-16) found that a main agent session re-reads 340–564K cached tokens
per turn, so every `sleep 60; poll`, every rebuild-after-signing-fix and every rediscovery of the
toolchain costs a full turn. (Cached reads are discounted, so measure the result in turns removed
and the actual bill, not raw token counts.) The same sessions show:

- ~25 TestFlight uploads, each followed by hand-written polling loops (63 `sleep` calls and 17 poll
  loops in BodyDiff alone).
- App Store Connect JWT clients rewritten from scratch in most sessions (`/tmp/asc.mjs`,
  `/tmp/asc.py`, 34+ calls).
- Device installs that fail because the phone is locked or "unavailable", handled with 60–90 × 10 s
  unlock loops.
- ~70 commands wrapped in `env -u DEVELOPER_DIR -u SDKROOT` and repeated Nix-rsync export failures.
- A whole day of three-agent "TestFlight blockers" debugging that was an unaccepted invite.

**Success criteria for v1**

1. An agent ships a TestFlight build with **one long tool call**: `eve submit testflight --wait`
   (run as a background or long-running command). Waiting costs no tokens; there are no `sleep`
   or polling turns.
2. The result it gets back is under 4 KB: outcome, build number, and for failures a classified
   cause with a fix hint and a ≤40-line excerpt. Never a raw xcodebuild log.
3. The wait survives network drops and Eve server restarts (it reconnects and replays without
   loss), the job survives the waiting process dying, and `eve pending` finds outcomes nobody
   collected. Eve depends on no particular agent harness.
4. A crash at any point never produces a second upload of the same build, and never turns an
   upload that succeeded into a reported failure.
5. States only a human can resolve (phone locked, Xcode sign-in, agreement, export compliance,
   invite pending) are reported as such, so the agent relays them instead of retrying.
6. Nothing unexpected reaches Apple: a source upload or app bundle that grows suspiciously, or that
   contains repo files, stops and asks the requesting agent to confirm before it is accepted.

## 2. Product boundaries

### Eve owns

- A durable job queue on Quartz, running in the logged-in GUI (Aqua) session.
- A deterministic pipeline for `testflight`, `device` and `check`, plus `exec` for repo commands.
- Getting source onto Quartz from any machine (uploaded working trees).
- Build-number allocation per app, shared by the server and `eve run`.
- A size guard on source uploads and app bundles, with agent confirmation for unexpected growth.
- An App Store Connect API client for upload reconciliation, processing, internal distribution and
  tester invite state, ported from `bodydiff-testflight/scripts/app-store-connect.mjs`.
- Failure classification (rules first, optional small-model fallback).
- A resumable event stream for each job (`eve wait`), and an optional human webhook.
- Host diagnostics (`doctor --host`).
- Provisioning an app on Apple's side from the client machine (`eve apple`, §20): bundle ids,
  capabilities, app groups, App Store Connect records, internal TestFlight groups and APNs keys.

### Repositories own

- Their Xcode project or XcodeGen spec, schemes, targets, tests, Info.plist keys and icons.
- A small `eve.yml` describing how to build them (§7).

### The user owns

- Apple ID sign-in in Xcode and for `eve apple login`, 2FA, agreements, export compliance answers,
  the team's Family Controls approval, app names.
- Unlocking and restarting the phone, accepting TestFlight invites.
- Logging in at Quartz's console after a reboot (§4.1).

### Non-goals for v1

Android; multiple build Macs; App Store submission and review; external TestFlight groups;
parallel jobs; Expo's services (EAS Build, Submit and Update; Expo apps build like any other
workspace, §18.10); git-ref builds; any computer use; keeping an Apple ID web session alive (`eve apple` reuses
one until it expires, §20); isolating one app's builds from another's credentials (§14).

## 3. Ground truth this plan builds on

| Fact | Source |
|---|---|
| Driver, BodyDiff and Lineage sign with the Apple ID logged in to Xcode (`-allowProvisioningUpdates`). ScreenGate's script defaults to API-key auth, which fails cloud signing because key `KEY1234567` is not Admin; its working uploads used `ASC_AUTH=xcode` | `driver/scripts/testflight.sh`, `bodydiff …/scripts/ios.sh`, `lineage/scripts/upload-testflight.sh`, `screen-gate/scripts/testflight.sh`, mined failures |
| Export options differ per app: Lineage sets `uploadSymbols=true` and no internal-only flag; BodyDiff sets `testFlightInternalTestingOnly=true` | `lineage/Config/ExportOptions.plist`, `bodydiff …/scripts/ios.sh` |
| Xcode-account signing has worked from `gui-run.sh`'s one-off launchd job in `gui/<uid>`; Indentured lanes (root security session) can't see the login keychain | `screen-gate/scripts/gui-run.sh`, `bodydiff-testflight/docs/testflight.md` §3 |
| Issuer ID `00000000-0000-0000-0000-000000000000`, team `2559B88H6C` | `bodydiff …/scripts/ios.sh` |
| A manual-signing route (dedicated keychain, App Store profile, API-key upload) and the exit-code contract 0/1/65/69/75/78. The manual route is **designed but unverified** | `bodydiff-testflight/docs/testflight.md`, `scripts/ios-testflight.sh` |
| ASC state handling already written and tested offline: `processingState` `PROCESSING/FAILED/INVALID/VALID`, `internalBuildState` incl. `MISSING_EXPORT_COMPLIANCE`, `PROCESSING_EXCEPTION`, `IN_EXPORT_COMPLIANCE_REVIEW`, `EXPIRED`; `buildUploads` lookup; "FAILED only when every upload record failed" | `app-store-connect.mjs:150-230` |
| A duplicate (ITMS-90189 / "already been uploaded") on a retry means an earlier attempt landed | `ios-testflight.sh:496-498` |
| Toolchain: unset Nix's `DEVELOPER_DIR`/`SDKROOT`/compilers, then set `DEVELOPER_DIR=$(xcode-select -p)`; `/usr/bin` first (Nix rsync breaks IPA export); `LANG`/`LC_ALL=en_US.UTF-8`; fresh simulator per test run | `lineage/scripts/check-ios.sh:9-16,67` |
| UTC-minute build numbers (`%Y%m%d%H%M`) are in use and accepted | ScreenGate/Driver/BodyDiff |
| Quartz: Xcode 27.0 (27A266a), macOS 26.6, nix-darwin, FileVault on, no auto-login, Go not on the global PATH. Tailnet ACL allows only TCP 443 and 22 to Quartz; 443 is owned exactly by Indentured's Tailscale Serve route; T3 is on `:10000` | checked on Quartz; `mono-nix/hosts/quartz/README.md`; `bodydiff-testflight/docs/testflight.md:277` |
| Slipway's pattern: one binary, `serve` on a host behind a Tailscale Service (`svc:slipway`, own VIP on :443), bearer tokens, `login`/`doctor`, ignore-file uploads, an agent skill, a flake consumed by mono-nix, and an explicit trust model | `~/Development/projects/slipway/README.md` |
| Agent tokens are spent per turn, not per second of waiting: one long blocking tool call is free compared with repeated polling turns | dossier |
| Each machine (Quartz, Lattice, Prism) runs its own T3 server; Quartz cannot SSH to Lattice | Driver brain commit `a94b285`; M1 checks |

## 4. Architecture

```
 Lattice / laptop / Quartz                     Quartz (logged-in GUI session)
 ┌──────────────────────┐   HTTPS (tailnet)   ┌─────────────────────────────────────────────┐
 │ eve submit …         │ ──────────────────▶ │ svc:eve :443 ─▶ 127.0.0.1:4790               │
 │ eve wait <id>        │ ◀── SSE events ──── │ eve serve (LaunchAgent, gui/<uid>)           │
 │ agent skill          │                     │  ├─ API (net/http), bearer tokens            │
 └──────────────────────┘                     │  ├─ store (SQLite WAL: jobs, events, outbox) │
          ▲                                   │  ├─ worker (one job, own process group)      │
          │ (optional human webhook)          │  │   ├─ source: verified tar.zst, unpacked    │
          └───────────────────────────────────│  │   ├─ pipeline: testflight | device | check │
                                              │  │   └─ asc: reconcile, process, distribute   │
                                              │  ├─ watcher (ASC processing, off the worker) │
                                              │  ├─ classify: rules → optional Luna          │
                                              │  └─ notify: outbox → human webhook           │
                                              └─────────────────────────────────────────────┘
```

### 4.1 Process and session

- `eve serve` runs as a **LaunchAgent** in `gui/<uid>` with `LimitLoadToSessionType=Aqua`,
  `KeepAlive=true`, `ProcessType=Interactive`. Installed through mono-nix
  (`launchd.user.agents.eve` in `hosts/quartz`); `eve agent install` is the non-Nix
  fallback.
- **Aqua is an execution context, not a signing guarantee.** Signing additionally needs an
  unlocked login keychain, private-key access for `codesign`, and a valid Xcode account session.
  None of these is assumed: M0's spike proves an archive+export from the installed agent, and
  `doctor --host` checks the keychain state and the age of the last successful signing.
- **Child environment** (allowlist, nothing inherited from Nix): `HOME`, `USER`, `TMPDIR`,
  `PATH=/usr/bin:/bin:/usr/sbin:/sbin:<server.yml path>` (tool directories such as Node and
  CocoaPods come after Apple's, so `/usr/bin/rsync` still wins), `DEVELOPER_DIR=$(xcode-select -p)` (or the
  pinned Xcode), `LANG=LC_ALL=en_US.UTF-8`; `SDKROOT`, `CC`, `LD` and the other compiler variables
  are never set.
- **No shell startup files, ever.** Eve execs tools directly. `pre:` and `exec` commands run
  under `/bin/zsh -f` (or `/bin/sh`), never a plain `zsh`: nix-darwin's `/etc/zshenv` is read by
  every non-interactive zsh and puts Nix's rsync back in front of `/usr/bin`, which breaks IPA
  export (M0 spike 1 reproduced exactly this from a LaunchAgent whose plist PATH was clean).
  The pipeline asserts `command -v rsync` resolves to `/usr/bin/rsync` before exporting.
- **Reboots.** Decision (§18): Quartz logs in automatically so Eve returns after unattended
  reboots. macOS refuses automatic login while FileVault is on (`sysadminctl -autologin status`
  on Quartz: "Automatic login is disabled because FileVault is enabled"), so this means turning
  FileVault off on Quartz first, an operator step in mono-nix and System Settings, not something Eve
  changes. If FileVault stays on, nothing runs after a cold boot until someone types the password
  at the pre-boot screen. In both cases the CLI reports
  `server unreachable: Quartz may need a console login` when the tailnet node answers but the
  service does not.
- **Process ownership.** Each job's commands run in their own process group; the pgid is stored on
  the job. On start, `serve` kills any surviving group from a previous run (after checking the
  pgid still belongs to a Eve child) **before** recovering jobs, so a requeued job never races
  an orphaned xcodebuild for DerivedData or provisioning state.
- **Output held by a survivor.** A command's child can outlive it with the output pipe open. eve reads
  the pipe itself (on Unix): what the command wrote is in the pipe when it exits, and is always
  read. After that it waits for more until the pipe has been empty for 2 s (0.5 s if nothing is
  left in the process group), 10 s at most. The survivor is not killed, and until those 10 s are over
  its pipe is still read, and discarded, so it gets no broken pipe sooner than it would have. 2 s
  because `simctl io recordVideo` was seen to pause for 1.4 s. After a cancel there is no quiet
  limit, so a child handling SIGINT keeps its time; once everything left in the group ignores
  SIGINT the group is killed.

### 4.2 Network and auth

- `eve serve` listens on `127.0.0.1:4790` only.
- It is published as a **Tailscale Service `svc:eve`** on :443 (its own VIP and
  `eve.<tailnet>.ts.net` hostname), as slipway does, because the tailnet ACL only admits 443
  and 22 to Quartz and Quartz's own :443 route belongs to Indentured (decided, §18). Creating the
  Service and approving Quartz as its host is an operator step (mono-nix + Tailscale admin),
  listed in M1. Quartz's Serve state is owned exclusively by Indentured's root reconciler
  (`indentured-server-serve`, reverts drift every 60 s), so the `svc:eve` route must be added to
  that reconciler's owned state in mono-nix; a hand-made `tailscale serve` would be removed.
- **Authorization is the bearer token, nothing else.** `Tailscale-User-Login` is recorded on each
  job for the audit log but never trusted: any local process can reach loopback and forge it.
  Owner token created on first `serve` (`~/.local/share/eve/token`, 0600, never leaves
  Quartz); named tokens per machine (`eve token create lattice`), stored hashed, revocable.
  Clients keep their token in a 0600 file (`~/.config/eve/token`), as slipway does.
- Nothing is exposed to the internet. Eve does not receive webhooks; it only sends them.

### 4.3 Storage layout

```
~/.config/eve/server.yml          server config (apps allowlist, ASC key refs, notify allowlist)
~/.config/eve/client.yml          client config (server URL) — any machine; token in ./token (0600)
~/.local/share/eve/
  eve.db                          SQLite (WAL): jobs, events, outbox, build_numbers, tokens
  eve.lock                        flock shared by `serve` and `eve run` for the allocator and worker
  sources/<sha256>.tar.zst        content-addressed uploads, pruned after 7 days
  latest-build-<ASC app id>.json  what the last complete build-number lookup covered (§6.3); safe to delete
  derived/<app>/<verb>/           persistent DerivedData per app and verb (and -2 …, §5.6)
  derived/<app>/<verb>.work/      check, device: the source tree it was last built from (src/), and
                                  what eve knows about the pair (state.json); xcodebuild's tmp/
  jobs/<id>/                      workspace (src/), logs/, artifacts/, secrets.xcconfig (0600),
                                  bundle-manifest.json.zst (every file in the .app with its size);
                                  the baselines table points at the last accepted one per app (§6.7)
  tools/xcodegen-<ver>/           pinned, sha256-verified tools
```

Retention (applied at most hourly, beside the worker so that queued jobs start meanwhile, and from
the directories that exist, since rows are kept; at a quarter of its pace while a job runs, and
stopping between files at shutdown; unfinished jobs are never touched): a day after
a job ends, its directory keeps only `logs/`, `artifacts/` and its bundle manifest (the workspace,
unpacked upload, archive and build products go); after 30 days the directory goes too, except a
baseline job's manifest. Uploads no unfinished job needs go after 7 days without use (a client's
"already uploaded?" check counts as use). `derived/` has up to `derivedDirs` caches per app and verb and is kept (extra ones: §5.6),
except that a source tree beside it goes after 7 days without a job.
Job rows stay in the database. Measured before retention existed: 5.3 GB after ~30 jobs.

## 5. Jobs

### 5.1 State machine

```
queued → preparing → building
   testflight: → archiving → measuring ─┬──────────────────────────→ delivering → processing → distributing → succeeded
                                        └→ awaiting_confirmation ─┘  (or cancelled on reject / 24 h timeout)
   device:     → installing ⇄ waiting_for_device → launching → succeeded
   check:      → testing → succeeded
terminal: succeeded | failed | rejected | needs_human | unavailable | cancelled | interrupted
```

- `delivering` is **one phase** for xcode-account signing: `xcodebuild -exportArchive` with
  `destination=upload` signs and uploads in a single call, so there is no observable boundary
  between export and upload. (Manual signing, M7, splits it into `exporting` and `uploading`.)
- Every transition is committed with its `events` row **and**, for terminal states, its `outbox`
  rows in one SQLite transaction, then fanned out over SSE.
- `needs_human` carries `{action, detail, url?}`: `unlock_phone`, `connect_phone` (Quartz can't
  reach it: Wi-Fi off, away, asleep), `xcode_sign_in`,
  `accept_agreement`, `export_compliance`, `create_app_record`, `console_login`.
  `accept_testflight_invite` is a note on a `succeeded` result, not a failure.
- `waiting_for_device` is entered only **after** the build, so unlocking resumes at install.
- `awaiting_confirmation` is the size guard's pause (§6.7). It is non-terminal, parks the job off
  the worker with its archive kept, and ends the agent's `eve wait` (exit 76) with the size report. Only
  `eve confirm` moves it on; `eve reject` or 24 h without an answer ends it `cancelled`.

### 5.2 Outcomes and exit codes

The job's state and the client's wait are separate. `eve wait`/`submit --wait` exit with:

| Exit | Meaning |
|---|---|
| 0 | `succeeded` (ready for testers / installed and launched / checks passed) |
| 1 | `failed` (see `failure.class`) |
| 64 | Usage error |
| 65 | `rejected` (processing `INVALID`/`FAILED`, or Apple refused the upload) |
| 69 | `unavailable` (Apple, network, device service or server unreachable) |
| 75 | The wait's own `--timeout` elapsed; **the job is still running** (e.g. processing). Not a job state |
| 76 | Confirmation required: the job is `awaiting_confirmation`, or `submit` refused the source upload (§6.7). Inspect `size`, then `eve confirm`/`eve reject`, or resubmit with `--accept-source-size` |
| 78 | `needs_human` (`human.action`) |
| 130 | `cancelled` |

Processing has a durable deadline (default 4 h, persisted on the job); exceeding it ends the job
`failed` with `asc.processing_deadline`.

### 5.3 Result document (what an agent reads)

```json
{
  "id": "j_01JB…", "app": "bodydiff", "verb": "testflight",
  "outcome": "failed", "phase": "delivering", "durationS": 412,
  "source": {"sha256": "…", "commit": "3f2c1ab", "dirty": true, "files": 212, "bytes": 4130000},
  "build": {"version": "1.0", "number": "202610161512", "ascBuildId": null},
  "failure": {
    "class": "signing.cloud_permission",
    "summary": "Export needs cloud-managed distribution signing, which this API key can't use.",
    "hint": "This app is configured for api-key signing; set signing: xcode-account (see doctor).",
    "excerpt": ["error: exportArchive Cloud signing permission error …"],
    "by": "rules",
    "log": "eve logs j_01JB… --phase delivering --errors"
  },
  "human": null,
  "size": {"app": "48.2 MB", "files": 312, "delta": "+0.3 MB", "baseline": "202610151108", "gate": "passed"},
  "notes": [],
  "artifacts": ["archive.log", "delivery.log"]
}
```

`phase` is where a running job is, or where an unsuccessful one stopped; it is omitted once a job
succeeds. A successful TestFlight result carries a `distributed` note naming the group, whether
What to Test was set and whether the tester has accepted their invite. Hard cap 4 KB, excerpt
≤ 40 lines, known secret values redacted. When the size guard trips,
`size` carries the full report instead (§6.7.3).

### 5.4 Idempotency

- The **CLI generates** the idempotency key (a UUID) once per submission intent and prints it with
  the job id; an agent retrying a lost response passes the same `--idempotency-key` and gets the
  same job.
- A `check` whose app, uploaded tree and test groups match a **non-terminal** check from another
  checkout joins it instead of running twice (§21.3 step 2); the same checkout resubmitting means
  to run again. Other verbs never join. A resubmit after a job ended always starts a new one; a
  `check` identical to one that passed for another checkout in the last 24 h then ends at once,
  with `reused: <job id>` (§21.3 step 5).
  (Before 2026-11-28 this was meant to apply to every verb, but the CLI always sends a key, so it
  never ran.)

### 5.5 Restart recovery

On start, after killing orphaned process groups (§4.1), all of them at once, each non-terminal job resumes by phase:

| Phase at crash | Recovery |
|---|---|
| `queued`, `preparing`, `building`, `archiving`, `measuring`, `testing` | Requeue at the front, same build number. A second interruption in the same phase ends `interrupted` |
| `awaiting_confirmation` | Stay parked with the persisted 24 h deadline; nothing re-runs |
| `delivering` (upload intent was persisted before the call) | **Reconcile**, never blindly re-run: poll ASC `builds` and `buildUploads` for this app, platform, version and build number for up to 10 minutes. Found (or an upload record not `FAILED`) → `processing`. All upload records `FAILED` → re-run delivery from the kept archive. Nothing visible after 10 minutes → re-run delivery once; a duplicate error then means the earlier attempt landed → `processing` |
| `processing`, `distributing` | Resume the watcher with the persisted deadline |
| `installing`, `waiting_for_device`, `launching` | Resume at install (idempotent) |

The same reconciliation runs when a live `delivering` call fails with an ambiguous error (network
drop, altool-style false result).

It is skipped only on proof that the upload step never started (`xcode.ExportNeverUploaded`): on
the job's first delivery, xcodebuild itself printed `EXPORT FAILED`, and the
`.xcdistributionlogs` bundle it names shows exactly one failed step: archive analysis, packaging,
or signing with only certificate and profile errors. Neither place may show an upload or a network
error, and the bundle must date from this export. The output is read before redaction, which
rewrites paths. eve then asks Apple once; any trace of the build, or no answer, reconciles after all.

A job's end, its parking (an upload that worked) and its leaving the queue are written until the
database takes them, 250 ms to 15 s apart: on a full disk the job would otherwise look as if it ran
forever. Before each try eve reads the stored state, so an end already stored, by whomever, stands and
is announced once. The job keeps its slot meanwhile: other slots go on, and with none left, jobs stay
queued. A cancel is recorded the same way, but one that comes after the work is done doesn't change
the outcome still to be written. A server stop doesn't wait: the job is left for recovery as above, and an
upload is reconciled.

### 5.6 Concurrency

`slots` jobs run at once (server.yml, default 2; Quartz has 8 cores and 16 GB). The worker
takes queued jobs in order (priority, then age) into free slots. Jobs in
`processing`/`distributing` move to a watcher goroutine and free their slot. The server holds
`eve.lock` while any job or the Simulator sweep runs and gives it up when idle; `eve run` (on
Quartz) takes the same lock, so a local run and the server never build at once. While jobs are
queued and `eve run` has the lock, the worker tries for it every 200 ms.

What jobs running at once must not share:

- *Derived data.* An app and verb have up to one directory per slot, `derived/<app>/<verb>` and
  `<verb>-<n>`, but none belongs to a slot: a job takes, of those no running job has, the one whose
  last build was from its own checkout; else the one built last; else an unused one. One that would
  compile everything anyway (a build cut short, a restart, the daily clean) counts as unused. There
  are as many as slots, so one is always free and the choice never keeps a job waiting. Keeping it
  is not enough for an incremental build: see below.

  Checkouts that take turns would still replace each other's trees, so an app and verb may have more
  directories than slots, up to `derivedDirs` (default 4). Only a checkout that comes back within a
  day and finds its tree replaced gets one: first a directory that would compile everything anyway,
  then an extra one, then the least recently used. A new checkout gets none, because it mostly
  follows one that is done, whose last build is closer to it than nothing; so an app worked on from
  one checkout at a time never has more than one per slot. No extra one is added with less than
  40 GB free. After a job, those above the limit or unused for 7 days go, and with less than 20 GB
  free all of them, least recently used first, until there is more.
- *Simulators.* A check takes a warm device (§6.5) that no unfinished job has; if every warm
  device for its type and runtime is in use, it makes another, so the pool grows to as many
  checks as run at once. Exec scripts make their own devices, by UDID, and use their own ports.
  The Simulator sweep runs under the lifecycle lock beside the worker, so jobs start and run
  meanwhile. It never stops a device an unfinished job names, and that doesn't rest on the lock: a
  warm device is retired in one statement that requires its job to have ended, a check gets it in
  one that requires it not to be retired, and only retired devices are shut down or deleted. The
  sweep lets a check that waits for a device in after the one it is on.
- *The paired iPhone.* `device` jobs, and `exec` jobs marked `phone` (`--phone`, or eve.yml
  `exec.phone` naming the script; the client decides, so an older server simply runs them one
  at a time as before), take the phone as well as a slot, one at a time. A phone job that can't
  have the phone is passed over, not waited on, so Simulator jobs behind it still start. When a
  phone job ends, the phone stays with its checkout for `device.hold` (default 5 minutes): a
  CarPlay session is several jobs (a check run, then clicks and screenshots), and another
  checkout's job in between would break it. A `device` job starts no session, so after one the hold
  is at most a minute: enough to see the result and submit an exec for the app just installed. It
  never shortens a hold the checkout already has. The hold lives in memory; a restart drops it.

**Incremental builds** (`check` and `device`). Xcode recompiles a file when its path, size or
modification time differs from the last build's. Until December 2026 every job built from a new
path with new times, so every build compiled everything. Now each derived data directory has one
source directory beside it, `<verb>.work/src`, a real one: a symlink to a directory per job does
not help. The rule that keeps this from ever building old code: *a path never has the same time
with other contents.* Xcode would take such a file for unchanged and pass a check of the old code.

1. Each job gets a new tree there; the last one is moved aside, only to compare with, and removed
   while Xcode builds: until then both need room. Nothing is synced in place, so a deleted file,
   or one no longer generated, cannot survive.
2. After XcodeGen and `pre`, just before xcodebuild, a regular file gets the last tree's time if
   path, mode and every byte are the same. All others, and all directories, get a time newer than
   any the derived data has seen, also after the clock was set back. The client's times are never
   used, and symlinks are never followed. A file with other hard links is copied first.
3. No old times are used, so everything compiles again, when the last job there was cancelled or
   killed during its build, something else has written the build database, or any symlink changed.
   A job that ends before it builds puts the last tree back.
4. The derived data is emptied (all but the Swift packages' checkouts) when Xcode, the app's
   settings in server.yml or a secret changed, the Mac restarted, the clock went back, a symlink
   leads out of the source, or eve's record of the pair is missing; and once a day or every 50
   builds, as insurance.
5. Script phases see the job's id as `EVE_JOB`, so they all run in every build, as they did when
   each job had its own path. A script with declared outputs that reads a file it does not
   declare would otherwise be skipped.
6. An incremental build that fails is built once more, and the result has an `incremental` note
   saying so. If all its errors are in source files, every source file is compiled again, as every
   job did before, so a failure takes little longer than it used to (from clean derived data it
   would take nearly twice as long). After any other failure (a linker error, a missing file) the
   derived data is emptied first. Neither happens if every error is in a file that changed since
   the last build that can be believed: the second build would only repeat it. That is allowed
   once in a row. Failing tests are not a failing build, and are not repeated.

7. xcodebuild's `TMPDIR` is `<verb>.work/tmp/<name>`, made empty for each job and removed after it.
   The name stays while only Swift code or the generated project changes: with a new path Xcode
   resolves the packages and plans the build again. A package's manifest may look at files that
   nothing else says it reads. So any other change in the source (a manifest, any file that is not
   Swift, a path added or removed since before the last build), a build that is not incremental and
   the second build of 6 get a new name. `pre` still has `jobs/<id>/tmp`.

The job's event log says for each build how many files changed, or why it was not incremental.
`incremental: false` in server.yml, or for one app, brings back a source per job. TestFlight archives
keep `jobs/<id>/src` and always compile everything: a release is worth the wait. `exec` keeps it
too, having no derived data of eve's.

There is no lock to take or release: a job says what it needs, and the queue is the wait. An
agent that dies mid-session costs other checkouts at most the hold.

## 6. Verbs and the pipeline

All steps go through one `Runner` interface (command, args, env, cwd, process group, log sink,
timeout, cancellation). Every xcodebuild call writes its full log to `jobs/<id>/logs/<phase>.log`.

### 6.1 Source

- The client packs `git ls-files -co --exclude-standard` (a directory walk outside git), minus
  `.eveignore` and an always-excluded list (`build/`, `DerivedData/`, `.tools/`,
  `node_modules/`, `.env*`, `*.p8`, `*.p12`, `*.mobileprovision`, `*.pem`, `*.key`), as
  `tar.zst`, sends `HEAD /v1/sources/<sha256>`, and `PUT`s only if the server lacks it.
  Provenance (commit, dirty flag, branch) travels with the job. This replaces Driver's `sync.sh`.
- **Only changes travel after the first upload.** The client remembers what the last archive the
  server accepted from this checkout held (`~/.local/state/eve/uploads/`: path, mode, size, SHA-256
  and symlink target of every entry). It still reads, hashes and packs the whole tree every time,
  then sends a *delta*: an archive of the entries that are new or differ, plus a marker for each
  one that is gone. The server merges it into the stored base and compresses the result again
  exactly as the client did, so the rebuilt archive must hash to the very digest a full upload
  would have. One check thus covers every path, mode and byte, and joining (§5.4), retention and
  extraction see no difference, and no manifest, however wrong, can make a job build another tree:
  the digest it is submitted under is that of the archive just packed.
  The client sends the whole archive instead when it has no usable
  record, it talks to the build Mac's own loopback address, the server compresses differently
  (below), the delta is over an eighth of the archive (or 64 MB), or the
  server refuses it for any reason (base pruned, digest differs, too busy). A delta whose
  connection breaks is retried once; one that stalls is not.
- **An upload may be slow, but not stuck.** There is no limit on its total time. The client gives up
  on a connection when the other end acknowledges nothing for 90 s (read from the kernel on Linux
  and macOS; elsewhere, 2.5 minutes without the kernel taking a byte), or when no answer comes for
  2.5 minutes after the last byte, which is longer than a rebuild may take. A whole upload that
  breaks off or stalls is retried up to three times, after 1, 5 and 30 s (enough for a server
  restart), on a new connection and only if `HEAD` says the server still lacks the archive. One
  submit loses at most 6 minutes without progress to all this, deltas included, and sends at most
  four times the archive plus the eighth for deltas. An answer from eve is final; a proxy's bare
  502–504 counts as a broken connection. There is no resuming.
- A delta and its base are hostile input like any upload: the merge applies extraction's path,
  type, symlink, secret and size rules, caps both decompressed streams, streams file content, and
  publishes nothing unless the digest matches.
- **Deltas that fail cost little.** All attempts for one submit together stay within that eighth, so
  it never sends more than 1/8 more than a whole upload, plus headers. The digest depends on the
  compressor's exact output, so each side hashes a small sample archive it compresses itself
  (`source.DeltaFormat`; `deltaFormat` in `/v1/version`, not an API level, because nothing depends on
  it) and the client sends deltas only when the two agree. If one is refused all the same, or fails
  while the whole archive gets through, that checkout sends whole archives for 24 hours. A pruned
  base (404) and a busy server (503) don't count.
- **Rebuilding yields to builds:** one at a time, each at most 60 s and stopped when the client goes
  away; at most eight deltas are received or waiting, for up to 5 s; none are taken with under 5 GB
  of disk free. Beyond that the answer is 503 and the client uploads whole.
- Before uploading anything, the client runs the **source check** (§6.7.1) and refuses with exit
  76 if the tree looks like an incomplete `.gitignore`.
- **Extraction is hostile-input safe:** reject absolute paths, `..`, device files and symlinks that
  resolve outside the root; caps of 2 GiB decompressed, 200k entries, 1 GiB per file; the server
  re-checks the excluded secret patterns.
- An upload is unpacked once, into `jobs/<id>/src.tmp`, then renamed to `src`, the workspace. A
  crash therefore never leaves a partial `src`: a resumed job (§5.5) reuses `src` if it exists, and
  otherwise clears `src.tmp` and starts again. `check` and `device` use the source directory beside
  their derived data instead (§5.6), and a resumed job makes its tree again.
- `--path DIR` builds a clone of an existing checkout (APFS copy-on-write, else a copy; also by way
  of `src.tmp`), accepted only from the owner token on Quartz.

### 6.2 Common preparation

1. Load `eve.yml` from the workspace; merge the server-side app config, which is authoritative
   for identity, signing, export options and secrets.
2. Check the selected Xcode against `xcode:` if pinned and that the license is accepted.
3. Write secrets the app needs as build settings into `jobs/<id>/secrets.xcconfig` (0600) and pass
   `-xcconfig`, so they appear neither in `ps` nor in xcodebuild's "Build settings from command
   line" header. Redaction of known secret values applies to stored logs, served logs and the
   result document. Script phases see build settings as environment variables, so an Expo app's
   `EXPO_PUBLIC_*` values reach Metro this way.
4. Generate the project with the pinned XcodeGen if `xcodegen:` is set.
5. Run `pre:` commands (e.g. `swift test --package-path BodyDiffCore`, or an Expo app's
   `pnpm install`, `expo prebuild` and `pod install`).
6. Find the `.xcodeproj` or `.xcworkspace` eve.yml names. This comes last because `pre:` may be
   what generates it.

### 6.3 `testflight`

1. **Build number.** Allocated in one transaction under `eve.lock`:
   `max(UTC %Y%m%d%H%M, last allocated + 1, latest ASC build number for this version + 1)` —
   the ASC term is fetched at allocation and cached for 10 minutes, so uploads made outside Eve
   (old scripts, Xcode Organizer) cannot collide. `--build-number` is validated against the same
   floor and reserved. Passed as `CURRENT_PROJECT_VERSION`.
   The first lookup reads every build of the app and leaves a mark in the data directory: the
   highest number, and how many builds were uploaded before a date two days below the newest.
   Later lookups read newest uploads first and stop past that date if Apple's total shows as
   many builds below it as before; otherwise, or without a usable mark, they read every build.
2. **Archive** (`generic/platform=iOS`, `-allowProvisioningUpdates` for xcode-account). Afterwards,
   read `CFBundleVersion` from the app and every embedded extension in the archive and fail with
   `build.number_mismatch` unless all equal the allocated number (extensions with hardcoded
   versions were a real 90189 cause).
3. **Measuring.** Run the bundle check (§6.7.2) on the archived `.app`. Passing goes straight to
   delivering; a trip parks the job in `awaiting_confirmation` until the agent answers. Nothing
   reaches Apple before this step passes or is confirmed.
4. **Delivering.** Persist upload intent (app, version, number, archive path) and then run
   `-exportArchive` with ExportOptions from config: `method=app-store-connect`,
   `destination=upload`, `signingStyle=automatic`, `manageAppVersionAndBuildNumber=false`,
   `uploadSymbols` (default true) and `testFlightInternalTestingOnly` (per app; default true
   for every app, §18). Success is never taken from the exit code alone: it is
   confirmed through ASC (§5.5). A duplicate error is treated as "already uploaded" and goes to
   reconciliation, not to failure.
5. **Processing** (watcher). Poll every 30 s, backing off to 2 min after 10 min, using the ported
   mapping: `VALID` → distributing; `INVALID` or `FAILED` → `rejected` with Apple's reasons;
   `PROCESSING` → keep waiting. While Apple is working on a listed build and reports at least half
   of the key's hourly allowance left (`X-Rate-Limit`), look again between those polls, at least
   10 s apart. All watchers together make at most a twentieth of the hourly limit in such early
   looks, evenly spaced and in turn. They only add to the regular polls: none without a readable
   allowance, and a failed one is neither retried nor noted.
6. **Distributing.** `internalBuildState`:
   `READY_FOR_BETA_TESTING`/`IN_BETA_TESTING` → add to the configured internal group unless it
   distributes automatically, set "What to Test" from `--notes` or the commit subject (a role
   failure here becomes a note, not a failure) → `succeeded`;
   `MISSING_EXPORT_COMPLIANCE` → `needs_human: export_compliance`;
   `IN_EXPORT_COMPLIANCE_REVIEW` → keep waiting; `PROCESSING_EXCEPTION` → `rejected`;
   `EXPIRED` → `failed`. Refuse to distribute a build ASC reports as store-eligible when the app is
   configured internal-only. If the configured tester's invite is unaccepted, add the note
   `accept_testflight_invite`.

### 6.4 `device`

1. Pick the device: `--device` (name, UDID or CoreDevice identifier), the app's default, the
   server default, or the first paired physical iPhone (`devicectl list devices --json-output`,
   read from Xcode 27's `properties` dictionary with the deprecated fields as fallback).
2. **Build first**, for `generic/platform=iOS` with `-allowProvisioningUpdates` (Debug, eve.yml's
   `device.configuration`, or Release with `--release`), so the wait for the human happens after
   the slow part. A generic destination needs no reachable phone: the development profile already
   lists every registered device. The built app is kept in the job directory, so a restart in
   `installing`/`waiting_for_device`/`launching` resumes at install without rebuilding.
3. Install, then launch with `--terminate-existing`, straight away: no lock-state check first.
   The old scripts never needed one (install works on a locked phone), and `lockState`'s
   `passcodeRequired` may only mean the phone has a passcode, which would make every job wait.
4. A launch refused because the phone is locked (`device.locked`) ends the job `succeeded` with a
   `not_launched` note: the app is installed, and the old scripts' users just opened it. Wait only
   when the phone can't take the step at all, saying which case it is:
   - Quartz can't reach it (CoreDevice 4000 "A connection to this device could not be
     established", 4016 "usage assertion requirements"; seen with the phone's Wi-Fi off):
     `device.unavailable`, action `connect_phone`, "turn on its Wi-Fi on Quartz's network", or,
     away from it, `eve bridge on` (§6.4.1).
   - Reachable but locked before Xcode's developer disk image is mounted (12040, "the device was
     still locked"; one unlock after a restart): `device.locked`, action `unlock_phone`.
   Either enters `waiting_for_device` once (which notifies the human webhook, if set) and retries
   that step every 5 s for up to 10 min from the first wait, then ends `needs_human` with that
   action. Each attempt is classified on its own output. Any other failure fails at once. Device
   jobs wait on the worker, so another build waits at most those 10 minutes. `eve cancel` ends a
   waiting job at once, before its worker returns, so not even a server that dies then installs the
   app after a restart. Ctrl-C does the same to a waiting `eve run device`.
5. Failure classes: `device.locked` (FBSOpenApplicationErrorDomain 7), `device.unavailable`,
   `device.untrusted_developer`, `device.attestation` ("Unable to Verify App": hint restart the
   phone).

#### 6.4.1 Travel bridge (`eve bridge`)

When the phone is away from Quartz's network, `eve bridge on --for 2h` lets Quartz reach it over
Tailscale for a lease (capped by `device.bridge.maxDuration`, default 12h); an agent turns it on
when a device job reports `connect_phone`, and the waiting job carries on. The phone needs Wi-Fi
(any network: its pairing listener is off on mobile data) with Tailscale connected. Verified
2026-10-20 from a hotel abroad and 2026-10-27 from another network: install while locked, and
a job in `waiting_for_device` that continued once the bridge was on.

How it works, and why each part exists:

- CoreDevice finds a phone only by its Bonjour `_remotepairing._tcp` advert on the Mac's network,
  and connects only on the interface it heard it on (an advert pointing at a 100.x address
  fails). So the bridge republishes the phone's advert (`dns-sd -P`) with Quartz's own `en0`
  address as the host, and relays what remotepairingd connects to there.
- The advert's TXT record (identifier, authTag) is what remotepairingd matches against the
  pairing, and it stays valid for at least a week. eve remembers it whenever the phone is on
  Quartz's network (`dns-sd -Z` every 15 min while the bridge is off, and at each `eve bridge
  on`) in `bridge.json`. A phone never seen on Quartz's network can't be bridged.
- The relay mirrors ports 1:1 to the phone's tailnet address: 49152 is the control channel, and
  each tunnel listens on the next port of a counter the phone increments per tunnel (seen
  60822, 60823, … one per tunnel). Binding the whole ephemeral range doesn't work: Quartz then
  has no ports left for its own connections from that address (remotepairingd's connects fail
  with EADDRNOTAVAIL; the same on IPv6 link-local). So eve follows remotepairingd's log
  (`log stream`, "Got tunnel endpoint: '<ip>%en0:<port>'") and keeps a window of 32 ports from
  the last one bound, saving the port for the next lease. `eve bridge on` makes one device call
  (`devicectl device info lockState`), retrying for 40 s: a first tunnel outside the window
  fails, moves the window, and the next one goes through.
- Relayed connections have no deadlines (tunnels sit idle between calls; an idle timeout once
  closed them under an install, CoreDevice 4000) and TCP keepalives. When the phone refuses, the
  client is held 10 s, because dropping it straight away makes remotepairingd reconnect in a
  tight loop. A tunnel that fails anyway (CoreDevice 4 "The tunnel connection failed") is
  `device.unavailable`/`connect_phone`, so the job retries.
- The relay listens on Quartz's LAN address, so it accepts connections only from that address
  (remotepairingd's); anyone else on the network is turned away. A loopback-only relay doesn't
  work (remotepairingd drops the handshake, CoreDevice 4016). Everything carried is CoreDevice's
  own encrypted traffic; restricting the phone's ports to Quartz in the Tailscale ACL is the
  operator's choice.
- The phone's address is `device.bridge.phone`, `--phone`, or the only iPhone online in
  `tailscale status --json`. The lease is saved, so an eve restart resumes it (and checks the
  phone again); it never outlives `eve serve`, and there is no other daemon.

### 6.5 `check`

Simulator build signed ad hoc (`CODE_SIGN_IDENTITY=-`, manual style, no team;
`generic/platform=iOS Simulator`), plus the
scheme's tests if `check.test: true`, on the **warm** Simulator for the device type and runtime:
one booted device that checks share, reset between them rather than replaced (below). The result carries test counts and the first
failing test's name and assertion, never the accessibility dump. Not `CODE_SIGNING_ALLOWED=NO`: unsigned apps lose
their entitlements, so the Simulator keychain refuses them (Driver's `keychainRoundTrip` failed).
Ad-hoc signing needs no account or keychain. Tests run with `-collect-test-diagnostics never`:
otherwise any failing test makes xcodebuild sysdiagnose the Simulator for up to ten minutes
(seen on Driver: 0.3 s of tests, 11 minutes of job).

Why warm: a new device reports booted after about 28 s, but iOS's first-boot setup then keeps
four to five of the build Mac's eight cores busy for about a minute, during the check's
compile (Quartz, 2026-11-30: load average 86, 3% idle). Before each check the warm device has
every app iOS did not ship uninstalled, with its data, and its privacy permissions and keychain
reset (`simctl uninstall`, `privacy reset all`, `keychain reset`); it is never erased, because
erasing brings the first-boot setup back. A device that cannot be reused (not booted and not
bootable, renamed, missing, failing its reset, borrowed, or after 50 checks) is retired and
replaced. So is the device of a check that failed for a reason other than its code (anything but
`build.*`, `tests.*` or `test.failed`), since the device may be at fault. A cancelled check
keeps it: the next reset stops what it left running. After 6 h unused a device is retired,
unless `prepareWithin` keeps one for the next check (below). Retired devices join the per-job
lifecycle: released, shut down, then deleted (operations).
Nobody had borrowed a failed check's device in 1,020 checks, so failed checks no longer keep one.

Simulator runtimes before iOS 27 also need a **dyld shared cache** that CoreSimulator keeps on the
Mac per macOS build and runtime build (`/Library/Developer/CoreSimulator/Caches/dyld`). Apple has it
rebuilt after a macOS update or a runtime install (Xcode 16.2 release notes), and lists a failed first
boot after a macOS update as a known issue (Xcode 26.1). Booting without it does not build it: every
process loads iOS for itself, and the 4-minute boot limit may fail. So before a check takes its
device, eve looks for the files; if they are positively missing it runs `simctl runtime
dyld_shared_cache update <runtime>`, under a lock, for at most 10 minutes and once per server
process, and says so in an event. The server also does this while idle, for the runtime the next
check would pick, if checks have used Simulators here (below). A state it cannot tell,
or a failed build, changes nothing: the check goes on. A device that is already booted gains
nothing until its next boot. The build comes before the boot, never beside it: on GitHub's Macs
(December 2026) it took about 3 minutes or less alone, but 12 and 23 with a Simulator of the same
runtime booting without the cache. A cancelled check leaves it running in CoreSimulator, and the next one
joins it.

**Prepared while idle.** A check that found no booted device used to boot one itself: the first
of the day, after 50 checks, after a retirement, after the Mac restarted. The server now does so
beforehand. One idle routine runs after a start, once the jobs that ran have ended, and hourly. It
picks what a check like the last one would (`PickSimulator`), builds that runtime's dyld shared
cache if it is missing, and only then sees to the device: if that is missing, stopped or worn (50
checks), it makes or boots one. If the cache is still missing, it boots nothing. The policy for the
device (the cache only waits until nothing is queued or running):

- Only if a check used a Simulator within `simulators.prepareWithin` (default 6 h, as long as a used
  device stays booted anyway, so nothing stays booted longer than without this; `0s` turns it off).
  Set longer, say `24h`, it also keeps that one device booted for as long, so that the first check
  of a day finds it, for 2 to 3 GB of memory overnight; other devices still go after 6 h, and so
  does this one under memory pressure or on battery.
- In macOS's background band (`setpriority(PRIO_DARWIN_BG)` on the device's `launchd_sim`, which its
  processes inherit), so that a job that comes meanwhile goes first; a device that can't be put there
  is stopped again. On a 3-core GitHub Mac (December 2026) a trivial `exec` took 46 and 121 s during
  a first boot at normal priority, and 0.3 to 0.6 s during one in the background. A check takes its
  device out before it uses it, or makes a new one.
- At most one, and not while a retired device has yet to shut down; only with nothing queued or
  running (`eve run` included); never under memory pressure
  (`kern.memorystatus_vm_pressure_level`) or on battery (`pmset`). It looks again in a minute.
- It never holds the host lock, and the lifecycle lock only for single `simctl` commands. The
  device is recorded before it boots, so a check that wants one takes over the boot in progress
  by the usual path. Other jobs leave the boot alone: once booted, it is a warm device like the one
  every check leaves behind.

Simulators are named `eve-warm-<job that created it>` (`eve-warm-after-<last job>` when prepared);
exact UDID ownership is persisted before boot. The worker retries pending cleanup after a configurable idle period, with crash leases
released only after job recovery. Names alone never establish ownership. Timed borrow leases
(`renew --for`, capped by the server) support another workflow or a human; settled records never
trigger another shutdown after an external boot.
See [operations](operations.md) for configuration and the separate mono-nix shared-host boundary.
A check without tests builds with `ARCHS=arm64` when the build Mac is Apple silicon: the generic
destination compiles everything a second time for Intel Simulators, which nothing here runs
(tests already build for their one Simulator). If the log shows that a target excludes arm64
(`EXCLUDED_ARCHS`, usual with an Intel-only library), eve builds again for every architecture, even
after a "success", which may have compiled nothing. `check.allArchs: true` in
eve.yml always builds them all.
`check.simulator` in eve.yml picks the device type. `check.groups` splits the tests: `default`
runs on every check and named groups on request (`--tests`), each as its own `xcodebuild test`
on the same Simulator, stopping after the first group that fails (§21.3 step 1).

A check may build and test for an hour (`check.timeout`), as `exec` may. A hung `xcodebuild` is
stopped there and its Simulator retired, so it can't keep a slot (one held it for 50 hours).

### 6.6 `exec`

`eve submit exec -- <command…>` runs a repo command in the job workspace (from the repository
root; a relative command path is relative to it) with the child environment, inside the Aqua
session, after the usual preparation (XcodeGen, `pre`), with `$EVE_ARTIFACTS`, `$EVE_PROJECT_DIR`
and `$EVE_JOB` exported. It may run for an hour (`exec.timeout`); a non-zero exit is
`exec.failed` with the log's last lines, and artifacts written before the failure are kept. It retires `gui-run.sh`
and covers ScreenGate's `screenshots.sh` and Lineage's `check-ios.sh`. Artifacts are listed in the
result, never inlined. It adds no new trust (§14), so it needs only `allowExec: true` on the app to
avoid accidents.

A command eve.yml lists under `exec.skipPrepare` runs without XcodeGen and `pre`: a CarPlay
session is many short commands in a row, and preparing for each took most of its time. The rest
stays: a fresh copy of the source, the Xcode pin, secrets for redaction. Every other command sees
a prepared workspace. Eve does not keep a prepared workspace for the next exec instead, because it
can't tell when that is safe: `pre` may start a server or write outside the workspace, and what it
builds can hold the absolute path of the job it was made in. Measured: after `pre: [swift build]`,
the same build in an APFS clone of the workspace failed, as SwiftPM's module cache was "compiled
with module cache path" of the first job. Reuse would need a promise from the repo too, plus kept
copies to expire; this promise is simpler.

Artifacts may be directories: ScreenGate's screenshots are `current/` and `mockups/`. Each
top-level entry of `$EVE_ARTIFACTS` is one artifact (`result.artifacts`, directories with a
trailing `/`); a directory is served as a tar stream of its directories and regular files.
Symlinks and special files are never served, and are listed in an `artifacts` note.
`eve artifacts <job> [--out DIR]` downloads them all: a file becomes `DIR/<name>`, a directory
is unpacked beside `DIR/<name>` and then replaces it, so retiring `screenshots.sh` needs no HTTP
calls and a failed download changes nothing.

### 6.7 Size guard

The failure this prevents has happened to the user several times: an incomplete `.gitignore`,
a folder reference, or an XcodeGen `sources:` that reaches too far, and a whole repository gets
uploaded to Quartz and then packaged into the app sent to Apple. Eve catches it at two points,
and in both cases **the requesting agent must confirm the increase before Eve accepts it.**

#### 6.7.1 Source check (client, before upload)

`eve submit` measures the tree it is about to pack (bytes, file count, size per top-level
directory) and compares it with the last accepted source for the app, which the server returns
from `GET /v1/apps/{app}/source-stats`. It refuses, exits 76 and prints a short report when:

- the tree is larger than `max(1.5 × last, last + 20 MB)` or has 50 % more files;
- it is over the absolute ceiling (default 500 MB);
- it contains directories that are almost never source: `node_modules/`, `DerivedData/`, `.build/`,
  `build/`, `Pods/` (allowed per app), `.git/` (always excluded anyway), or files over 50 MB.

The report lists the five largest top-level directories with their growth and suggests the
`.gitignore`/`.eveignore` line that would exclude each new one. The agent then fixes the ignore
rules and resubmits, or resubmits with `--accept-source-size "<reason>"`. The check runs before
anything is uploaded, so a bad tree costs neither upload time nor a build. The first submit for an
app has no baseline and is checked only against the ceiling and the directory list.

#### 6.7.2 Bundle check (server, after archive, before delivery)

After archiving, Eve walks `Products/Applications/<App>.app` in the archive and records every
file with its size (`bundle-manifest.json.zst`). It compares this with the app's **baseline**, the
manifest of the last TestFlight build that was accepted (delivered without a trip, or confirmed).
Rules, in order:

1. **Secret material in the bundle** (`*.p8`, `*.p12`, `*.mobileprovision` other than
   `embedded.mobileprovision`, `.env*`, `*.pem`, `*.key`, `AuthKey_*`): the job **fails** with
   `bundle.secret_material`. This cannot be confirmed away; the repo must change.
2. **Repository content in the bundle**, even without a baseline: `.git/`, `node_modules/`,
   `*.xcodeproj/`, `*.xcworkspace/`, `project.yml`, `Package.swift`, `Package.resolved`,
   `*.swift`/`*.m`/`*.mm` source files, `docs/`, `scripts/`, `build/`, `DerivedData/`, `.DS_Store`,
   `README*`/`*.md` at the bundle root. Trips the gate.
3. **Growth against the baseline**, any of:
   - total size grows by more than `max(15 %, 5 MB)`;
   - file count grows by more than `max(20 %, 200 files)`;
   - a new top-level **directory** appears in the bundle root (other than `PlugIns/` extensions and
     `Frameworks/` entries the project declares);
   - a single new file is larger than 5 MB.
4. **Absolute ceiling**: the `.app` is larger than 300 MB (default).

All thresholds and allowed patterns are per-app settings in `server.yml` (§7.2), so an app that
legitimately ships `.md` help files or large media can say so once. Device builds run the same
measurement and report it in the result, but never pause: nothing leaves Quartz.

#### 6.7.3 Confirmation

When rules 2–4 trip, the job moves to `awaiting_confirmation` and the requesting agent is woken
(`job.awaiting_confirmation` on its notify URL; `eve wait` exits 76) with a compact report in the
result's `size` field:

```json
"size": {
  "gate": "awaiting_confirmation",
  "app": "214.6 MB", "baseline": "48.2 MB (202610151108)", "delta": "+166.4 MB", "files": "+9,412",
  "reasons": ["growth +345%", "repository content: 412 .swift files, docs/, project.yml"],
  "largest": [
    {"path": "BodyDiff.app/docs/", "size": "120.1 MB", "change": "new"},
    {"path": "BodyDiff.app/Assets.car", "size": "31.0 MB", "change": "+0.4 MB"}
  ],
  "hint": "The app bundle contains repository files. In project.yml, check `sources:` for a path
           that includes the repo root, or a folder reference; exclude docs/ and scripts/.",
  "details": "eve size j_01JB…"
}
```

`eve size <id>` prints the full diff against the baseline (added, removed and grown paths,
grouped by directory). The agent then does one of:

- `eve confirm <id> --reason "added onboarding videos (+18 MB)"`: the job continues to delivery
  from the kept archive, and on success its manifest becomes the new baseline. The reason is
  stored with the job and shown in `eve jobs`.
- `eve reject <id>`: the job ends `cancelled`; the agent fixes the project and resubmits.
- Neither within 24 h: the job ends `cancelled` with `size.confirmation_timeout`.

`eve submit testflight --expect-size-change "<reason>"` pre-approves growth (rules 3 and 4) for
one job when the agent already knows the change adds weight. Repository content (rule 2) always
asks, and secret material (rule 1) always fails.

The first TestFlight build of an app has no baseline, so it is checked only against rules 1, 2
and 4, and its manifest becomes the baseline. `eve baseline <app> --from <job>` resets it
explicitly.

### 6.8 Diagnostics

- `eve doctor`: reachability (distinguishing "tailnet up, service down → console login?"),
  token, version skew. Skew is an API level (`api.APILevel`, in `/v1/version`), bumped whenever
  the client starts relying on new server behaviour; `submit` refuses an older server with exit 69
  before uploading ("switch Quartz"), and `doctor` warns either way. Version strings can't do it:
  every build is 0.1.0, and the fast lane updates clients before Quartz switches.
- `eve doctor --host`: GUI session present, login keychain unlocked, codesigning identities and
  expiry (warn at 30 days), WWDR G3 present, Xcode version and license, **time since the last
  successful signing** (there is no cheap "Xcode account signed in" probe; warn after 14 days),
  ASC key valid and agreements accepted (403 `REQUIRED_AGREEMENTS_MISSING_OR_EXPIRED`), devices
  paired, disk space, the newest iOS runtime's dyld shared cache (§6.5), Metal toolchain, `/usr/bin/rsync` first.
- New-app bootstrap stays a human checklist in `docs/new-app.md` for v1 (all four apps exist).

## 7. Configuration

### 7.1 Repo: `eve.yml`

```yaml
app: bodydiff                 # must match an allowlisted app on the server
project:
  xcodegen: project.yml       # or: xcodeproj: Lineage.xcodeproj, or xcworkspace: X.xcworkspace
  scheme: BodyDiff
xcode: "27.0"                 # optional pin
pre:
  - swift test --package-path BodyDiffCore
check: {test: false}
device: {configuration: Debug}
ignore: [docs/screenshots/]
```

### 7.2 Server: `~/.config/eve/server.yml`

```yaml
team: 2559B88H6C
path: [/nix/store/…-nodejs-24/bin, /nix/store/…-cocoapods/bin]   # appended to every job's PATH
asc:
  keyId: KEY1234567
  issuerId: 00000000-0000-0000-0000-000000000000
  keyPath: ~/.appstoreconnect/private_keys/AuthKey_KEY1234567.p8
apps:
  bodydiff:
    ascAppId: "…"
    bundleId: ai.selfdeprecated.bodydiff
    signing: xcode-account
    export: {internalOnly: true, uploadSymbols: true}
    testflight: {group: Internal, tester: me@example.com}
    secrets:                  # written to the job's secrets.xcconfig
      BODYDIFF_COACH_CODE: file:~/.config/bodydiff/coach-code
  driver:     {bundleId: …, signing: xcode-account, export: {internalOnly: true}}
  lineage:    {bundleId: …, signing: xcode-account, export: {internalOnly: true, uploadSymbols: true}}
  screengate: {bundleId: …, signing: xcode-account, allowExec: true}
sizeGuard:                    # defaults; any app may override under apps.<app>.sizeGuard
  source: {growth: 50%, growthMin: 20MB, files: 50%, ceiling: 500MB, allowDirs: []}
  bundle: {growth: 15%, growthMin: 5MB, files: 20%, filesMin: 200, newFile: 5MB, ceiling: 300MB,
           allowPatterns: []}  # e.g. ["*.md"] for an app that ships help pages
  confirmTimeout: 24h
incremental: true             # the default: check and device builds reuse the last ones (§5.6); also per app
device:
  default: 00008150-…
  bridge: {phone: iphone183, interface: en0, maxDuration: 12h}   # all optional (§6.4.1)
notify:
  allowHosts: ["*.example.ts.net"]   # --notify-url webhooks must match
  human: {url: …}             # optional (e.g. a GrokBot webhook)
luna: {enabled: false}
```

## 8. Following jobs

v4 (§19): the client is the stream. Agents are not called back; they wait with one long,
cheap tool call. No harness-specific login, thread ids or callbacks.

### 8.1 `eve wait` and `eve submit --wait`

- Holds one SSE connection from wherever the CLI runs (Lattice, Quartz, a laptop) to the server
  on Quartz, with a heartbeat every 15 s.
- **Reconnects forever** while the server is unreachable or restarting, with `Last-Event-ID`, so
  events are neither lost nor repeated (backoff 1 s → 30 s, reset after a good connection). It
  stops only on answers that will not change (bad token, unknown job) or at `--timeout`.
- **Default mode:** progress lines on stderr, the result document on stdout (`--json` for
  agents), exit code = outcome (§5.2). Ends on a terminal state or `awaiting_confirmation` (76).
- **`--events` mode:** every line on stdout stands alone, one per phase change
  (`eve <job> archiving: archiving build 202610161907`), then
  `eve <job> result <OUTCOME> <compact JSON>`. Made for harnesses that wake an agent per output
  line (Claude Code's `Monitor`), so an agent can react to a pause or a failure as it happens.
- A server shutdown (e.g. a switch restarting the LaunchAgent) leaves the running job for
  restart recovery; the waiting client reconnects and follows the resumed job.

### 8.2 How agents use it

- **Claude Code:** `eve submit testflight --wait --json` as a background command with a long
  timeout (it is woken when the command exits), or `Monitor` on `eve wait <job> --events` for
  milestone wake-ups.
- **Codex and others:** foreground, with a long command timeout. Blocking costs no tokens.
- If the waiting process dies (harness restart, session ended): `eve wait <job>` again replays
  and continues. **`eve pending`** lists jobs submitted from this machine whose outcome nobody
  collected (a local ledger in `~/.local/state/eve/jobs.json`, written by `submit`, cleared by
  `wait`/`status`/`pending` when they show a terminal outcome).

### 8.3 Webhooks (optional integrations only)

- `--notify-url <url>` (must match `notify.allowHosts`) POSTs the result document from the
  durable outbox, with `X-Eve-Delivery` for dedup and `X-Eve-Signature` (HMAC-SHA256) when a
  secret applies; retried with backoff for 24 h. Different hosts are sent to side by side
  (at most 32 attempts at once), so a dead one does not hold up the rest; one host gets its
  deliveries one at a time, oldest first.
- `notify.human.url` (e.g. a GrokBot webhook) gets one-line messages for `needs_human`,
  `waiting_for_device` and exhausted deliveries. Size confirmations never go there.

## 9. Failure classification

Rules first, model second. `internal/classify` holds an ordered table of
`{class, match, summary, hint, human?}`, seeded from the mined failures:

| Class | Signal | Hint / human action |
|---|---|---|
| `signing.cloud_permission` | `Cloud signing permission error` | app configured for api-key signing; use xcode-account |
| `signing.no_team` | `requires a development team` | set team |
| `signing.device_unregistered` | device not in profile | retried automatically with device registration |
| `signing.entitlement_mismatch` | entitlements / app group mismatch | fix the App ID's capabilities (human, portal) |
| `signing.wwdr_expired` | expired intermediate / chain | install WWDR G3 (doctor) |
| `xcode.account` | Xcode account session expired / auth failed | `needs_human: xcode_sign_in` |
| `build.number_mismatch` | archive check (§6.3) | an extension hardcodes `CFBundleVersion`; use `$(CURRENT_PROJECT_VERSION)` |
| `env.rsync` | `exportArchive Copy failed` | environment regression (should be impossible) |
| `env.metal_toolchain` | Metal toolchain missing | `xcodebuild -downloadComponent MetalToolchain` |
| `upload.duplicate` | `ITMS-90189` / `already been uploaded` | not a failure: reconcile (§5.5) |
| `upload.missing_icon` | `152x152` / `CFBundleIcons` | add icon sizes |
| `upload.purpose_string` | `ITMS-90683` | add the named `NS…UsageDescription` |
| `upload.export_compliance` | `ITSAppUsesNonExemptEncryption` / 90592 | set the key, or `needs_human: export_compliance` |
| `asc.agreement` | 403 `REQUIRED_AGREEMENTS…` | `needs_human: accept_agreement` |
| `asc.auth` | 401 | key/issuer/clock (doctor) |
| `asc.processing_deadline` | durable deadline exceeded | check App Store Connect |
| `device.*` | §6.4 | §6.4 |
| `bundle.secret_material` | size guard rule 1 (§6.7.2) | remove the file from the target; cannot be confirmed |
| `size.confirmation_timeout` | no answer within 24 h (§6.7.3) | resubmit, then confirm or fix |
| `tests.pre` / `tests.failed` | pre-command or test failure | first failing test |
| `unknown` | nothing matched | Luna summary if enabled |

Fixtures: real logs harvested from `~/Developer/*/build/**` and `bodydiff/build/logs` into
`testdata/logs/`, redacted, each with its expected class.

**Luna (optional, off by default).** For `unknown` only: error lines plus the last 200 lines,
redacted (home paths, emails, tokens, UDIDs, secret values), sent to `gpt-6-luna` through
CLIProxyAPI (`https://cliproxyapi.example.ts.net/v1`, key from `CLIPROXY_API_KEY`). Returns
`{summary, hint, confidence}` with `"by": "model"`. Never used for control decisions or retries.

## 10. CLI

```
eve login <url>                         store server URL; token into ~/.config/eve/token (0600)
eve doctor [--host]
eve init                                write a starter eve.yml for the project here
eve apps                                configured apps and the verbs each can run
eve submit <testflight|check|device|exec> [--app A] [--wait [--events] [--timeout D]]
           [--notify-url URL]... [--idempotency-key K] [--build-number N] [--notes TEXT]
           [--device UDID] [--release] [--path DIR] [--accept-source-size REASON]
           [--expect-size-change REASON] [-- CMD... for exec]
                                        prints job id + key; app from eve.yml; a verb the server
                                        cannot run for the app exits 64 before uploading
eve wait <id> [--timeout D] [--events]  exit code per §5.2
eve size <id>                           size report and full diff against the baseline
eve confirm <id> --reason TEXT          accept a size-guard pause; delivery continues
eve reject <id>                         refuse it; the job ends cancelled
eve baseline <app> [--from <id>]        show or reset the app's size baseline
eve status [<id>] [--json]
eve logs <id> [--phase P] [--errors] [--tail N]
eve jobs [--app A] [--limit N]
eve cancel <id>
eve artifacts <id> [--out DIR]          download an exec job's artifacts (M3)
eve builds <app>                        latest ASC builds and states
eve bridge on [--for 2h] [--phone P]|off|status
                                        travel bridge to the phone over Tailscale (§6.4.1);
                                        `on` exits 0 once a device call went through, 69 if not
eve token create|list|revoke            (server)
eve serve                               (server)
eve agent install|uninstall|status      (server, non-Nix)
eve run <verb> [<app>]                  in-process on Quartz, same lock and allocator (dev + break-glass)
eve apple login|apps|keys               client-side Apple account session and listings (§20)
eve apple app create <bundle-id> …      bundle ids, capabilities, app group, app record (§20)
eve apple key create …                  APNs key, stored in Doppler (§20)
eve version
```

`--json` everywhere. `submit` returns within a second of the upload finishing and prints:
`eve pending` lists jobs submitted from this machine whose outcome nobody has collected.

## 11. HTTP API (v1)

| Method | Path | Notes |
|---|---|---|
| `HEAD` / `PUT` | `/v1/sources/{sha256}` | 200/404; `PUT` body `application/zstd`, digest verified |
| `POST` | `/v1/sources/{sha256}/delta?base={sha256}` | makes the source from a stored one and a delta (§6.1); 404 `unknown_base`, 503 `busy`, 422 `bad_delta` without a reason (it is in the server log); offered when `/v1/version` has `deltaFormat` |
| `POST` | `/v1/jobs` | `{app, verb, source:{sha256\|path}, options, notifyUrls[], idempotencyKey}` → `201 {id}` (or `200` for an existing job) |
| `GET` | `/v1/jobs` | filters `app`, `state`, `limit` |
| `GET` | `/v1/jobs/{id}` | result document |
| `GET` | `/v1/jobs/{id}/logs/{phase}` | `?errors=1`, `?tail=N`, redacted; streamed, up to the size the log had when asked |
| `GET` | `/v1/jobs/{id}/events` | SSE, `Last-Event-ID`, 15 s heartbeat; clients reconnect when they stop for 45 s; ends at server shutdown |
| `GET` | `/v1/jobs/{id}/artifacts/{name}` | |
| `POST` | `/v1/jobs/{id}/cancel` | SIGINT to the process group, SIGKILL after 20 s; refused in `delivering` unless `?force=1`; a job in `waiting_for_device` ends at once |
| `GET` | `/v1/jobs/{id}/size` | full size report and diff |
| `POST` | `/v1/jobs/{id}/confirm` | `{reason}`; only in `awaiting_confirmation` |
| `POST` | `/v1/jobs/{id}/reject` | only in `awaiting_confirmation` |
| `GET` | `/v1/apps`, `/v1/apps/{app}/builds` | apps list the verbs each can run (pipeline present; exec also needs `allowExec`) |
| `GET` | `/v1/apps/{app}/source-stats` | last accepted source: bytes, files, size per top-level dir |
| `GET` / `PUT` | `/v1/apps/{app}/baseline` | show, or reset from a job |
| `GET` | `/v1/doctor`, `/v1/version` | |
| `GET` / `POST` / `DELETE` | `/v1/bridge` | status; `POST {for, phone?}` starts or extends the lease and checks the phone answers; `DELETE` stops it |

Job lists, results, logs, size reports and build lists go out gzipped (level 1) to clients that accept
it, from 1 KB up, at most four at once (the rest go out as they are). A request to a loopback address
is answered uncompressed: there it would only cost CPU. Events are never compressed, so each arrives
at once; nor are artifacts, which are mostly images and keep `Range`; nor deliveries, which can show
webhook URLs. A log cut short gets no gzip trailer: its connection is dropped, so the client sees an
error.

## 12. Code layout

```
cmd/eve/                     main: cobra root, client and server subcommands
internal/cli/                commands, output, exit codes
internal/client/             HTTP client, source packing, SSE
internal/api/                shared request/response/result types
internal/server/             handlers, token auth, SSE fan-out
internal/store/              SQLite (modernc.org/sqlite), migrations, transactional outbox
internal/queue/              worker, lock, watcher, restart recovery, process groups
internal/source/             upload store, safe extraction, ignore rules, APFS clone
internal/pipeline/           testflight, device, check, exec; phases
internal/incremental/        source trees beside derived data; which files' times a build may keep
internal/xcode/              xcodebuild, simctl, devicectl (discovery, lock state, install, launch),
                             child env, xcodegen, xcconfig secrets, archive inspection
internal/asc/                JWT (ES256, stdlib), builds, buildUploads, betaDetail, groups, testers
internal/alloc/              build-number allocator
internal/sizeguard/          source stats, bundle manifests, baselines, rules, reports
internal/classify/           rule table, excerpts, optional Luna client
internal/notify/             outbox delivery to webhooks, HMAC, optional human webhook
internal/ledger/             local record of submitted jobs (eve pending)
internal/redact/             secret-value redaction for logs, results, artifacts
internal/launchd/            LaunchAgent plist and bootstrap
internal/config/             server.yml, client.yml, eve.yml
internal/run/                Runner interface, real and fake
internal/bridge/             travel bridge: advert capture and republishing, port-window relay
internal/apple/              `eve apple`: embedded Fastfile, lanes over Spaceship, Doppler storage
skill/eve/SKILL.md           agent skill
docs/                        design.md, setup.md, configuration.md, new-app.md, troubleshooting.md
testdata/                    logs/, asc/ (ported recorded JSON), devicectl/
flake.nix, nix/              package + nix-darwin module
devenv.nix                   go, gopls, gofumpt, golangci-lint (as goput)
```

Dependencies: `spf13/cobra`, `modernc.org/sqlite`, `klauspost/compress` (zstd, gzip), `gopkg.in/yaml.v3`.
JWT and HMAC from the standard library. Go 1.26.

## 13. Agent skill (summary)

`skill/eve/SKILL.md`, installed through mono-nix like slipway's:

- "Ship to TestFlight / put it on my phone / check it builds": `eve submit <verb> --wait --json`
  from the repo root as one long-running (background) command, or `Monitor` on
  `eve wait <id> --events`. Never poll with `sleep`; never run xcodebuild for these yourself.
- If `submit` fails with a lost response, retry with the printed `--idempotency-key`.
- `submit` exits 76 on the source check: read the report. If the large new directories are not
  source, add them to `.gitignore`/`.eveignore` and resubmit; only if the growth is explained by
  the change you made, resubmit with `--accept-source-size "<why>"`. If you already know a change
  adds weight to the app, pass `--expect-size-change "<why>"`.
- Woken with `job.awaiting_confirmation`: read `size.reasons`, `largest` and `hint` (run
  `eve size <id>` if needed). Confirm **only** if every large or new path is something your change
  meant to ship, with a reason that names it: `eve confirm <id> --reason "…"`. Repository files
  in the bundle (`.swift`, `docs/`, `project.yml`, …) are never expected: `eve reject <id>`, fix
  the project's sources or resources, and resubmit. If unsure, ask the user before confirming.
- When it returns, read only the result. `needs_human`: tell the user `human.action` in one line and stop.
  `failed`: fix using `failure.class`/`hint`; fetch `eve logs --errors` only if the excerpt is
  not enough.
- New app: follow `docs/new-app.md` with the user.

## 14. Trust model

Stated plainly, as slipway does:

- **Every build runs repository code as the user, in the Aqua session, with the login keychain
  unlocked.** Xcode build phases, Swift package plugins and `pre:` commands can read every file the
  user can: other apps' secrets, the ASC key, the owner token. So **any token that can submit a
  build is equivalent to running code as the user on Quartz**, and can ship a binary signed as
  them to TestFlight. App scopes on tokens are API conveniences, not isolation; `allowExec` and
  the app allowlist only prevent accidents, which is why `otherApps.allow` (build any app name,
  with a templated bundle id, 2026-11-28) adds no new trust.
- Therefore: few tokens, one per machine the user controls; revocation is instant; every job
  records the token name, the `Tailscale-User-Login` (unverified, for audit), the source digest and
  the commit.
- The listener is loopback-only behind `svc:eve`; nothing on the internet; Eve never
  accepts inbound webhooks.
- Secrets are read on the server, written only to the job's 0600 `secrets.xcconfig`, redacted from
  stored and served logs, results and artifacts, and never returned by the API.
- Uploaded archives are treated as hostile input during extraction (§6.1), and so are deltas and
  their bases. A token can name a base it never uploaded, if it knows the digest, and learns
  whether a guessed tree equals the result. That is less than it can do already: job results show
  source digests to every token, and any token can run a job on any stored source.
- **The Spaceship cookie `eve apple login` caches is a full Apple account session** on that client
  machine (§20): whoever can read `~/.config/eve/apple/` can act as the user on the developer
  portal and App Store Connect until Apple expires it. It is kept 0600 in a 0700 directory and
  never leaves the machine; sign in only on machines you control.
- Real isolation between apps (a separate macOS user per app, or manual signing with per-app
  keychains outside the user's home) is possible later and out of scope for v1.

## 15. Testing

- Unit: state machine and every row of §5.5's recovery table; transactional outbox (a crash
  between state change and delivery never loses an event); allocator floors and concurrent
  allocation from `serve` and `run`; idempotency against live vs. terminal jobs; safe extraction
  (traversal, symlinks, bombs); redaction; config validation.
- Classifier: every fixture maps to its class; unknown logs stay `unknown`.
- ASC client: recorded JSON and the offline cases from `app-store-connect.mjs`, ported; JWT golden
  test; visibility lag in reconciliation; 401/403/429.
- Pipeline: fake `Runner` asserting exact command lines and environments per verb (DEVELOPER_DIR
  from xcode-select, `/usr/bin` first, `-xcconfig` for secrets, ExportOptions per app).
- Process groups: a test child that ignores SIGTERM is killed on cancel and on restart.
- Size guard: synthetic `.app` trees and source trees for every rule (secret material fails;
  repository content trips without a baseline; each growth threshold trips at its boundary and
  not below; per-app allow patterns suppress; `--expect-size-change` skips growth but not repo
  content); confirm/reject/timeout transitions; baseline updated only after a confirmed or clean
  delivery succeeds; report stays under its size cap with 10k changed files. Fixtures include
  real manifests of the four apps' current archives.
- Integration on Quartz, per milestone, with the real apps.

## 16. Milestones

Each milestone ends with its acceptance run on Quartz and an entry in `CHANGELOG.md`.

**M0 — Spikes. Done 2026-10-16.**
- *Signing from the agent:* **passed** (`spike/m0-signing/RESULT.md`). A LaunchAgent in Aqua
  archived and exported a correctly signed Driver IPA with no GUI interaction. Produced the
  no-startup-files rule (§4.1).
- *T3 wake-up:* webhook tasks unavailable (no T3 Connect); local MCP + OAuth looked viable
  (`spike/m0-wakeup/RESULT.md`), but was **dropped in v4** for client-side streaming (§8).

**M1 — One durable TestFlight path (4–5 days).** Scaffold (devenv, flake, cobra, config);
`serve`, SQLite store, worker, process groups and orphan cleanup; source upload with safe
extraction; `testflight` with xcode-account: allocator, archive and version check, `delivering`
with upload intent and reconciliation; ASC client (port): processing, distribution, invite note;
transactional outbox and optional webhooks; resumable `eve wait` (`--events`) and `eve pending`; `submit`/`wait`/`status`/`logs`/`cancel`/`jobs`;
size guard (source check, bundle check, `awaiting_confirmation`, `size`/`confirm`/`reject`,
baselines seeded from each app's current archive); tokens and `login`; LaunchAgent via mono-nix;
`svc:eve` (operator step); classifier with the seeded rules; `eve run testflight`.
*Accept:*
1. From Lattice, `eve submit testflight --wait` in the Driver repo puts a build in TestFlight
   with no `sync.sh`, and returns the result.
2. Killing `eve serve` during `archiving` requeues and finishes with the same build number;
   killing it during `delivering` produces exactly one build in ASC and a `succeeded` job.
3. Restarting `eve serve` mid-build: the waiting client reconnects and gets the result (done in a live test, 2026-10-16).
4. A forced cloud-signing failure (ScreenGate with `signing: api-key`) yields
   `signing.cloud_permission` in the result, not a log dump.
5. Size guard, on a scratch branch of Driver: deleting a `.gitignore` line so `build/` is packed
   makes `submit` exit 76 before uploading; adding the repo root to a target's resources parks the
   job in `awaiting_confirmation`, the agent is woken with a report naming the new paths, and
   nothing reaches App Store Connect until `eve confirm`; `eve reject` ends it cleanly.

**M2 — Device (1–2 days).** `device` verb: build first, lock-state check, `waiting_for_device`,
re-checks, human notification, device classes.
*Accept:* submitting `device` with the phone locked builds, notifies once, and **resumes install
within 10 s of unlocking**; relocking during the build is handled.
*Status (2026-10-18):* live with Driver: build, install and launch in 12 s; an unreachable phone
waited and gave up with the right message; installs onto a locked phone on Wi-Fi work. Not yet
seen live: the unlock resuming an install after a phone restart (developer disk image unmounted).

**M3 — Check and exec (1–2 days).** `check` with fresh simulators and test summaries; `exec`
(retire `gui-run.sh`).
*Accept:* `check` on Lineage reports the first failing test without the accessibility dump;
ScreenGate's `screenshots.sh` runs via `exec` from Lattice and returns its artifacts.
*Status (2026-10-17):* `check` live on Driver (a failing test reported by name and assertion;
Lineage not run). ScreenGate's screenshots run through `exec` and come back with `eve artifacts`,
both the mockups and the real app against the e2e backend.

**M4 — Skill, doctor, docs (1–2 days).** `skill/eve`, `doctor`/`doctor --host`,
`docs/new-app.md`, operations and troubleshooting docs; migrate BodyDiff, Lineage and ScreenGate
(`eve.yml`, retire their upload scripts or reduce them to `eve run` wrappers).
*Accept:* an agent ships ScreenGate in two turns with no polling calls; `doctor --host` flags a
locked login keychain and a missing GUI session.

**M5 — Hardening (1 day).** Retention and pruning, exhausted-delivery reporting, version skew,
`--path`, load test of the allocator and outbox.
*Status (2026-10-17):* retention (§4.3), exhausted-delivery copies to the human hook and in
`eve status`, and the API-level skew check (§6.8) are done; `--path` exists; the load test is not.

**Expo apps (2026-10-23).** `project.xcworkspace` in eve.yml (built with `-workspace`), the
project found after `pre:`, and `path` in server.yml for Node and CocoaPods (§18.10).
*Accept:* `check`, `device` and `testflight` for Approve AL, an Expo SDK 54 dev-client app with
Clerk, from an `eve.yml` at its pnpm workspace root.
*Status:* `eve run check` of this change on Quartz built Approve AL (2m22s with warm caches),
with a scratch config whose `path` held Nix's Node 24 and CocoaPods 1.16. A Release build in the
same environment bundled Hermes bytecode carrying an `EXPO_PUBLIC_*` value from `-xcconfig`,
stamped CFBundleVersion from `CURRENT_PROJECT_VERSION`, and held nothing the bundle check
counts as repository content. The app needed a Podfile fix for Xcode 27 first. `device` and
`testflight` wait for the server update on Quartz.

**M7 — Later, each independent and on demand.** Manual signing (dedicated keychain, API-key upload,
`exporting`/`uploading` split; verify the unverified bodydiff-testflight design first); Luna
fallback; `screenshots` verb; `app init` (bundle IDs, capabilities, record checks); git-ref builds;
parallel simulator checks with resource locks; ASC webhooks via Funnel; per-app isolation.

Estimated v1 (M0–M5): ~2 weeks of agent-assisted work.

**Next candidates (researched 2026-10-18, not built).** Each closes a loop an agent can't close
today.

- *Bundle checks before export.* The archived app's Info.plist can be checked in seconds, where
  Apple's verdict comes after a full export. The check would run right after the build-number
  check in `Testflight.archive`, as a new `bundle.invalid` class that fails before the size guard;
  for `device` and `check` it would only add a note. The first slice covers five things:
  - iPad multitasking orientations: all four, or iPhone-only (`UIRequiresFullScreen` is
    deprecated in iOS 26);
  - `CFBundleIconName` and the icon sets;
  - `ITSAppUsesNonExemptEncryption` with its compliance code;
  - the `CFBundleShortVersionString` format across all bundles;
  - a launch screen key.

  A second slice maps imported symbols to purpose strings (ITMS-90683), which is the most frequent
  real rejection. A check on the client against `project.yml` isn't worth it, because XcodeGen
  defaults and xcconfigs decide the real values.
- *Tester feedback (`eve feedback`).* App Store Connect has exposed TestFlight screenshot and
  crash feedback since 2025:
  - Endpoints: `/v1/apps/{id}/betaFeedback{Screenshot,Crash}Submissions`, and the crash log via
    `/v1/betaFeedbackCrashSubmissions/{id}/crashLog`.
  - The App Manager key reads them, and Apple returns crash logs symbolicated when dSYMs were
    uploaded (probed on Quartz).
  - Proposed: a pull command keyed by build and eve job, with a local "seen" ledger like `eve
    pending`; files cached on the build Mac by submission id, since screenshot URLs expire; and
    `eve feedback get <id> --out DIR`.
  - Later, `--wait` would have the server poll. Apple's webhooks need a public URL, so they are
    out (§14).
  - Tester emails stay out of the result, and comments are marked as tester-written data.
- *Proof that the app runs (`device --watch 20s`, `check.launch`).* Xcode 27's devicectl covers
  this without root:
  - `process launch --console` with `DEVICECTL_CHILD_OS_ACTIVITY_DT_MODE=enable` gives the app's
    log;
  - `process awaitTermination` tells whether it's still running;
  - `info files` and `copy from --domain-type systemCrashLogs` fetch `.ips` crash reports, also
    while the phone is locked;
  - `capture screenshot` works when the phone is unlocked.

  The job would end with a `running` note, or `app.crashed` carrying the exception and the last
  console lines, and the screenshot and crash report as artifacts. Console lines go to a phase log
  for `eve logs --follow`, never into events. devicectl forwards catchable signals to the app, so
  it has to be stopped with SIGKILL. The Simulator equivalents are `simctl launch --console-pty`,
  a filtered `simctl spawn log stream` and `simctl io screenshot`.

## 17. Risks

| Risk | Mitigation |
|---|---|
| Xcode account session expires; xcode-account signing stops | `xcode.account` → `needs_human`; doctor warns on signing age; manual signing (M7) |
| No GUI session after reboot | Auto-login (requires FileVault off, §18); clear client error otherwise |
| Size guard too noisy, agents learn to confirm everything | Thresholds per app; reasons recorded and listed; repo content never pre-approvable; skill says reject repo files; tune from real data in M5 |
| Size guard misses a regression below thresholds | Every result reports size and delta; the baseline only moves on accepted builds |
| The waiting process dies with its harness | The job is durable; `eve wait` replays; `eve pending` surfaces uncollected outcomes |
| Crash during delivery duplicates or misreports an upload | Upload intent, reconciliation window, duplicate = landed (§5.5); acceptance test in M1 |
| Builds compete with the user's own Xcode use | Eve-owned DerivedData and simulators; one job at a time |
| Token leak = code execution as the user | §14: few tokens, revocation, audit trail |
| Apple changes ASC states or devicectl JSON | Ported fixtures, tolerant parsing, unknown states surfaced, not guessed |
| Over-building | M0 spikes and a single vertical slice first; M7 only on demand; `eve run` useful from M1 |

## 18. Decisions

### Decided (2026-10-16)

1. **Name: Eve**, the one who takes the apple. Binary `eve`, module `github.com/self-deprecated/eve`,
   Tailscale Service `svc:eve`, config under `~/.config/eve`, data under `~/.local/share/eve`.
2. **Network publication: Tailscale Service `svc:eve`** on :443, as slipway does.
3. **Auto-login on Quartz: yes**, so Eve comes back after unattended reboots. macOS disables
   automatic login while FileVault is on (verified on Quartz with `sysadminctl -autologin
   status`), so this requires **turning FileVault off on Quartz** first. Trade-off for the user to
   accept at that step: Quartz's disk is no longer encrypted at rest, and after a reboot the login
   keychain (with the Xcode account and signing identities) unlocks without anyone present.
   Physical security of the Mac Mini becomes the control. Operator steps: disable FileVault
   (`fdesetup disable`, wait for decryption), then enable auto-login for `jmo` (System Settings or
   `sysadminctl -autologin set`), then verify a cold reboot brings `eve serve` up.
4. **Human channel: agents first.** Eve is a tool for agents; `needs_human` goes to the requesting
   agent, which relays it. An optional human webhook (e.g. a GrokBot URL) gets one-line copies of
   `needs_human`, `waiting_for_device` and exhausted deliveries (§8.1a).
5. **Size guard** on source uploads and app bundles, with agent confirmation (§6.7).

6. **Every app is internal-only** (`testFlightInternalTestingOnly=true`), Lineage included.
   Checked in App Store Connect on 2026-10-16: Lineage, Driver, ScreenGate, BodyDiff, Barbican and
   Quoth have only an internal group and a never-submitted 1.0. Agent Tick is live on the App Store
   with an external group, which is why internal-only is the default and must be set explicitly per
   app to change.
7. **The per-repo upload scripts are retired once Eve works** (end of M4); until then they stay as
   the fallback.
8. **The human webhook is configuration** (`notify.human` in `server.yml`), supplied by the user.
9. **Eve is installed through `mono-nix`** (`hosts/quartz`, nix-darwin): the flake exports the
   package and a darwin module, `services.eve`, that writes `server.yml` from Nix settings
   (secrets as file paths), installs the LaunchAgent (`launchd.user.agents.eve`, Aqua), and puts
   the `eve` CLI and the agent skill on Quartz and Lattice. `eve agent install` remains only for
   non-Nix machines.

10. **Expo apps build through eve's own pipeline** (2026-10-23), not EAS. An Expo app is an Xcode
    workspace that doesn't exist until `expo prebuild` and `pod install` generate it, so eve.yml
    can name an `.xcworkspace`, `pre:` generates it, and eve looks for it only after `pre:`.
    Everything after that (build numbers, the archive check, signing, the size guard, delivery,
    devices) is unchanged. The build Mac supplies Node and CocoaPods through `path` in
    server.yml, appended after Apple's directories: the tools are the host's business, as Xcode
    is, and Xcode's script phases (Metro, Hermes, Expo's config) find `node` there too. The
    alternatives:
    - *`eve submit exec` running prebuild, pod install and xcodebuild:* exec has no build
      numbers, archive check, size guard, upload reconciliation or device handling. It would
      rebuild eve inside a script.
    - *Committing a prebuilt `ios/`:* the generated project drifts from `app.json` and the
      config plugins, and Pods and node_modules paths are machine-specific. It is what Expo's
      Continuous Native Generation exists to avoid.
    - *EAS local builds on the build Mac (`eas build --local`):* fastlane, an Expo account and
      EAS credentials on top of eve's own signing. It also yields an IPA that eve would still
      have to upload and follow. Uploading through Expo remains possible for an app that needs
      it, outside eve.

    Repositories own what makes their generated project shippable, as they own a native project:
    `ios.appleTeamId`, `ios.buildNumber: "$(CURRENT_PROJECT_VERSION)"` (the archive check
    refuses a literal number), and Podfile fixes their dependencies need.

Also in the account and candidates for later onboarding: Barbican, Quoth, Agent Tick.

## 19. Review log

### v3 → v4 (user decision, 2026-10-16)

- Dropped T3 delivery (the MCP/OAuth client, `eve t3 login`, `--notify-t3`, the relay idea). Each
  machine runs its own T3 and Quartz cannot reach Lattice's; more fundamentally, waiting is free,
  so agents follow jobs with one long `eve wait` that reconnects through restarts, with
  `--events` for per-milestone wake-ups and `eve pending` as the safety net. Webhooks remain only
  for optional integrations (the human hook).
- Found in the live restart test and fixed: a server shutdown cancelled the running job; now
  only `eve cancel` cancels, and shutdown leaves the job for restart recovery.
- Reviewed by GPT-6.1 Sol ("request changes"); all findings fixed:

| Finding | Severity | Resolution |
|---|---|---|
| A new `eve wait` after `eve confirm` replayed the old pause and stopped (exit 75 without a timeout) | blocker | A pause/terminal event is checked against the job's current state; if the job moved on, the wait continues from that event |
| Shutdown could still persist a failure through helpers (DeveloperDir, version, BundleVersions) | blocker | One guard in the job context: no terminal transition while shutting down unless a user cancelled |
| Cancelling a watched (processing) job was resumed by the next watcher; cancel/settle race | major | Per-run lock with `settled`; watchers record a user cancel; parked jobs without a runner are cancelled directly |
| `eve pending` used the current server for every entry; a 404 silently dropped jobs, even with `--peek` | major | Entries keyed by server + job; other servers reported, 404s reported (and dropped unless `--peek`) |
| Outcomes were marked collected before they were printed; one lookup error hid the rest | major | Print first, then collect; per-entry errors |
| `--timeout` did not bound the command (detached 60 s fetches) | major | Final fetch within the caller's deadline; on timeout the last seen state is returned |
| Hub publication order could differ from commit order, losing an event on the stream | major | The SSE handler treats hub messages as wake-ups and drains events in order from SQLite |
| The idempotency key was only printed after a successful submit | major | Key printed and recorded (ledger intent) before the POST |
| Ledger durability and eviction of uncollected entries | minor | fsync of file and directory; only collected entries are evicted |
| Unbounded events-mode result line; skill gaps; leftover T3 docs | minor | Result line capped at 6 KB; concrete Monitor invocation and exit-78 guidance in the skill; docs cleaned |

### v2 → v3 (user decisions)

- Renamed Drydock → **Eve**.
- Added the size guard (§6.7): client-side source check before upload, bundle check between
  archive and delivery, `awaiting_confirmation` with agent confirmation, baselines, exit 76, new
  CLI/API, skill rules, tests and an M1 acceptance case.
- Decided `svc:eve`, auto-login (with the FileVault consequence, verified on Quartz), and an
  agents-first notification model with an optional human webhook; dropped ntfy and the human-channel spike.

### v1 → v2 (reviews by Fable 5.1 and Astra)

Both reviewers: "revise; the architecture is sound". Resolutions:

| Finding | By | Resolution |
|---|---|---|
| T3 webhook model wrong: one URL per task, thread-bound, needs T3 Connect; static `notify.t3.url` can't route | Fable, Astra (blocker) | Per-job `--notify-url`; skill creates and deletes the task; M0 spike incl. local-endpoint alternative (§8) |
| Background `wait` can't meet the restart-durability criterion | Fable, Astra (blocker) | Webhook is the default in T3; `wait` documented as the weaker fallback (§8.2) |
| Recovery re-runs export, but `destination=upload` uploads during "export"; ASC lag; 90189 misclassified as allocator bug | Fable, Astra (blocker) | Single `delivering` phase, persisted upload intent, 10-min reconciliation via `builds` + `buildUploads`, duplicate = landed (§5.5, §6.3) |
| Token/app scopes and `allowExec` are not a security boundary; build phases run as the user | Astra (blocker), Fable | Honest trust model (§14); scopes demoted to conveniences |
| `Tailscale-User-Login` forgeable via loopback | Fable, Astra | Audit only; tokens are the only authorization (§4.2) |
| Tailnet ACL admits only 443/22; :8443 wouldn't work | Astra (verified) | `svc:eve` Tailscale Service, or an ACL grant (§4.2, §18) |
| Orphaned xcodebuild after a server crash | Fable | Process groups, stored pgid, kill before recovery (§4.1) |
| 10-min derived idempotency key returns dead `needs_human` jobs | Fable, Astra | Client-generated key; implicit dedup only against live jobs (§5.4) |
| ASC states incomplete (`FAILED`, `MISSING_EXPORT_COMPLIANCE`, `PROCESSING_EXCEPTION`, `IN_EXPORT_COMPLIANCE_REVIEW`, `EXPIRED`); `timed_out` both terminal and watched | Fable, Astra | Ported mapping (§6.3); wait timeout separated from job state; durable deadline (§5.2) |
| Allocator coordinates only itself | Astra | Shared lock with `run`, ASC floor, validated overrides, archive version check (§6.3) |
| Aqua ≠ signing guarantee; `authrestart` doesn't restore a session | Astra, Fable | Signing spike in M0; doctor checks; reboot behaviour stated (§4.1) |
| Device acceptance impossible (build after unlock); relock during build | Astra | Build first, re-check before install/launch, "resumes within 10 s" (§6.4, M2) |
| Scope before proof | Astra, Fable | M0 spikes, M1 single durable TestFlight slice; `--ref`, `app init`, resource locks, `logs --follow`, per-verb scopes cut to M7/removed |
| `exec`: defer (Astra) vs. keep, it retires `gui-run.sh` (Fable) | split | Kept, moved to M3 after the core path; no extra trust claimed |
| Lineage's `check-ios.sh` sets `DEVELOPER_DIR` from xcode-select and uses fresh simulators; `LANG` needed | Astra, Fable (verified) | Child env and `check` changed (§4.1, §6.5) |
| ScreenGate defaults to api-key auth; Lineage exports with `uploadSymbols` and no internal-only flag | Fable (verified) | Per-app export options; ground truth corrected (§3, §7.2) |
| Secrets in build settings leak via `ps` and the xcodebuild header | Fable | `-xcconfig` file per job; redaction of served logs and artifacts (§6.2) |
| Manual signing route is unverified | Astra | Marked unverified; M7 starts by verifying it |
| Minor: SSE heartbeat; API row typo; client token can't use a login keychain on Lattice; no cheap Xcode-account probe | Fable | Fixed (§8.2, §11, §4.2, §6.8) |

## 20. Apple provisioning (client-side, 2026-11-01)

`eve apple` creates what an app needs on Apple's side from the machine running the CLI. The
build server isn't involved and there are no API endpoints for it: the team lives in the
server's config, the Apple ID session on the client.

**Why fastlane.** App Store Connect API keys can create neither app records nor APNs keys; only
an Apple ID web session can. eve doesn't reimplement Apple's web login (SRP, 2FA, cookies);
it embeds a Fastfile (`internal/apple/Fastfile`) and runs `fastlane <lane>` from a private
temporary directory, so fastlane must be on the client's PATH. The request goes in as JSON and
the lane writes a JSON result with an error kind eve maps to an exit code. fastlane runs with
`opt_out_usage`, `FASTLANE_SKIP_UPDATE_CHECK=1` and `FASTLANE_OPT_OUT_USAGE=1`.

**The session.** `eve apple login` is the only command that signs in. The password is asked for
in the terminal, or read with the Doppler CLI from `--password-doppler`
(`$EVE_APPLE_PASSWORD_DOPPLER`, `<project>/<config>/<SECRET>`) and handed to the login lane as
`EVE_APPLE_PASSWORD`, which the Fastfile deletes from its environment first and no other lane
gets. A restricted secret reads as empty with a personal login, so the user's own Doppler login
makes a read-only service token for that config, which lives a minute, reads the secret with it
(in `DOPPLER_TOKEN`, never argv) and revokes it. eve never stores it; Spaceship asks for the 2FA code in the terminal either way. Without a
terminal, login needs the password from Doppler, and the Fastfile replaces Spaceship's 2FA prompt
(`handle_two_step_or_factor`) with a `session` error, so an agent gets exit 78 instead of a prompt
nobody can answer; Apple skips 2FA while the machine is still trusted. Spaceship's cookie goes to
`~/.config/eve/apple/spaceship/<apple-id>/cookie` (`SPACESHIP_COOKIE_PATH`, 0700 directory,
0600 file) and the Apple ID to `apple/apple-id`. Every other lane builds Spaceship's portal and
App Store Connect clients from the cookie and checks it: `Spaceship::Portal.login` would ask for
a password even with a valid cookie, and eve never sends Apple a password non-interactively. An
expired or missing session ends `needs_human` (exit 78, `human.action: apple_login`, "run
`eve apple login`"); a network failure, which Spaceship can't tell from an expired session, is
told apart and ends `unavailable` (69). Exit codes otherwise: 64 usage (including a `--like`
or `--topic` bundle id that doesn't exist), 65 Apple refused (a taken app name, a rejected key
name), 1 anything else. The team is `--team`, `$EVE_APPLE_TEAM`, or the account's only team.

**`eve apple app create`** creates, in order and only what's missing: the app group
`group.<bundle-id>`, the bundle id with its capabilities and group association, the App Store
Connect record, each `<bundle-id>.<extension>`, then (with `--group`) the internal TestFlight
group with `hasAccessToAllBuilds`, and `--tester` in it: the app's tester record is linked to the
group, anyone else is created with the group, which Apple only accepts for a user on the team.
An external group by that name is a usage error, since eve only distributes to internal groups.
The record comes before the extensions, so a taken name stops the run before they exist; a new
record takes seconds to appear in listings, so the lane polls for up to 40 s. `--like` copies an existing app's capabilities (with settings)
and app-group use, and each same-suffix extension's. Over the web session capabilities are only
accepted as a PATCH on the bundle id (`update_capability`), and `capability_type` can be empty,
so the type is read from the capability id (`<bundleId>_<TYPE>`). `FAMILY_CONTROLS_DISTRIBUTION`
is an ordinary capability once the team has Apple's approval (a one-time request per team).
Rerunning changes nothing and says so; `--dry-run` lists what would change.

**`eve apple key create`** creates an APNs key (Apple's environments are `sandbox`, `prod` and
`all`; topic keys are single-environment and name portal app ids) and stores `APNS_KEY_P8`
(restricted), `APNS_KEY_ID` and `APPLE_TEAM_ID` with the Doppler CLI's own login, in each
`--doppler` config: `<project>/<config>`, or `<project>` for the configs `--env` implies
(sandbox: dev, production: prd, all: both). Doppler is checked first (missing projects are
created, configs must exist), so a key is only created when it can be stored. Values go on
stdin and Doppler's stdout is discarded. Apple serves a key's `.p8` exactly once, so the lane
writes it to a 0600 `O_EXCL` file in `$XDG_RUNTIME_DIR` (or the temp directory); eve deletes it
once every config has the key, and otherwise names it in the error.

## 21. Build and test scheduling (2026-11-28; steps 1, 2 and 6 and reuse built, the rest proposed)

**Status:** steps 1, 2 and 6 are built (test groups; workspaces, supersede and joining; incremental
builds), and so is step 5's exact reuse. Steps 3 and 4 are proposals. v1 was reviewed by Gemini 4 Neon and Fable 5.2 (§21.7); v2 took their findings and
the user's decisions (§21.6). It changes §5.4 (idempotency), §5.6 (one job at a time, later) and
§6.5 (`check`).

### 21.1 Evidence

From the server's events and test logs for the last 500 jobs (2026-11-22 to 11-28). Several agent
threads per app submit at once, from different worktrees with different changes, so a newer
submit of the same app does not make an older one redundant.

- **Waiting and running cost about the same, and the wait is mostly other jobs' UI tests.**
  Time spent `queued`: 22.9 h (Nov 26, 183 jobs), 24.3 h (Nov 27, 91 jobs), 17.9 h (Nov 28, 64
  jobs), a mean of 7.5–17 min per job and a worst case of 1 h 52 min. On Nov 27 the worker was
  busy 21.5 of 24 hours, a mean of 14 min per job.
- **UI tests are most of `check`.** keysoutloud (1,953 s): build ~90 s, 466 unit tests 38 s, 81
  UI tests 1,768 s. Driver (578 s): build ~2 min, 789 unit tests 15 s, 10 running UI tests 400 s.
  keysoutloud's check grew from ~60 s to ~32 min in four days as UI tests were added. eve
  could not select tests (before step 1): `TestArgs` had no `-testPlan`, `-only-testing` or
  `-skip-testing`, and `eve.yml` had only `check.test: true/false`. (Making keysoutloud's UI tests faster is tracked in
  that app.)
- **Every build is a full rebuild** (until step 6). `derived/<app>/<verb>/` is kept, but each job's source is
  unpacked at `jobs/<id>/src`, a new path, so all Swift files recompile (830 for keysoutloud,
  1,919 for Driver, Swift packages included). The extractor gives files the current time
  (`source/extract.go`), so unpacking over an existing tree would mark every file changed. Measured
  since, on a 493-file app (GitHub's `xcode-27` runner): 182 s that way, 9.8 s with the path and the
  unchanged files' times kept, 19.7 s with one file edited.
- **The live-job dedupe never runs.** `eve submit` always sends an idempotency key
  (`cli/submit.go`), and the `(app, verb, source_sha)` match in `store.CreateJob` only runs when
  there is none. Two agents submitting the same tree both build.
- Fixed costs per check: Simulator create and boot ~25–30 s; keysoutloud's preparation ~20 s.

Still to measure before sizing steps 3–6 (§21.4): queue wait p50/p90; busy time by verb, app and
phase; the share of checks that fail to compile, fail unit tests and fail UI tests; how many
queued jobs a newer submit from the same worktree would have replaced; how many shared a source
with a live or recent job; the Mac's free memory and disk during a build and during UI tests.

### 21.2 Goals

1. An agent learns "does it compile, do the unit tests pass" in minutes, not behind other
   agents' UI test runs.
2. A result never claims more than ran: tests run on exactly the tree that was built, and a
   reused result says so.
3. Agents can see what has already been built and tested, from which workspace and on which
   tree, and choose to rely on it.
4. No new risk to the host: no more memory pressure or UI test flakiness than today, and disk use
   stays bounded.
5. Old clients keep working, and never read a build-only result as "tested".

### 21.3 Design, in the order it would be built

**Step 1: test groups (built).** `check.groups` in eve.yml names groups of tests; each is a test
plan and/or `only`/`skip` identifiers (`-testPlan`, `-only-testing:`, `-skip-testing:`). The
`default` group is required and always runs; `eve submit check --tests ui` (or `all`) adds named
groups. Groups run in order (default first) as separate `xcodebuild test` runs on the same
Simulator and DerivedData, so later ones build incrementally, and stop after the first that
fails; the result's `tests.groups` and `tests.notRun` say what ran. An app puts its unit tests in
`default` and its UI tests in a named group, so the usual check is build + unit tests
(keysoutloud: ~150 s instead of ~1,950 s). Without groups, behaviour is today's. This is the
largest single cut to both the queue and the run.

**Step 2: workspace identity, supersede, and the dedupe fix (built).**

- *Identity.* The client sends `source.workspace`: a random machine id kept in the client's
  config dir (not the host name, which changes between networks), plus the repo root after
  `filepath.EvalSymlinks`. `EVE_WORKSPACE` overrides it. The server keys workspaces on token
  name + id, and shows a label (branch, last path element) in results and `eve jobs`. An empty
  id (old clients) is never superseded.
- *Supersede `check` only.* A new `check` from a workspace cancels that workspace's older `check`
  of the same app that is still queued (and, after step 3, one waiting for or running its test
  phase), with `supersededBy: <new id>`; the cancel is guarded so a job that started meanwhile is
  left alone. `eve wait` on it ends 130 with the pointer. Never `exec`
  (a different command is not a newer version), never `testflight` or `device`, never another
  workspace's job, never a job another workspace has joined. `--no-supersede` for deliberate
  side-by-side runs.
- *Dedupe.* A check whose fingerprint (app, uploaded tree, test groups) matches a live check from
  another workspace joins it instead of queueing a second run, as §5.4 promises; the joined job
  is marked shared and gets a "joined by …" event. An identical resubmit from the *same*
  workspace is a deliberate rerun and is not joined. Reuse is on by default; eve.yml
  `check.reuse: false` turns it off for a repo, and `--reuse` / `--no-reuse` override both. A live
  job runs on the same server moments later, so the fingerprint needs no Xcode or runtime yet;
  step 5's finished-run reuse adds them.

**Step 3: one job, two phases (`building → built → testing`), on the existing single worker.**

- The build phase runs `xcodebuild build-for-testing` for the Simulator with `ARCHS=arm64`
  (a generic destination builds every architecture), after deleting old `*.xctestrun` files from
  DerivedData. It requires exactly one `.xctestrun` (one test plan), then APFS-clones
  `Build/Products/` into `jobs/<id>/products/` (0700), because the next build overwrites
  DerivedData. `.xctestrun` paths use `__TESTROOT__`, so the copy runs in place of the original.
- The job then parks in a new non-terminal state `built`. The worker takes `queued` jobs before
  `built` ones, so builds go first; a running test phase still holds the worker until it ends.
- The test phase runs `xcodebuild test-without-building -xctestrun …` on the warm Simulator, with
  its own `-derivedDataPath` and the app's secret values loaded for log redaction. Simulator
  lifecycle, results and failure classes are today's §6.5.
- `jobs/<id>/src` is kept until the test phase ends, because `#filePath` fixtures, snapshot
  reference images and `$(SRCROOT)` in scheme environment variables point into it. Since step 6 a
  check's source is `derived/<app>/check.work/src`, which the next job there replaces: a job parked
  in `built` must either hold that directory (`incremental.Tree`, whose lock outlives the slot) or
  move its tree out, at the cost of a full rebuild for the next job. Products are
  deleted when the job ends, not after 24 h.
- Products are stamped with the Xcode build; a test phase after an Xcode switch fails with a
  clear class rather than a confusing load error. Scheme Test pre/post-actions do not run with
  `-xctestrun`; an app that has them is refused with that reason.
- Recovery sends `testing` back to `built`, not to a rebuild. One job id means idempotency, the
  ledger, `eve pending`, `eve cancel`, webhooks, retention and old clients are unchanged: an old
  client keeps waiting until the job is terminal.
- `eve submit check --wait` still waits for the end. `--wait=build` returns when the job reaches
  `built` with exit 0 and outcome `built` (non-terminal); the ledger entry stays uncollected so
  `eve pending` reports the test outcome later. Needs an API level bump.
- Spike before building: run the split on both apps on the build Mac, compare `tests.total` and
  outcomes with `xcodebuild test`, and read the generated `.xctestrun` for absolute paths into
  DerivedData or `src` and for secret values.

**Step 4: a concurrent test lane (only after measuring).** *Replaced by slots (§5.6, 4 December
2026): whole jobs run side by side, with the phone one job at a time; the notes below are kept
for the memory measurement it still calls for.* A second goroutine takes `built` jobs
while the first takes `queued` ones, so a build no longer waits for a test phase. Before enabling
it: run keysoutloud's UI tests beside a looping Driver build and compare duration and flakiness
with an idle Mac, and watch memory (this Mac has run out of memory during a Simulator's first
boot). Requirements if it goes ahead:

- `exec` takes both lanes (repo scripts drive Simulators and may use `booted`, `shutdown all`
  or `erase`) unless an app opts it into one.
- `device`'s wait for a locked phone (up to 10 min on the worker today) parks off the lane, like
  `processing`, so it can't stall builds.
- Locks are taken in a fixed order (build, then test); `eve run` takes only the lanes its verb
  needs; `Recover` takes both. The Simulator sweep runs on the test lane and its invariant
  ("nothing is using an eve Simulator while the sweep holds the lock") is restated for lanes;
  the sweep's and the prune's bookkeeping (`chore`) moves to one coordinator goroutine.
- Build compile parallelism is capped while a test phase runs if the measurement calls for it.
- One test lane only: a second UI-testing Simulator beside a build is not worth the memory risk,
  and with step 1 there should be little queue left.

**Step 5: reuse and information for agents (built).**

- *Fingerprint.* Tree hash + Xcode build + Simulator runtime + a digest of the server's config
  and secret values for the app + eve version + test plan. The source sha alone leaves out
  inputs that change results.
- *Exact reuse.* A `check` whose fingerprint matches a whole check (build and tests) that
  succeeded in the last 24 h ends straight away with `reused: <job id>`, and the result says the
  tests were not rerun. The same setting and flags as step 2 decide (on by default);
  same-workspace resubmits are reruns.
- *As built* (`pipeline/reuse.go`). The server decides while it creates the job, which then ends
  without ever waiting in the queue, so no input can change in between. Inputs are the uploaded
  tree and requested test groups, eve's version, all of server.yml, the app's secret values, the
  selected Xcode's path and build, and the Simulator runtime's build and device type. They are
  read before the run, again after it (a change meanwhile means the pass is not remembered), and
  again at the submit. The look after the run can take seconds, so it happens once the job has
  given up its slot; until it is done the pass can't be reused, and an identical check runs.
  Anything unreadable, or an eve build without a revision, means no reuse.
- *Whole check* means that tests ran in every requested group and none failed. A build-only check
  is never reused. An identical check that does not pass, for any reason, drops the earlier pass.
- *Same workspace* means any workspace that has already submitted this tree and selection, not
  only the one whose run passed; so an agent that got a reused result can simply submit again.
- *Kept in memory only.* No schema change, and no digest of a secret on disk (they are keyed with
  a random per-process key). A server restart forgets every pass; an eve update is one anyway.
  The 24 h count from the original run's end, by wall and monotonic clock both, and a reused
  result is never itself reused. The original's test log must still exist.
- *Result.* A new job, `succeeded`, with `reused` and a `reused` note, and without `tests`, so an
  older client shows the note and no counts. No API level bump: neither side needs the other's.
- *Not covered:* what `pre` commands fetch, and tools on server.yml's `path` changed in place.
- *Recent runs from other workspaces: cut* (§21.6, decision 2). Only an exact fingerprint
  match is ever reused.

**Step 6: incremental builds (built, December 2026; §5.6).** The spike (Xcode 27.0, 493 Swift files)
found that a fixed real path and unchanged times for unchanged files are both needed, and enough:
`secrets.xcconfig`, `TMPDIR` and the XcodeGen output may change from job to job without anything being
compiled again (a new `TMPDIR` costs other time: §5.6 item 7). It ruled out:

- *Xcode's compilation caching:* 40 s for the same tree and 107 s after one edit, against 10 and 20,
  with gigabytes of cache; and the prefix mapping it needs breaks `#filePath`.
- *Syncing the new source into the old tree:* no faster than a new tree with the old times, and a
  crash or a leftover generated file could pass for source.
- *Trusting the times the source came with:* other contents with the same size and time gave a
  passing build of the old code.

It makes builds faster, not tests: a check that is mostly UI tests gains little.

### 21.4 Before building

1. Gather the missing numbers in §21.1 from `eve.db` and the logs.
2. Spike step 3's split on both apps on the build Mac.
3. Grep both apps' tests and schemes for `#filePath`, snapshot tests and `$(SRCROOT)` in test
   environment variables, and the `exec` scripts for `booted`, `shutdown all` and `erase`.

### 21.5 Order of work

Steps 1, 2 and 6 and step 5's exact reuse are done. Next: step 3 behind the spike. Step 4 only if
the numbers after steps 1–3 still call for it.

### 21.6 Decisions (user, 2026-11-28)

1. **Check scope.** Each repo's eve.yml defines its test groups; `default` always runs, and named
   groups run on demand per submit.
2. **Recent runs from other workspaces: cut** (Fable's view), so agents never cite another tree's
   pass. Only exact fingerprint matches are reused.
3. **Reuse is on by default.** eve.yml sets a repo's default (`check.reuse`), and `--reuse` /
   `--no-reuse` override it per submit.

### 21.7 Review log

**v1 → v2 (reviews by Gemini 4 Neon and Fable 5.2, 2026-11-28).** Both: two job ids per check
would make `eve wait`, `eve pending`, webhooks, cancel, retention and old clients treat a
finished build as a passed check, so v2 uses one job with a parked `built` state. Both: reuse
keyed on the source sha alone could report a pass for a different Xcode, runtime or config, and
a build-only success; v2 uses a full fingerprint, whole-check success, a 24 h cap and
`--no-reuse`. Both: the live-job dedupe never runs; v2 fixes it. Both: test selection is the
simplest large win and comes first. Both: a build beside UI tests is unmeasured on a Mac that has
already run out of memory; v2 runs the phases on one worker first and gates the concurrent lane
on a measurement, with `exec` exclusive and the phone wait parked. Both: the incremental slot
sync has traps (generated files, per-job paths, `#filePath`, reading a slot under a running test);
v2 defers it behind a spike and starts with one slot. Neon: `recent` with 60 paths breaks the
result cap and goes stale; v2 computes it at create time with five paths. Neon: use a random
machine id, not the host name. Fable: `ARCHS=arm64`, one `.xctestrun`, Test pre/post-actions,
APFS clone, products deleted at job end, keep `src` until tests end; supersede `check` only,
including its test phase. Fable corrected v1's mtime claim (the extractor sets the current
time) and its "the queue is the largest wait" (wait and run are about equal; the wait is other
jobs' UI tests). Not taken: Neon's aging of priorities (Fable: fixed verb priority is enough).
