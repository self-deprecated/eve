"""The generated 493-file app, from exp-rebuild."""
import os, re
GOLD = os.path.expanduser("~") + "/eve-exp/golden"
OLD = 1767225600
def w(p, s):
    os.makedirs(os.path.dirname(p), exist_ok=True)
    with open(p, "w") as f:
        f.write(s)

def swift(mod, i, imports, dep):
    n = f"{mod}{i:03d}"
    funcs = "\n".join(f'''    public func step{k}(_ xs: [Int]) -> [String: Int] {{
        var out: [String: Int] = [:]
        for (i, x) in xs.enumerated() where x % {k + 2} == 0 {{
            out["\\(name)-\\(i)", default: 0] += x * {k + 3} + count
        }}
        return out.filter {{ $0.value > {k} }}.mapValues {{ $0 &* {i + 1} }}
    }}''' for k in range(5))
    return f'''import Foundation
import SwiftUI
{imports}
public struct {n}Model: Codable, Hashable, Identifiable, Sendable {{
    public var id: Int
    public var name: String
    public var count: Int
    public var tags: [String]
    public init(id: Int = {i}, name: String = "MARK_{n}_", count: Int = 1, tags: [String] = []) {{
        self.id = id; self.name = name; self.count = count; self.tags = tags
    }}
{funcs}
    public func total() -> Int {{ step0([1, 2, 3]).values.reduce(0, +) + {dep} }}
}}
public struct {n}View: View {{
    @State private var model = {n}Model()
    @State private var on = false
    public init() {{}}
    public var body: some View {{
        VStack(alignment: .leading, spacing: 8) {{
            Text(model.name).font(.headline).foregroundStyle(on ? .red : .blue)
            Toggle("Enabled", isOn: $on).padding(.horizontal)
            ForEach(model.tags, id: \\.self) {{ tag in
                HStack {{ Image(systemName: "tag"); Text(tag); Spacer(); Text("\\(model.count)") }}
            }}
            Button("Add") {{ model.tags.append("t\\(model.total())") }}.buttonStyle(.bordered)
        }}.padding()
    }}
}}
'''

FEATURES = ["FeatureA", "FeatureB", "FeatureC", "FeatureD"]

def generate():
    for i in range(20):
        w(f"{GOLD}/Core/Core{i:03d}.swift", swift("Core", i, "", f"Core{i-1:03d}Model().count" if i else "0"))
    w(f"{GOLD}/Core/Where.swift", 'public enum Where { public static let path = #filePath }\n')
    for m in FEATURES:
        for i in range(20):
            w(f"{GOLD}/{m}/{m}{i:03d}.swift", swift(m, i, "import Core\nimport LocalKit\nimport OrderedCollections\n", f"Core{i%20:03d}Model().total() + LocalKit{i%10:03d}Model().count"))
    for i in range(20):
        m = FEATURES[i % 4]
        w(f"{GOLD}/App/App{i:03d}.swift", swift("App", i, f"import {m}\nimport Core\nimport Algorithms\n", f"{m}{i:03d}Model().total()"))
    w(f"{GOLD}/App/Main.swift", "import SwiftUI\nimport Core\n@main struct DemoApp: App { var body: some Scene { WindowGroup { VStack { App000View(); Text(Where.path) } } } }\n")
    w(f"{GOLD}/App/Info.plist", '<?xml version="1.0" encoding="UTF-8"?>\n<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">\n<plist version="1.0"><dict><key>DemoKey</key><string>$(DEMO_SECRET)</string><key>CFBundleIdentifier</key><string>$(PRODUCT_BUNDLE_IDENTIFIER)</string><key>CFBundleExecutable</key><string>$(EXECUTABLE_NAME)</string><key>CFBundleName</key><string>Demo</string><key>CFBundlePackageType</key><string>APPL</string><key>CFBundleVersion</key><string>1</string><key>CFBundleShortVersionString</key><string>1.0</string></dict></plist>\n')
    for i in range(12):
        w(f"{GOLD}/ObjC/Obj{i:02d}.h", f"#import <Foundation/Foundation.h>\n@interface Obj{i:02d} : NSObject\n- (NSInteger)value;\n@end\n")
        w(f"{GOLD}/ObjC/Obj{i:02d}.m", f'#import "Obj{i:02d}.h"\n#import <UIKit/UIKit.h>\n@implementation Obj{i:02d}\n- (NSInteger)value {{ return {i} + (NSInteger)[UIScreen mainScreen].bounds.size.width; }}\n@end\n')
    for i in range(10):
        w(f"{GOLD}/LocalKit/Sources/LocalKit/LocalKit{i:03d}.swift", swift("LocalKit", i, "", "0"))
    w(f"{GOLD}/LocalKit/Package.swift", '// swift-tools-version:5.9\nimport PackageDescription\nlet package = Package(name: "LocalKit", platforms: [.iOS(.v17)], products: [.library(name: "LocalKit", targets: ["LocalKit"])], targets: [.target(name: "LocalKit")])\n')
    y = '''name: Demo
options: {bundleIdPrefix: dev.example, deploymentTarget: {iOS: "17.0"}}
settings: {SWIFT_VERSION: "5.0"}
packages:
  LocalKit: {path: LocalKit}
  swift-collections: {url: "https://github.com/apple/swift-collections.git", exactVersion: 1.1.4}
  swift-algorithms: {url: "https://github.com/apple/swift-algorithms.git", exactVersion: 1.2.0}
targets:
  Demo:
    type: application
    platform: iOS
    sources: [App, ObjC]
    scheme: {}
    settings: {INFOPLIST_FILE: App/Info.plist}
    dependencies: [{target: Core}, {package: swift-algorithms, product: Algorithms}'''
    y += "".join(f", {{target: {m}}}" for m in FEATURES) + "]\n"
    for m in ["Core"] + FEATURES:
        y += f"  {m}:\n    type: framework\n    platform: iOS\n    sources: [{m}]\n    settings: {{GENERATE_INFOPLIST_FILE: YES}}\n"
        if m != "Core":
            y += "    dependencies: [{target: Core}, {package: LocalKit}, {package: swift-collections, product: OrderedCollections}]\n"
    w(f"{GOLD}/project.yml", y)
    for d, _, fs in os.walk(GOLD, topdown=False):
        for f in fs:
            os.utime(os.path.join(d, f), (OLD, OLD))
        os.utime(d, (OLD, OLD))

def edit(path, marker=[0], api=False, keep_mtime=False):
    p = f"{GOLD}/{path}"
    marker[0] += 1
    s = open(p).read()
    if api:
        s += f"\nextension Core000Model {{ public func added{marker[0]}() -> Int {{ {marker[0]} }} }}\n"
    else:
        s = re.sub(r"MARK_(\w+?)_\w*\"", lambda m: f'MARK_{m[1]}_{marker[0]:04d}"', s)
    st = os.stat(p)
    open(p, "w").write(s)
    if keep_mtime:
        os.utime(p, ns=(st.st_atime_ns, st.st_mtime_ns))
    return f"{marker[0]:04d}"

