"""Shared: runs the real eve, samples network counters and log growth, and compares archives."""
import atexit, collections, glob, hashlib, json, os, plistlib, re, shutil, sqlite3, struct, subprocess, sys, threading, time
HOME = os.path.expanduser("~")
ROOT = HOME + "/eve-exp"
T0 = time.time()
DEADLINE = float(os.environ.get("EXP_MINUTES", "37")) * 60

def left(): return DEADLINE - (time.time() - T0)
def say(*a): print(f"[{time.time()-T0:5.0f}]", *a, flush=True)
def w(p, s):
    os.makedirs(os.path.dirname(p), exist_ok=True)
    with open(p, "w") as f: f.write(s)
def sh(c, cwd=None, env=None, quiet=False, timeout=1500):
    t = time.time(); a = NET.now()
    r = subprocess.run(c, shell=True, cwd=cwd, env=env, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True, errors="replace", timeout=timeout)
    r.wall = time.time() - t; r.mb = (NET.now() - a) / 1e6
    if not quiet: say(f"$ {c[:150]} -> exit {r.returncode}, {r.wall:.1f} s, {r.mb:.1f} MB in"); 
    if r.returncode and not quiet: print(r.stdout[-3000:])
    return r

class Net(threading.Thread):
    def __init__(self):
        super().__init__(daemon=True)
        out = subprocess.run("route -n get default", shell=True, stdout=subprocess.PIPE, text=True).stdout
        self.iface = (re.findall(r"interface: (\S+)", out) or ["en0"])[0]
        self.t, self.b = [], []
    def now(self):
        out = subprocess.run(["netstat", "-ibn", "-I", self.iface], stdout=subprocess.PIPE, text=True).stdout
        for l in out.splitlines():
            f = l.split()
            if len(f) >= 10 and f[2].startswith("<Link"): return int(f[-5])
        return 0
    def run(self):
        while True:
            self.t.append(time.time()); self.b.append(self.now()); time.sleep(0.4)
    def between(self, a, b):
        at = lambda x: next((v for t, v in zip(self.t, self.b) if t >= x), self.b[-1] if self.b else 0)
        return (at(b) - at(a)) / 1e6
NET = Net(); NET.start()

class LogWatch(threading.Thread):
    """Sizes of the newest job's xcodebuild log over time, to date its lines."""
    def __init__(self, data): super().__init__(daemon=True); self.data, self.s, self.on = data, [], True
    def run(self):
        while self.on:
            for n in ("build", "archive"):
                for p in glob.glob(f"{self.data}/jobs/*/logs/{n}.log"):
                    try: self.s.append((time.time(), p, os.stat(p).st_size))
                    except OSError: pass
            time.sleep(0.3)
    def when(self, path, offset): return next((t for t, p, n in self.s if p == path and n > offset), None)

def eve(binary, conf, *args, env=None, timeout=2400):
    data = os.path.dirname(conf) + "/data"
    lw = LogWatch(data); 
    for p in glob.glob(f"{data}/jobs/*/logs/*.log"): os.rename(p, p + ".old")   # only the new job's match
    lw.start()
    t = time.time(); a = NET.now()
    r = subprocess.run([binary, "--config", conf, *args], env=dict(os.environ, EVE_CONFIG_DIR=os.path.dirname(conf), **(env or {})),
                       stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True, errors="replace", timeout=timeout)
    r.end = time.time(); r.wall = r.end - t; r.mb = (NET.now() - a) / 1e6; lw.on = False
    r.job = (re.findall(r"\bj_\w+", r.stdout) or ["?"])[0]
    r.dir = f"{data}/jobs/{r.job}"
    r.plan = " / ".join(re.findall(r"(building (?:incrementally|from clean|every)[^\n]*|the incremental build failed;[^\n]*)", r.stdout))
    db = sqlite3.connect(f"{data}/eve.db")
    ev = [(x[0] / 1000, x[1], x[2]) for x in db.execute("select time, state, message from events where job_id=? order by seq", (r.job,))]
    db.close()
    # Phases, from when each log was created.
    marks = [("source", t)]
    for p in glob.glob(r.dir + "/logs/*.log"): marks.append((os.path.basename(p)[:-4], os.stat(p).st_birthtime))
    for et, st, msg in ev:
        if st in ("building", "archiving") and not any(m[0] == "file times" for m in marks): marks.append(("file times", et))
        if st in ("measuring",) and not any(m[0] == "measure" for m in marks): marks.append(("measure", et))
    marks.sort(key=lambda m: m[1]); marks.append(("", r.end))
    r.steps = [(n, b - a_, NET.between(a_, b)) for (n, a_), (_, b) in zip(marks, marks[1:])]
    r.log, r.resolved, r.first = "", None, None
    for n in ("build", "archive"):
        p = f"{r.dir}/logs/{n}.log"
        if os.path.exists(p):
            raw = open(p, "rb").read(); r.log = raw.decode(errors="replace"); r.logpath = p
            born = os.stat(p).st_birthtime
            i = raw.find(b"Resolved source packages")
            if i >= 0 and lw.when(p, i): r.resolved = lw.when(p, i) - born
            m = re.search(rb"^(SwiftCompile|SwiftDriver|CompileC|SwiftEmitModule|ScanDependencies|PhaseScriptExecution) ", raw, re.M)
            if m and lw.when(p, m.start()): r.first = lw.when(p, m.start()) - born
    r.tasks = collections.Counter(re.findall(r"^(SwiftCompile|SwiftEmitModule|SwiftDriver|CompileC|SwiftCaching\w+|ClangCaching\w+|Ld|Libtool|PhaseScriptExecution|CompileAssetCatalog\w*|GenerateDSYMFile|Copy|CpResource|ProcessInfoPlistFile|PrecompileModule|SwiftExplicitDependency\w*) ", r.log, re.M))
    r.xc = sum(s for n, s, _ in r.steps if n in ("build", "archive"))
    return r

def show(name, r, want=0):
    say(f"== {name}: exit {r.returncode}, job {r.wall:.1f} s, {r.mb:.1f} MB in | {r.plan or 'no reuse'}")
    print("     steps: " + "; ".join(f"{n} {s:.1f} s" + (f" ({mb:.1f} MB)" if mb >= .05 else "") for n, s, mb in r.steps))
    print(f"     packages resolved at {r.resolved and round(r.resolved,1)} s, first compile/script at {r.first and round(r.first,1)} s | tasks {dict(r.tasks)}")
    if (want is not None) and r.returncode != want:
        errs = re.findall(r"^.*(?:error:|fatal error|FAILED|failed with).*$", r.log, re.M)[:12]
        print("     UNEXPECTED\n" + r.stdout[-2500:] + "\n--- errors\n" + "\n".join(errs))
        for p in sorted(glob.glob(r.dir + "/logs/*.log")): print("---", p, "\n" + open(p, errors="replace").read()[-1200:])
    for m in re.findall(r"^.*(?:cacheable tasks|CompilationCacheMetrics).*$", r.log, re.M)[:4]: print("     cache:", m.strip()[:200])
    sys.stdout.flush()
    keep(r, name)

def keep(r, name):
    d = f"{ROOT}/keep/{re.sub(r'[^a-z0-9]+', '-', name.lower())}"
    try: shutil.copytree(r.dir + "/logs", d, dirs_exist_ok=True); w(d + "/eve.txt", r.stdout)
    except OSError as e: print("keep:", e)

def manifest(root, skip=()):
    m, out = {}, []
    for d, ds, fs in os.walk(root):
        for n in fs + [x for x in ds if os.path.islink(os.path.join(d, x))]:
            p = os.path.join(d, n); rel = os.path.relpath(p, root)
            if os.path.islink(p):
                l = os.readlink(p); m[rel] = "-> " + l
                real = os.path.normpath(os.path.join(d, l))
                if not (real + "/").startswith(os.path.normpath(root) + "/"): out.append((rel, l))
            else:
                try: m[rel] = hashlib.blake2b(open(p, "rb").read(), digest_size=12).hexdigest()
                except OSError: m[rel] = "unreadable"
    return m, out

def diff(a, b):
    ch = sorted(k for k in a if k in b and a[k] != b[k])
    return ch, sorted(set(b) - set(a)), sorted(set(a) - set(b))
def showdiff(name, a, b, n=25):
    ch, new, gone = diff(a, b)
    say(f"{name}: {len(b)} files; {len(ch)} changed, {len(new)} new, {len(gone)} gone")
    for t, l in (("changed", ch), ("new", new), ("gone", gone)):
        for x in l[:n]: print(f"       {t}: {x}")
    sys.stdout.flush()

def macho(b):
    """uuid and a digest per section of a thin 64-bit Mach-O; None if it isn't one."""
    if b[:4] != b"\xcf\xfa\xed\xfe": return None
    n = struct.unpack_from("<I", b, 16)[0]; off, r = 32, collections.OrderedDict()
    for _ in range(n):
        cmd, size = struct.unpack_from("<II", b, off)
        if cmd == 0x19:
            seg = b[off+8:off+24].rstrip(b"\0").decode(); fo, fs = struct.unpack_from("<QQ", b, off + 40); ns = struct.unpack_from("<I", b, off + 64)[0]
            if seg == "__LINKEDIT": r["__LINKEDIT"] = hashlib.sha256(b[fo:fo+fs]).hexdigest()[:12]
            for i in range(ns):
                s = off + 72 + 80 * i
                sect = b[s:s+16].rstrip(b"\0").decode(); sz = struct.unpack_from("<Q", b, s + 40)[0]; o, _, _, _, fl = struct.unpack_from("<IIIII", b, s + 48)
                r[f"{seg},{sect}"] = f"{sz}:" + (hashlib.sha256(b[o:o+sz]).hexdigest()[:12] if fl & 0xff not in (1, 12, 18) else "zero")
        elif cmd == 0x1b: r["UUID"] = b[off+8:off+24].hex()
        off += size
    return r

def archive_digest(path):
    """Everything that ships or symbolicates: the app's files, by section for binaries, and the dSYMs."""
    out = {}
    for top in ("Products", "dSYMs"):
        for d, ds, fs in os.walk(f"{path}/{top}"):
            for n in fs + [x for x in ds if os.path.islink(os.path.join(d, x))]:
                p = os.path.join(d, n); rel = os.path.relpath(p, path)
                if os.path.islink(p): out[rel] = "-> " + os.readlink(p); continue
                b = open(p, "rb").read(); m = macho(b)
                if m is not None: m["whole file"] = hashlib.sha256(b).hexdigest()[:12]; out[rel] = m
                elif n.endswith(".car"):
                    j = json.loads(subprocess.run(["xcrun", "assetutil", "--info", p], stdout=subprocess.PIPE, text=True).stdout or "[]")
                    for e in j: e.pop("Timestamp", None)
                    out[rel] = "car:" + hashlib.sha256(json.dumps(j, sort_keys=True).encode()).hexdigest()[:12]
                elif n.endswith(".plist"):
                    try: out[rel] = json.dumps(plistlib.loads(b), sort_keys=True, default=str)
                    except Exception: out[rel] = hashlib.sha256(b).hexdigest()[:12]
                else: out[rel] = hashlib.sha256(b).hexdigest()[:12]
                out[rel + " mode"] = oct(os.stat(p).st_mode & 0o777)
    return out

def compare(a, b):
    """Lines that differ between two digests."""
    out = []
    for k in sorted(set(a) | set(b)):
        x, y = a.get(k), b.get(k)
        if x == y: continue
        if isinstance(x, dict) and isinstance(y, dict):
            out.append(f"{k}: " + ", ".join(s for s in list(x) + [t for t in y if t not in x] if x.get(s) != y.get(s)))
        else: out.append(f"{k}: " + ("only in the second" if x is None else "only in the first" if y is None else "differs"))
    return out

def setup():
    os.makedirs(ROOT, exist_ok=True)
    print(sh("sysctl -n hw.ncpu hw.memsize machdep.cpu.brand_string; sw_vers; xcodebuild -version; df -h / | tail -1", quiet=True).stdout, flush=True)
def sizes(*paths):
    for p in paths: print("     " + (sh(f"du -sh {p} 2>/dev/null | sort -h | tail -12", quiet=True).stdout.strip().replace("\n", "\n     ") or f"absent: {p}"), flush=True)
