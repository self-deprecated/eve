import atexit, json, os, plistlib, glob, re, shutil, statistics as st, subprocess as sp, sys, threading, time
W, SRC = sys.argv[1], sys.argv[2]
PLAN = []            # variants, run in order in every round
ROUNDS, DEADLINE = int(sys.argv[4]), time.time() + 60 * float(sys.argv[5])
DD, OUT = W + "/dd", W + "/out"
os.makedirs(OUT, exist_ok=True)
ENV = {"HOME": os.environ["HOME"], "USER": os.environ["USER"], "LOGNAME": os.environ["USER"], "LANG": "en_US.UTF-8",
       "TMPDIR": os.environ.get("TMPDIR", "/tmp"), "PATH": "/usr/bin:/bin:/usr/sbin:/sbin"}
ADHOC = ["CODE_SIGN_IDENTITY=-", "CODE_SIGN_STYLE=Manual", "DEVELOPMENT_TEAM=", "PROVISIONING_PROFILE_SPECIFIER="]
XB, UI, UNIT = "/usr/bin/xcodebuild", "-only-testing:BenchUITests", "-only-testing:BenchTests"
ROT = True; QUIET = False
rows, seq = {}, [0]
def say(*a, **k): print(*a, flush=True, **k)

# ---- machine sampler: CPU (iostat) and memory (vm_stat), every 2 s
cpu, mem = [], []
def follow(cmd, fn):
    p = sp.Popen(cmd, stdout=sp.PIPE, stderr=sp.DEVNULL, text=True); atexit.register(p.kill)
    for l in p.stdout:
        try: fn(l.split())
        except (ValueError, IndexError): pass
def on_cpu(f): us, sy, idle = map(float, f[:3]); cpu.append((time.time(), 100 - idle))
PAGE = os.sysconf("SC_PAGE_SIZE")
def vm():
    while True:
        t = sp.run(["vm_stat"], capture_output=True, text=True).stdout
        g = lambda k: int(re.search(k + r":\s+(\d+)", t).group(1)) * PAGE / 1e9
        s = sp.run(["sysctl", "-n", "vm.swapusage"], capture_output=True, text=True).stdout
        mem.append((time.time(), g("Anonymous pages") + g("Pages wired down") + g("Pages occupied by compressor"), float(re.search(r"used = ([\d.]+)M", s).group(1)) / 1e3))
        time.sleep(2)
threading.Thread(target=follow, args=(["iostat", "-n", "0", "-w", "2"], on_cpu), daemon=True).start()
threading.Thread(target=vm, daemon=True).start()
procs = []
def ps():
    while True:
        o = sp.run(["ps", "-Aro", "pcpu=,comm="], capture_output=True, text=True).stdout.splitlines()[:25]; d = {}
        for l in o:
            c, n = l.split(None, 1); n = n.split("/")[-1][:28]; d[n] = d.get(n, 0) + float(c)
        procs.append((time.time(), d)); time.sleep(5)
threading.Thread(target=ps, daemon=True).start()
def top(a, b):
    ds = [d for t, d in procs if a <= t <= b]; tot = {}
    for d in ds:
        for k, v in d.items(): tot[k] = tot.get(k, 0) + v / len(ds)
    return ", ".join(f"{k} {v:.0f}%" for k, v in sorted(tot.items(), key=lambda x: -x[1])[:9])
def settle(limit=240):   # until a 20 s window is mostly idle
    t = time.time(); curve = []
    while time.time() - t < limit:
        time.sleep(10); c = [v for x, v in cpu if x > time.time() - 20]; m = round(st.mean(c)) if c else 100; curve.append(m)
        if m < 35 and len(curve) > 1: break
    say(f"SETTLE {time.time() - t:.0f}s, cpu% every 10 s: {curve}; top: {top(t, time.time())}")
def machine(a, b):
    c = [v for t, v in cpu if a <= t <= b + 1]; m = [(u, s) for t, u, s in mem if a <= t <= b + 1]
    return {"cpu%": round(st.mean(c)) if c else None, "memGB": round(max(u for u, _ in m), 1) if m else None, "swapGB": round(max(s for _, s in m), 2) if m else None}

# ---- commands
def timed(name, args, quiet=False, inp=None):
    t = time.time(); r = sp.run(args, env=ENV, capture_output=True, input=inp); d = time.time() - t
    rows.setdefault(name, []).append({"wall": round(d, 2), "rc": r.returncode})
    if not quiet or r.returncode: say(f"CMD {name}: {d:.2f}s rc={r.returncode}", r.stderr.decode()[-200:].strip() if r.returncode else "")
    return r.stdout
def simctl(name, *a, **k): return timed("simctl " + name, ["/usr/bin/xcrun", "simctl", *a], **k)
START = re.compile(r"Test [Cc]ase '(.+?)' started")
END = re.compile(r"Test [Cc]ase '(.+?)' (passed|failed)(?: on '(.+?)')? \(([\d.]+) seconds\)")
ACT = re.compile(r"^\s+t =\s+([\d.]+)s\s+(.*)")
def cat(s):
    for k, v in (("Open ", "launch"), ("Launch ", "launch"), ("Terminate", "terminate"), ("Setting up automation", "automation session"), ("Wait for accessibility", "wait a11y load"),
                 ("Wait for com", "wait idle"), ("Wait for dev", "wait idle"), ("Synthesize", "synthesize event"), ("Find", "find element"), ("Checking existence", "find element"),
                 ("Check for interrupting", "find element"), ("Waiting", "waitForExistence"), ("Tap", "tap (self)"), ("Type", "type (self)"), ("Tear Down", "tear down"), ("Set Up", "set up"), ("Start Test", "start")):
        if s.startswith(k): return v
    return "other: " + s[:30]
def start_xb(args, env=None):
    seq[0] += 1; log = f"{OUT}/{seq[0]:03}.log"
    p = sp.Popen([XB, *args], cwd=SRC, env={**ENV, **(env or {})}, stdout=sp.PIPE, stderr=sp.STDOUT, text=True, errors="replace")
    r = {"p": p, "t0": time.time(), "first": None, "last": None, "sum": 0.0, "pass": 0, "fail": 0, "acts": {}, "log": log, "on": {}, "slow": []}
    def pump():
        prev = None
        with open(log, "w") as f:
            for l in p.stdout:
                now = time.time(); f.write(f"{now - r['t0']:8.2f} {l}")
                if START.search(l): r["first"] = r["first"] or now
                if m := END.search(l):
                    d = float(m[4]); r["first"] = r["first"] or now - d; r["last"] = now; r["sum"] += d
                    r["pass" if m[2] == "passed" else "fail"] += 1
                    if m[3]: r["on"][m[3][:9]] = r["on"].get(m[3][:9], 0) + 1
                    if m[2] == "failed": r["slow"].append(m[1])
                    prev = None
                if a := ACT.match(l):
                    t = float(a[1])
                    if prev and t >= prev[0]: r["acts"][prev[1]] = r["acts"].get(prev[1], 0) + t - prev[0]
                    prev = (t, cat(a[2]))
        p.wait(); r["t1"] = time.time()
    r["th"] = threading.Thread(target=pump); r["th"].start(); return r
def finish(name, rs, t0=None):
    if "quiet" in PLAN and not QUIET: name += " (before quieting)"
    for r in rs: r["th"].join()
    a, b = t0 or min(r["t0"] for r in rs), max(r["t1"] for r in rs)
    fs, ls = [r["first"] for r in rs if r["first"]], [r["last"] for r in rs if r["last"]]
    row = {"wall": round(b - a, 1), "rc": max(abs(r["p"].returncode) for r in rs), "pass": sum(r["pass"] for r in rs), "fail": sum(r["fail"] for r in rs)}
    if fs and ls: row.update(pre=round(min(fs) - a, 1), tests=round(max(ls) - min(fs), 1), post=round(b - max(ls), 1), sum=round(sum(r["sum"] for r in rs), 1))
    row.update(machine(a, b)); rows.setdefault(name, []).append(row)
    extra = {k: v for r in rs for k, v in r["on"].items()}
    say(f"ROW {name}: {json.dumps(row)}", extra or "", [x for r in rs for x in r["slow"]] or "")
    say("   cpu by process:", top(a, b))
    acts = {}
    for r in rs:
        for k, v in r["acts"].items(): acts[k] = acts.get(k, 0) + v
    if acts: say("   acts:", ", ".join(f"{k}={v:.1f}" for k, v in sorted(acts.items(), key=lambda x: -x[1])[:12]))
    if row["rc"]:
        for r in rs:
            L = open(r["log"]).read().splitlines(); e = [l for l in L if "error:" in l][:12]
            say("   FAILED log:", *(e + L[-15:]), sep="\n     ")
    return row
def bundle():
    p = f"{OUT}/R{seq[0] + 1}.xcresult"; shutil.rmtree(p, ignore_errors=True); return p
def proj(verb, dest, *extra, dd=DD, parallel=("-parallel-testing-enabled", "NO"), b=None):   # eve's TestArgs
    a = [verb, "-project", "Bench.xcodeproj", "-scheme", "Bench", "-configuration", "Debug", "-destination", dest]
    if verb != "build-for-testing": a += ["-destination-timeout", "120", "-resultBundlePath", b or bundle(), *parallel, "-collect-test-diagnostics", "never"]
    return a + list(extra) + ["-derivedDataPath", dd] + ADHOC
def twb(run, dev, *extra, parallel=("-parallel-testing-enabled", "NO"), dd=None):
    return ["test-without-building", "-xctestrun", run, "-destination", f"platform=iOS Simulator,id={dev}", "-destination-timeout", "120",
            "-resultBundlePath", bundle(), *parallel, "-collect-test-diagnostics", "never", *extra, "-derivedDataPath", dd or W + "/twbdd"]
def dest(d): return f"platform=iOS Simulator,id={d}"
def par(n): return ("-parallel-testing-enabled", "YES", "-parallel-testing-worker-count", str(n))
def user_apps(dev):
    j = timed("plutil", ["/usr/bin/plutil", "-convert", "json", "-o", "-", "-"], quiet=True, inp=simctl("listapps", "listapps", dev, quiet=True))
    return [k for k, v in json.loads(j).items() if v.get("ApplicationType") == "User"]
def reset(dev, name="reset (eve, one at a time)"):
    t = time.time(); simctl("list devices", "list", "-j", "devices", quiet=True); apps = user_apps(dev)
    for a in apps: simctl("uninstall", "uninstall", dev, a, quiet=True)
    simctl("privacy reset", "privacy", dev, "reset", "all", quiet=True); simctl("keychain reset", "keychain", dev, "reset", quiet=True)
    d = time.time() - t; rows.setdefault(name, []).append({"wall": round(d, 2), "rc": 0}); say(f"CMD {name}: {d:.2f}s ({len(apps)} apps)")
def reset_par(dev):
    t = time.time(); apps = user_apps(dev)
    ps = [sp.Popen(["/usr/bin/xcrun", "simctl", *c], env=ENV, stdout=sp.DEVNULL, stderr=sp.DEVNULL) for c in [["uninstall", dev, a] for a in apps] + [["privacy", dev, "reset", "all"], ["keychain", dev, "reset"]]]
    rc = max(p.wait() for p in ps); d = time.time() - t
    rows.setdefault("reset (concurrent)", []).append({"wall": round(d, 2), "rc": rc}); say(f"CMD reset (concurrent): {d:.2f}s ({len(apps)} apps) rc={rc}")
def boot(tag):
    t = time.time(); d = simctl("create", "create", "bench-" + tag, DT, RT).decode().strip()
    simctl("boot", "boot", d); simctl("bootstatus -b", "bootstatus", d, "-b"); say(f"device {tag}: {time.time() - t:.1f}s create+boot+bootstatus"); return d
def variant_run(src, name, **keys):
    p = plistlib.load(open(src, "rb")); ts = [t for c in p["TestConfigurations"] for t in c["TestTargets"]] if "TestConfigurations" in p else [v for k, v in p.items() if not k.startswith("__")]
    for t in ts: t.update(keys)
    q = os.path.join(os.path.dirname(src), name + ".xctestrun"); plistlib.dump(p, open(q, "wb")); return q

def sh(c): say("$ " + c); sp.run(c, shell=True, timeout=120)
def diag():   # which processes are busy, and who writes the log
    sh("ps -Aro pcpu=,comm= | head -8 | sed -E 's#(/[^ ]*)?/RuntimeRoot#SIM#; s#/Volumes/[^ ]*#SIMVOL#'")
    sh("log show --last 15s --style ndjson 2>/dev/null | python3 -c 'import sys,json,collections as c; n=c.Counter(); [n.update([(json.loads(l).get(\"processImagePath\") or \"?\").split(\"/\")[-1]]) for l in sys.stdin if l[0]==chr(123)]; print(\"log lines in 15 s:\", sum(n.values()), n.most_common(8))'")
    sh("ps -Ao comm= | grep -cE 'RuntimeRoot|CoreSimulator' ; ps -Ao args= | grep -E '^(/usr/bin/)?log stream' | head -3")
def quiet(dev):   # stop the device's push daemon
    sh(f"xcrun simctl spawn {dev} launchctl disable system/com.apple.apsd; xcrun simctl spawn {dev} launchctl bootout system/com.apple.apsd; echo rc=$?; sleep 3; xcrun simctl spawn {dev} launchctl list | grep -i apsd; pgrep -lf 'apsd' | sed -E 's#/.*/#.../#'")
    # if it is still there, freeze the Simulator's copy (never the Mac's own /System one)
    sh("for p in $(pgrep -f '[R]untimeRoot.*/apsd'); do kill -STOP $p && echo froze a Simulator apsd; done; true")
def idle(what, secs=60):
    n = len(cpu); t = time.time(); time.sleep(secs); say(f"IDLE {what}: cpu% every 2 s {[round(v) for _, v in cpu[n:]]}; top: {top(t, time.time())}")
# ---- setup
say("## machine"); sp.run("sysctl -n hw.ncpu hw.memsize machdep.cpu.brand_string; sw_vers -productVersion; uptime; xcodebuild -version", shell=True)
for _ in range(3): simctl("list runtimes", "list", "-j", "runtimes", "available")
rt = [r for r in json.loads(simctl("list runtimes", "list", "-j", "runtimes", "available", quiet=True))["runtimes"] if r["platform"] == "iOS" and r["isAvailable"]]
rt.sort(key=lambda r: [int(x) for x in r["version"].split(".")]); RT = rt[-1]["identifier"]
DT = next(d["identifier"] for d in rt[-1]["supportedDeviceTypes"] if d["name"] == "iPhone 17 Pro"); say(RT, DT)
C = [f"-only-testing:BenchUITests/Flow{i}UITests" for i in range(4)]
H = C[:2]   # half of the UI tests: 6, in 2 classes
def busy_ui():   # another slot compiling beside the UI tests
    stop = []; log = open(OUT + "/busy.log", "w")
    def loop():
        while not stop:
            shutil.rmtree(W + "/dd3", ignore_errors=True)
            sp.run([XB, *proj("build-for-testing", "generic/platform=iOS Simulator", dd=W + "/dd3")], cwd=SRC, env=ENV, stdout=log, stderr=log)
    th = threading.Thread(target=loop); th.start(); time.sleep(5)
    finish("6 UI: twb + a compile beside it", [start_xb(twb(XR, A, *H))]); stop.append(1); th.join()
def results():
    p = sorted(glob.glob(OUT + "/*.xcresult"), key=os.path.getmtime)[-1]
    timed("xcresulttool summary", ["/usr/bin/xcrun", "xcresulttool", "get", "test-results", "summary", "--path", p])
    say("   result bundle MB:", round(sum(os.path.getsize(os.path.join(d, f)) for d, _, fs in os.walk(p) for f in fs) / 1e6, 1))
def cold(name, overlap):
    dd = W + "/ddc"; shutil.rmtree(dd, ignore_errors=True); t0 = time.time(); r = None
    if overlap: r = start_xb(proj("build-for-testing", "generic/platform=iOS Simulator", dd=dd)); d = boot("cold")
    else: d = boot("cold"); r = start_xb(proj("build-for-testing", "generic/platform=iOS Simulator", dd=dd))
    finish(name, [r], t0)
    t = time.time(); finish(name + ": first unit run on that device", [start_xb(twb(XR, d, UNIT))])
    simctl("shutdown", "shutdown", d, quiet=True); simctl("delete", "delete", d, quiet=True)
def reset_ui():
    reset(A); finish("UI twb straight after a reset", [start_xb(twb(XR, A, UI))]); finish("UI twb again, no reset", [start_xb(twb(XR, A, UI))])
def quiet_a():
    global QUIET
    QUIET = True; quiet(A); settle(); diag()
def boot_b():
    global B
    B = boot("B"); idle("B booted, its apsd running"); quiet(B); idle("B, its apsd stopped"); settle()
def del_b():
    simctl("shutdown", "shutdown", B); simctl("delete", "delete", B); settle(60)

# ---- two slots: a compile and a UI test group started together, against each alone
CAP = 420
def compile_args(*x):
    shutil.rmtree(W + "/dd3", ignore_errors=True)
    return ["build", "-project", "Bench.xcodeproj", "-scheme", "Bench", "-configuration", "Debug", "-destination", "generic/platform=iOS Simulator", "-derivedDataPath", W + "/dd3", *x, *ADHOC]
def pre(cmd, args):   # xcodebuild behind nice/taskpolicy
    global XB
    keep, XB = XB, cmd[0]
    try: return start_xb([*cmd[1:], keep, *args])
    finally: XB = keep
def capped(rs):
    def k():
        for r in rs:
            if r["p"].poll() is None: say("   CAP reached, stopping", r["log"]); r["p"].kill()
    t = threading.Timer(CAP, k); t.start(); return t
def pair(name, cmd=(), jobs=(), ui=True, comp=True):
    settle(60); rs = []
    if ui: rs.append(start_xb(twb(XR, A, *C[:1])))
    if comp: rs.append(pre(list(cmd), compile_args(*jobs)) if cmd else start_xb(compile_args(*jobs)))
    t = capped(rs); row = finish(name, rs); t.cancel()
    if ui: row["ui"] = round(rs[0]["t1"] - rs[0]["t0"], 1)
    if comp: row["compile"] = round(rs[-1]["t1"] - rs[-1]["t0"], 1)
    say(f"PAIR {name}: makespan {row['wall']} ui {row.get('ui')} compile {row.get('compile')} rc {[r['p'].returncode for r in rs]} swap {row.get('swapGB')}")
V = {
 "uionly": lambda: pair("UI alone", comp=False), "componly": lambda: pair("compile alone", ui=False), "both": lambda: pair("both, as two slots do"),
 "bothnice": lambda: pair("both, compile at nice 20", ["/usr/bin/nice", "-n", "20"]), "bothutil": lambda: pair("both, compile at utility QoS", ["/usr/sbin/taskpolicy", "-c", "utility"]), "bothj1": lambda: pair("both, compile -jobs 1", jobs=["-jobs", "1"]),
 "hall": lambda: finish("unit + 6 UI: test, one run", [start_xb(proj("test", dest(A), UNIT, *H))]),
 "delB": del_b, "settle": settle, "quiet0": lambda: None,
 "diag": diag, "quiet": quiet_a,
 "hpar2": lambda: finish("6 UI: twb, xcodebuild parallel, 2 clones", [start_xb(twb(XR, A, *H, parallel=par(2)))]),
 "hshard2": lambda: finish("6 UI: twb, 2 warm devices", [start_xb(twb(XR, A, H[0], dd=W + "/s1")), start_xb(twb(XR, B, H[1], dd=W + "/s2"))]),
 "bootB": boot_b,
 "devices": lambda: sp.run("xcrun simctl list devices booted; xcrun simctl --set ~/Library/Developer/XCTestDevices list devices; du -sh ~/Library/Developer/XCTestDevices", shell=True),
 "hgui": lambda: finish("6 UI: test (eve)", [start_xb(proj("test", dest(A), *H))]),
 "htui": lambda: finish("6 UI: twb", [start_xb(twb(XR, A, *H))]),
 "hnocap": lambda: finish("6 UI: twb, no recording or attachments", [start_xb(twb(NOCAP, A, *H))]),
 "hlean": lambda: finish("6 UI: twb, no recording, no runtime checkers", [start_xb(twb(LEAN, A, *H))]),
 "hnoanim": lambda: finish("6 UI: twb, app animations off", [start_xb(twb(XR, A, *H), {"TEST_RUNNER_NOANIM": "1"})]),
 "coldseq": lambda: cold("clean build + new device, in sequence", False), "coldovl": lambda: cold("clean build + new device, overlapped", True), "resetui": reset_ui,
 "reset": lambda: reset(A), "resetB": lambda: reset_par(B), "results": results,
 "all": lambda: finish("test, all in one run (eve, no groups)", [start_xb(proj("test", dest(A)))]),
 "gunit": lambda: finish("test, unit group (eve)", [start_xb(proj("test", dest(A), UNIT))]),
 "gui": lambda: finish("test, UI group (eve)", [start_xb(proj("test", dest(A), UI))]),
 "bft": lambda: finish("build-for-testing, nothing to do", [start_xb(proj("build-for-testing", dest(A)))]),
 "tunit": lambda: finish("unit twb", [start_xb(twb(XR, A, UNIT))]),
 "tui": lambda: finish("UI twb (serial)", [start_xb(twb(XR, A, UI))]),
 "nocap": lambda: finish("UI twb, no recording or attachments", [start_xb(twb(NOCAP, A, UI))]),
 "noanim": lambda: finish("UI twb, app animations off", [start_xb(twb(XR, A, UI), {"TEST_RUNNER_NOANIM": "1"})]),
 "par2": lambda: finish("UI twb, xcodebuild parallel, 2 clones", [start_xb(twb(XR, A, UI, parallel=par(2)))]),
 "par3": lambda: finish("UI twb, xcodebuild parallel, 3 clones", [start_xb(twb(XR, A, UI, parallel=par(3)))]),
 "oneclass": lambda: finish("UI twb, one class only, 2 clones", [start_xb(twb(XR, A, C[0], parallel=par(2)))]),
 "oneclass1": lambda: finish("UI twb, one class only, serial", [start_xb(twb(XR, A, C[0]))]),
 "shard2": lambda: finish("UI twb, 2 warm devices, 2 xcodebuilds", [start_xb(twb(XR, A, C[0], C[1], dd=W + "/s1")), start_xb(twb(XR, B, C[2], C[3], dd=W + "/s2"))]),
 "busy": busy_ui,
}

CD = "/Library/Developer/CoreSimulator/Caches/dyld"; BLD = sp.run(["sw_vers", "-buildVersion"], capture_output=True, text=True).stdout.strip()
RB = [r for r in rt if r["identifier"] == RT][0]["buildversion"]; CACHE = f"{CD}/{BLD}/{RT}.{RB}"
def cached():
    o = sp.run(f"du -sm {CACHE}/dyld_sim_shared_cache_* 2>/dev/null | awk '{{n+=$1}} END {{print n+0}}'", shell=True, capture_output=True, text=True).stdout.strip(); return int(o or 0)
def footprint():   # memory of the Simulator's own processes
    o = sp.run(["ps", "-Axo", "rss=,command="], capture_output=True, text=True).stdout.splitlines(); v = [int(l.split()[0]) for l in o if "RuntimeRoot" in l]
    return len(v), round(sum(v) / 1e6, 2)
def updating(): return sp.run("pgrep -fl update_dyld_sim | head -3", shell=True, capture_output=True, text=True).stdout.strip()[:200]
sp.run(f"xcrun simctl runtime dyld_shared_cache 2>&1 | head -30; ls -la {CD}/{BLD} {CACHE}", shell=True); say("cache MB:", cached(), CACHE)
bo = start_xb(proj("build-for-testing", "generic/platform=iOS Simulator", dd=DD)); finish("cold build-for-testing", [bo])
XR = glob.glob(DD + "/Build/Products/*.xctestrun")[0]; T = {}
def state(kind, n):
    if time.time() > DEADLINE: say("deadline: skipped", kind); return
    if kind == "removed": sp.run(f"sudo rm -rf '{CACHE}'", shell=True)
    if kind == "rebuilt":
        t = time.time(); r = sp.run(["xcrun", "simctl", "runtime", "dyld_shared_cache", "update", RT], capture_output=True, text=True); say(f"UPDATE {time.time() - t:.0f}s rc={r.returncode}", (r.stdout + r.stderr)[-300:])
    settle(90); say(f"## {kind} #{n}: cache MB {cached()}"); t = time.time(); d = boot(f"{kind}{n}"); bt = time.time() - t; a = footprint(); u = updating()
    t = time.time(); simctl("launch", "launch", "--terminate-running-process", d, "com.apple.Preferences", quiet=True); l1 = time.time() - t
    rs = start_xb(twb(XR, d, UNIT)); c = capped([rs]); r1 = finish(f"{kind}: unit", [rs]); c.cancel()
    rs = start_xb(twb(XR, d, *C[:1])); c = capped([rs]); r2 = finish(f"{kind}: 3 UI", [rs]); c.cancel()
    m = footprint(); rs = start_xb(twb(XR, d, *C[:1])); c = capped([rs]); r3 = finish(f"{kind}: 3 UI again", [rs]); c.cancel()
    v = {"boot": bt, "1st launch": l1, "unit": r1["wall"], "UI": r2["wall"], "UI again": r3["wall"], "sim GB": m[1], "sim procs": m[0], "swap GB": r3.get("swapGB") or 0, "cache MB after": cached()}
    say("STATE", kind, n, {k: round(x, 1) for k, x in v.items()}, "at boot:", a, "rc", r1["rc"], r2["rc"], r3["rc"], "| updater at boot:", u, "| now:", updating())
    for k, x in v.items(): T.setdefault((kind, k), []).append(round(x, 1))
    simctl("shutdown", "shutdown", d, quiet=True); simctl("delete", "delete", d, quiet=True)
state("present", 0)
for i in range(1, 4): state("removed", i); state("rebuilt", i)
for (k, m), v in T.items(): say(f"CACHESUM {k} | {m} | n={len(v)} | median {st.median(v)} | {v}")
