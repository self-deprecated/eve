"""Runs the traced eve and the bare commands on this Mac. argv: eve binary, part, minutes."""
import base64, gzip, json, os, re, shutil, subprocess, sys, threading, time
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import app
EVE, PART, LIMIT = sys.argv[1], sys.argv[2], float(sys.argv[3]) * 60
H = os.path.expanduser("~"); R = H + "/eve-trace"; DATA = R + "/data"; CONF = R + "/conf/server.yml"; TRACE = R + "/trace.jsonl"
T0 = time.time(); ROWS = []; os.makedirs(R + "/logs", exist_ok=True)
APPS = ["demo", "second", "third", "fourth"]
def left(): return LIMIT - (time.time() - T0)
def say(*a): print(f"[{time.time()-T0:6.0f}]", *a, flush=True)
def sh(c, cwd=None, show=True):
    r = subprocess.run(c, shell=True, cwd=cwd, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True, errors="replace")
    if show: say("$", c[:120], f"-> {r.returncode}\n" + r.stdout[-1500:])
    return r.stdout
def row(who, name, t0, t1, rc, job="", **kw):
    d = dict(src="harness", kind="row", who=who, name=name, t0=t0, t1=t1, rc=rc, job=job, load=os.getloadavg()[0], **kw)
    ROWS.append(d); open(TRACE, "a").write(json.dumps(d) + "\n")
    say(f"{who:6} | {name} | {t1-t0:.2f} s | rc {rc} | {job} | load {d['load']:.1f}", kw or "")
def compiled(p):
    s = open(p, errors="replace").read() if os.path.exists(p) else ""
    return len(re.findall(r"^SwiftCompile normal \S+ [~/].*?\.swift \(in target", s, re.M))
def joblog(j, *names): return max([compiled(f"{DATA}/jobs/{j}/logs/{n}.log") for n in names] or [0])
SERVER = None
def serve(proto=""):
    global SERVER
    SERVER = subprocess.Popen([EVE, "--config", CONF, "serve"], env=dict(os.environ, EVE_TRACE=TRACE, EVE_PROTO=proto, EVE_CONFIG_DIR=R + "/conf"), stdout=open(R + "/server.log", "a"), stderr=subprocess.STDOUT)
    for _ in range(600):
        if subprocess.run("curl -s -o /dev/null http://127.0.0.1:4790/v1/version", shell=True).returncode == 0: return
        time.sleep(0.05)
def stop(): SERVER.terminate(); SERVER.wait()
def eve(name, cwd, verb, *args, want=0, show=True):
    env = dict(os.environ, EVE_TRACE=TRACE, EVE_CONFIG_DIR=R + "/conf", EVE_DATA_DIR=DATA)
    t0 = time.time()
    r = subprocess.run([EVE, "submit", verb, "--wait", *args], cwd=cwd, env=env, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True, errors="replace")
    t1 = time.time(); j = (re.findall(r"\bj_\w+", r.stdout) or ["?"])[0]
    row("eve", name, t0, t1, r.returncode, j, compiled=joblog(j, "build", "test", "archive"))
    if (r.returncode == 0) != (want == 0) or show == "all": say("OUTPUT", r.stdout[-3500:])
    return j
SIGN = "CODE_SIGN_IDENTITY=- CODE_SIGN_STYLE=Manual DEVELOPMENT_TEAM= PROVISIONING_PROFILE_SPECIFIER="
MARKS = ["Command line", "Resolve Package Graph", "Resolved source", "Prepare packages", "CreateBuildRequest", "CreateBuildDescription", "Build description signature", "ClangStatCache", "** "]
def bare(name, cwd, cmd, want=0, env=None):
    """What a person types in the open project."""
    log = f"{R}/logs/{len(ROWS):03d}.log"
    e = dict(os.environ, NSUnbufferedIO="YES", LANG="en_US.UTF-8", **(env or {}))
    t0 = time.time(); r = subprocess.Popen(cmd, shell=True, cwd=cwd, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, env=e, text=True, errors="replace"); marks = {}
    with open(log, "w") as f:
        for l in r.stdout:
            f.write(l); k = next((k for k in MARKS if l.startswith(k)), None)
            if k and k not in marks: marks[k] = round(time.time() - t0, 2)
    r.wait(); t1 = time.time()
    row("person", name, t0, t1, r.returncode, compiled=compiled(log), marks=marks)
    if (r.returncode == 0) != (want == 0): say("OUTPUT", open(log, errors="replace").read()[-3500:])
def build(dd="dd"): return f"xcodebuild build -project Demo.xcodeproj -scheme Demo -configuration Debug -destination 'generic/platform=iOS Simulator' ARCHS=arm64 -derivedDataPath {R}/{dd} {SIGN}"
def test(dev, extra=""): return f"rm -rf {R}/T.xcresult; xcodebuild test -project Demo.xcodeproj -scheme Demo -configuration Debug -destination 'platform=iOS Simulator,id={dev}' -parallel-testing-enabled NO -collect-test-diagnostics never -resultBundlePath {R}/T.xcresult -derivedDataPath {R}/dd {extra} {SIGN}"
def checkout(name, a="demo"):
    d = f"{R}/{name}"; app.generate(d, a, "dev.example." + a.title())
    sh("git init -q && git add -A && git -c user.name=t -c user.email=t@example.invalid commit -qm x", d, False); return d
XG = f"{DATA}/tools/xcodegen-2.46.0/xcodegen/bin/xcodegen"
def person():
    d = checkout("person"); sh(f"{XG} generate --quiet && scripts/pre.sh", d); return d
def settle(limit=180):
    t = time.time(); c = []
    while time.time() - t < limit:
        o = sh("top -l 2 -n 0 -s 5 | grep 'CPU usage' | tail -1", show=False); m = re.search(r"([\d.]+)% idle", o); c.append(int(100 - float(m[1])) if m else -1)
        if len(c) > 1 and max(c[-2:]) < 30: break
    say(f"settle {time.time()-t:.0f} s, cpu% {c}")
def booted(): return re.findall(r"\(([0-9A-F-]{36})\) \(Booted\)", sh("xcrun simctl list devices booted", show=False))
def times(n, *fs):
    for i in range(n):
        for f in fs:
            if left() < 90: say("deadline: skipped"); return
            f(i)
def finish():
    try: stop()
    except Exception as e: say(e)
    print("=== TABLE"); seen = {}
    for r in ROWS: seen.setdefault((r["who"], r["name"]), []).append(r["t1"] - r["t0"])
    for (w, n), v in seen.items(): s = sorted(v); print(f"{w} | {n} | n={len(s)} | median {s[len(s)//2]:.2f} | {s[0]:.2f}-{s[-1]:.2f}")
    print(sh(f"tail -30 {R}/server.log", show=False)); b = base64.b64encode(gzip.compress(open(TRACE, "rb").read(), 9)).decode()
    print("=== TRACE"); [print("T:" + b[i:i+4000]) for i in range(0, len(b), 4000)]; print("=== END", flush=True)

EXTRA = {}
def part_check():
    A, B = checkout("A"), checkout("B"); serve()
    eve("cold: first job ever, no tests", A, "check"); P = person()
    bare("cold: first build, packages cached", P, build())
    settle(60); n = [0]
    times(4, lambda i: eve("same tree, no tests", A, "check"), lambda i: bare("same tree, no tests", P, build()))
    def ed(d, k): app.edit(d, k)
    times(3, lambda i: (ed(A, i + 1), eve("one-line edit, no tests", A, "check")), lambda i: (ed(P, i + 1), bare("one-line edit, no tests", P, build())))
    def err(f, d, i, *a):
        good = app.broken(d, i); f("compile error", d, *a, want=1); app.w(d + "/FeatureB/FeatureB010.swift", good); app.edit(d, 50 + i); f("fix after compile error", d, *a)
    times(3, lambda i: err(eve, A, i, "check"), lambda i: err(bare, P, i, build()))
    times(4, lambda i: eve("exec trivial script", A, "exec", "--", "scripts/hello.sh"), lambda i: bare("exec trivial script", P, "scripts/hello.sh"))
    def restart(i): stop(); serve(); eve("same tree after a server restart", A, "check")
    times(3, restart)
    def both(name):
        ts = [threading.Thread(target=eve, args=(name + ", checkout " + x, d, "check", "--no-reuse")) for x, d in (("A", A), ("B", B))]; [t.start() for t in ts]; [t.join() for t in ts]
    app.edit(B, 77)
    if left() > 500: both("two at once, second slot cold")
    times(3, lambda i: both("two at once, both slots warm"))
    if left() > 330:
        for p in __import__("glob").glob(f"{DATA}/derived/demo/check.work/state.json"):
            s = json.load(open(p)); s["cleanAt"] = "2026-01-01T00:00:00Z"; json.dump(s, open(p, "w"))
        eve("same tree after the daily clean", A, "check")

def part_tests():
    A = checkout("A"); T = "check: {test: true}\n"; app.eveyml(A, "demo", T); serve()
    eve("cold: first job ever, 50 unit tests", A, "check"); P = person(); d = booted(); say("booted", d)
    for x in d: sh(f"xcrun simctl spawn {x} launchctl disable system/com.apple.apsd; xcrun simctl spawn {x} launchctl bootout system/com.apple.apsd")
    dev = d[0]; bare("cold: first test, packages cached, device booted", P, test(dev)); settle(150)
    times(4, lambda i: eve("same tree, unit tests", A, "check"), lambda i: bare("same tree, unit tests", P, test(dev)))
    times(3, lambda i: (app.edit(A, i + 1), eve("one-line edit, unit tests", A, "check")), lambda i: (app.edit(P, i + 1), bare("one-line edit, unit tests", P, test(dev))))
    one = " ".join(f"-only-testing:DemoTests/Unit{k}Tests" for k in range(5))
    app.eveyml(A, "demo", "check:\n  test: true\n  groups:\n    default: {only: [DemoTests/Unit0Tests, DemoTests/Unit1Tests, DemoTests/Unit2Tests]}\n    more: {only: [DemoTests/Unit3Tests, DemoTests/Unit4Tests]}\n")
    times(4, lambda i: eve("same tree, two test groups", A, "check", "--tests", "more"), lambda i: bare("same tree, two test groups", P, test(dev, one)))
    app.eveyml(A, "demo", T)
    def reboot(i): sh(f"xcrun simctl shutdown {dev}", show=False); settle(30); eve("unit tests, warm Simulator was shut down", A, "check")
    times(3, reboot)

def part_causes():
    """A bare no-op build, then with one thing at a time done as eve does it for every job."""
    A = checkout("A"); serve(); eve("exec, to install XcodeGen", A, "exec", "--", "scripts/hello.sh"); P = person()
    bare("cold: first build", P, build()); settle(120); n = [0]
    RES = "Demo.xcodeproj/project.xcworkspace/xcshareddata/swiftpm"; say(sh(f"ls -la {RES}; cat {RES}/Package.resolved", P))
    regen = f"rm -rf Demo.xcodeproj; {XG} generate --quiet"
    keep = f"cp -Rp {RES} {R}/res; {regen}; mkdir -p {RES}; cp -p {R}/res/* {RES}/; rm -rf {R}/res"
    def v(name, pre="true", extra="", tmp=False):
        def f(i):
            n[0] += 1; env = {}; sh(pre, P, False)
            if tmp: t = f"{R}/tmp{n[0]}"; os.makedirs(t); env["TMPDIR"] = t
            bare(name, P, build() + " " + extra.replace("N", str(n[0])), env=env)
        return f
    times(4, v("no-op: bare"), v("no-op: new TMPDIR", tmp=True), v("no-op: EVE_JOB changes", extra="EVE_JOB=jN"), v("no-op: project regenerated, Package.resolved kept", keep),
        v("no-op: project regenerated, no Package.resolved", regen), v("no-op: all three, as eve", regen, "EVE_JOB=jN", True),
        v("no-op: bare, -skipPackageUpdates", extra="-skipPackageUpdates"), v("no-op: as eve but Package.resolved kept", keep, "EVE_JOB=jN", True))
    stop(); serve(); eve("eve's first check", A, "check"); settle(60)
    def e(name, proto):
        def f(i): stop(); serve(proto); eve(name, A, "check")
        return f
    eve("eve, saves its pins", A, "check"); stop(); serve("resolved"); eve("eve, saves its pins", A, "check")
    times(4, e("eve no-op: as it is", ""), e("eve no-op: keeps Package.resolved", "resolved"), e("eve no-op: one TMPDIR per slot", "tmp"), e("eve no-op: no EVE_JOB", "job"), e("eve no-op: all three", "resolved,tmp,job"))

def part_sim():
    """Checks with tests: a new device, the same one once settled, and two groups in one or two xcodebuilds."""
    A = checkout("A"); serve(); eve("first job ever, no tests", A, "check"); app.eveyml(A, "demo", "check: {test: true}\n"); settle(60)
    eve("first check with tests: new device in the job, app already built", A, "check"); P = person()
    def one(d): sh(f"xcrun simctl spawn {d} launchctl disable system/com.apple.apsd; xcrun simctl spawn {d} launchctl bootout system/com.apple.apsd", show=False)
    [one(d) for d in booted()]; settle(200); eve("warm device, settled", A, "check")
    dev = booted()[0]
    bare("person: first test", P, test(dev)); settle(60)
    g = lambda *k: " ".join(f"-only-testing:DemoTests/Unit{x}Tests" for x in k)
    times(3, lambda i: bare("two groups: two xcodebuilds", P, test(dev, g(0, 1, 2)) + "; " + test(dev, g(3, 4))), lambda i: bare("two groups: one xcodebuild", P, test(dev, g(0, 1, 2, 3, 4))))
    def new(i):
        if left() < 720: say("deadline: skipped"); return
        for d in booted(): sh(f"xcrun simctl shutdown {d}; xcrun simctl delete {d}", show=False)
        settle(60); eve("device gone (idle 6 h, 50 checks, odd failure): new one in the job", A, "check"); [one(d) for d in booted()]
        settle(200); eve("same device, booted and settled beforehand", A, "check"); eve("and again", A, "check")
    times(2, new)

def part_smoke():
    A = checkout("A"); serve(); eve("smoke", A, "exec", "--", "scripts/hello.sh", want=1); bare("smoke", A, "scripts/hello.sh")

def part_release():
    A = checkout("A"); serve()
    eve("cold: first testflight ever", A, "testflight", want=1, show="all"); P = person()
    arch = f"rm -rf {R}/P.xcarchive; xcodebuild archive -project Demo.xcodeproj -scheme Demo -configuration Release -destination generic/platform=iOS -archivePath {R}/P.xcarchive -derivedDataPath {R}/ddr CURRENT_PROJECT_VERSION=1"
    bare("cold: first archive, packages cached", P, arch); settle(60)
    times(3, lambda i: eve("testflight, same tree", A, "testflight", want=1), lambda i: bare("testflight, same tree", P, arch))
    times(2, lambda i: (app.edit(A, i + 1), eve("testflight, one-line edit", A, "testflight", want=1)), lambda i: (app.edit(P, i + 1), bare("testflight, one-line edit", P, arch)))
    for a in APPS:
        if left() < 330: say("deadline: skipped", a); break
        eve("first check of an app: " + a, checkout("C" + a, a), "check")

app_yml = "".join(f"  {a}: {{bundleId: dev.example.{a.title()}, allowExec: true}}\n" for a in APPS)
app.w(CONF, f"team: ABCDE12345\ndataDir: {DATA}\napps:\n{app_yml}")
sh("sysctl -n hw.ncpu hw.memsize machdep.cpu.brand_string; sw_vers -productVersion; xcodebuild -version; xcode-select -p; uptime")
if PART == "tests": sh("time xcrun simctl list runtimes available")
try: globals()["part_" + PART]()
finally: finish()
