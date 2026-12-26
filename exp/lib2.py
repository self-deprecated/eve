import os, re, shutil, subprocess, sys, tempfile, threading, time, statistics
import app
H = os.path.expanduser("~"); R = H + "/eve-exp"; XG = os.environ["XG"]
T0 = time.time(); LIMIT = float(os.environ.get("LIMIT", "2400"))
DEV = subprocess.run(["xcode-select", "-p"], capture_output=True, text=True).stdout.strip()
ROWS = {}
def left(): return LIMIT - (time.time() - T0)
def env(tmp, unbuf=True, dev=True):
    e = {"HOME": H, "USER": os.environ["USER"], "LOGNAME": os.environ["USER"], "PATH": "/usr/bin:/bin:/usr/sbin:/sbin", "LANG": "en_US.UTF-8", "LC_ALL": "en_US.UTF-8", "TMPDIR": tmp}
    if unbuf: e["NSUnbufferedIO"] = "YES"
    if dev: e["DEVELOPER_DIR"] = DEV
    return e
def tmp():
    os.makedirs(R + "/tmp", exist_ok=True); return tempfile.mkdtemp(dir=R + "/tmp")
def run(cmd, e, cwd=None, timeout=1500):
    """wall is until the process exits, gap is how much longer something else holds its output pipe (eve waits for it, at most 10 s)."""
    t = time.time(); p = subprocess.Popen(cmd, env=e, cwd=cwd, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, start_new_session=True)
    out = []; end = [None]
    def rd():
        while True:
            b = os.read(p.stdout.fileno(), 65536)
            if not b: end[0] = time.time(); return
            out.append(b)
    th = threading.Thread(target=rd, daemon=True); th.start()
    p.wait(timeout); x = time.time(); th.join(15)
    r = lambda: 0
    r.rc, r.wall, r.gap, r.reads = p.returncode, x - t, (end[0] or time.time()) - x, len(out)
    r.out = b"".join(out).decode(errors="replace"); return r
def row(name, r, extra=""):
    ROWS.setdefault(name, []).append((r.wall, r.gap, r.rc))
    print(f"[{time.time()-T0:5.0f}] {name}: {r.wall:.2f} s gap {r.gap:.2f} rc {r.rc} {extra}", flush=True)
    if r.rc: print("   " + "\n   ".join([l[:250] for l in r.out.splitlines() if "error" in l][:8] or r.out.splitlines()[-6:]), flush=True)
def table():
    print("\n=== TABLE name | n | median | min-max | max gap | bad")
    for k, v in ROWS.items():
        w = [x[0] for x in v]; print(f"{k} | {len(w)} | {statistics.median(w):.2f} | {min(w):.2f}-{max(w):.2f} | {max(x[1] for x in v):.2f} | {sum(1 for x in v if x[2])}")
N = [0]
def job():
    """A job's own source tree: new path, new file times, as eve makes it; XcodeGen run in it."""
    N[0] += 1; d = f"{R}/jobs/j{N[0]:03d}/src"
    shutil.copytree(app.GOLD, d, copy_function=shutil.copyfile)
    subprocess.run([XG, "generate", "--quiet"], cwd=d, check=True, env=env(tmp())); return d
SIGN = ["CODE_SIGN_IDENTITY=-", "CODE_SIGN_STYLE=Manual", "DEVELOPMENT_TEAM=", "PROVISIONING_PROFILE_SPECIFIER="]
def build(d, dd, extra=(), **k):
    return ["/usr/bin/xcodebuild", "build", "-project", "Demo.xcodeproj", "-scheme", "Demo", "-configuration", "Debug", "-destination", k.get("dest", "generic/platform=iOS Simulator"), "-derivedDataPath", dd, "-clonedSourcePackagesDirPath", R + "/pkgs", *SIGN, *extra]
def note(r): return f"swift={len(re.findall(r'^SwiftCompile normal ', r.out, re.M))} dsym={len(re.findall(r'^GenerateDSYMFile', r.out, re.M))} log={len(r.out)>>10}K reads={r.reads}"
def setup():
    shutil.rmtree(R, ignore_errors=True); app.generate(); os.makedirs(R + "/pkgs")
    subprocess.run("sysctl -n hw.ncpu hw.memsize machdep.cpu.brand_string; sw_vers; xcodebuild -version; uptime", shell=True)
    d = job(); r = run(["/usr/bin/xcodebuild", "-resolvePackageDependencies", "-project", "Demo.xcodeproj", "-scheme", "Demo", "-clonedSourcePackagesDirPath", R + "/pkgs"], env(tmp()), d); row("resolve packages", r)
