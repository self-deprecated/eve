from lib2 import *
import json, glob
os.makedirs(R, exist_ok=True); e = env(tmp()); back = sys.argv[1] == "back"
sim = lambda *a: run(["/usr/bin/xcrun", "simctl", *a], e)
rts = [r for r in json.loads(sim("list", "-j", "runtimes", "available").out)["runtimes"] if r["platform"] == "iOS"]
print("in eve's order; eve takes the first with the highest version:")
for r in rts:
    ph = [d["name"] for d in r["supportedDeviceTypes"] if d["productFamily"] == "iPhone"]; print(" ", r["identifier"], r["version"], len(ph), "iPhones:", ph[-6:])
print(sim("runtime", "dyld_shared_cache", "list").out[:1500]); C = "/Library/Developer/CoreSimulator/Caches/dyld"
subprocess.run(f"du -sh {C}/*/*; find {C} -maxdepth 3 | head -40", shell=True); sys.stdout.flush()
def busy(secs):   # CPU used by everything after the boot reports done, until it is quiet
    t = time.time(); tot = 0; n = 0
    while time.time() - t < secs:
        o = subprocess.run(["iostat", "-n", "0", "-w", "5", "-c", "2"], capture_output=True, text=True).stdout.split("\n")[-2].split(); u = 100 - float(o[2]); tot += u; n += 1
        if u < 25: break
    return f"busy {time.time()-t:.0f} s after boot, mean cpu {tot/n:.0f}%"
def one(r, tag=""):
    ph = [d for d in r["supportedDeviceTypes"] if d["productFamily"] == "iPhone"]
    if not ph: print("no iPhone in", r["identifier"]); return
    d = next((x for x in ph if x["name"] == "iPhone 17 Pro"), ph[-1]); n = r["identifier"].split(".")[-1] + tag
    c = sim("create", "exp", d["identifier"], r["identifier"]); 
    if c.rc: row(n + " create", c); return
    i = c.out.strip().splitlines()[-1]
    for k in ("1st", "2nd"):
        a = sim("boot", i); b = sim("bootstatus", i, "-b"); b.wall += a.wall; row(f"{n} {k} boot ({d['name']})", b); print("   ", busy(100)); sys.stdout.flush()
        for _ in range(4): row(f"{n} {k} launch Settings", sim("launch", "--terminate-running-process", i, "com.apple.Preferences"))
        sim("shutdown", i)
    sim("delete", i)
for r in (rts[::-1] if back else rts):
    if left() > 500: one(r)
new = [r for r in rts if r["identifier"].endswith("iOS-27-2")]
if new and left() > 400:
    print("## the newest runtime with its dyld shared cache taken away"); subprocess.run(f"sudo mv {C} {C}.off", shell=True); sys.stdout.flush()
    one(new[0], " no cache"); subprocess.run(f"ls -la {C} {C}/* 2>&1 | head", shell=True)
table()
