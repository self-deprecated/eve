"""Generates the traced app: XcodeGen, 4 network packages, a pre step, ~500 Swift files, 50 unit tests."""
import os, re, sys
def w(p, s):
    os.makedirs(os.path.dirname(p), exist_ok=True)
    with open(p, "w") as f: f.write(s)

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

def eveyml(root, app="demo", check=""):
    w(f"{root}/eve.yml", f"app: {app}\nproject: {{xcodegen: project.yml, scheme: Demo}}\npre: [scripts/pre.sh]\n{check}")

def generate(G, app="demo", bundle="dev.example.Demo"):
    for i in range(60):
        w(f"{G}/Core/Core{i:03d}.swift", swift("Core", i, "", f"Core{i-1:03d}Model().count" if i else "0"))
    for m in FEATURES:
        for i in range(80):
            w(f"{G}/{m}/{m}{i:03d}.swift", swift(m, i, "import Core\nimport OrderedCollections\n", f"Core{i%60:03d}Model().total()"))
    for i in range(110):
        m = FEATURES[i % 4]
        w(f"{G}/App/App{i:03d}.swift", swift("App", i, f"import {m}\nimport Core\nimport Algorithms\n", f"{m}{i%80:03d}Model().total()"))
    w(f"{G}/App/Main.swift", "import SwiftUI\nimport Core\nimport Logging\nimport AsyncAlgorithms\n@main struct DemoApp: App { var body: some Scene { WindowGroup { VStack { App000View(); Text(BuildInfo.files) } } } }\n")
    w(f"{G}/App/BuildInfo.swift", 'enum BuildInfo { static let files = "0" }\n')
    w(f"{G}/scripts/pre.sh", '#!/bin/sh\nset -e\nn=$(find App Core Feature* -name "*.swift" | wc -l | tr -d " ")\necho "enum BuildInfo { static let files = \\"$n\\" }" > App/BuildInfo.swift\n')
    w(f"{G}/scripts/hello.sh", '#!/bin/sh\necho hello > "${EVE_ARTIFACTS:-/tmp}/hello.txt"\n')
    for f in ("pre", "hello"): os.chmod(f"{G}/scripts/{f}.sh", 0o755)
    for c in range(5):
        t = "\n".join(f"    func test{k:02d}() {{ XCTAssertGreaterThan(App{c*10+k:03d}Model().total(), 0) }}" for k in range(10))
        w(f"{G}/Tests/Unit{c}Tests.swift", f"import XCTest\n@testable import Demo\nfinal class Unit{c}Tests: XCTestCase {{\n{t}\n}}\n")
    y = f"""name: Demo
options: {{bundleIdPrefix: dev.example, deploymentTarget: {{iOS: "17.0"}}}}
settings:
  base: {{SWIFT_VERSION: "5.0", GENERATE_INFOPLIST_FILE: "YES", MARKETING_VERSION: "1.0", CURRENT_PROJECT_VERSION: "1"}}
  configs: {{Release: {{CODE_SIGNING_ALLOWED: "NO"}}}}
packages:
  swift-collections: {{url: "https://github.com/apple/swift-collections.git", from: 1.1.4}}
  swift-algorithms: {{url: "https://github.com/apple/swift-algorithms.git", from: 1.2.0}}
  swift-log: {{url: "https://github.com/apple/swift-log.git", from: 1.6.0}}
  swift-async-algorithms: {{url: "https://github.com/apple/swift-async-algorithms.git", from: 1.0.0}}
targets:
  Demo:
    type: application
    platform: iOS
    sources: [App]
    scheme: {{testTargets: [DemoTests]}}
    settings: {{PRODUCT_BUNDLE_IDENTIFIER: {bundle}}}
    dependencies: [{{target: Core}}, {{package: swift-algorithms, product: Algorithms}}, {{package: swift-log, product: Logging}}, {{package: swift-async-algorithms, product: AsyncAlgorithms}}"""
    y += "".join(f", {{target: {m}}}" for m in FEATURES) + "]\n"
    y += "  DemoTests:\n    type: bundle.unit-test\n    platform: iOS\n    sources: [Tests]\n    dependencies: [{target: Demo}]\n"
    for m in ["Core"] + FEATURES:
        y += f"  {m}:\n    type: framework\n    platform: iOS\n    sources: [{m}]\n"
        if m != "Core": y += "    dependencies: [{target: Core}, {package: swift-collections, product: OrderedCollections}]\n"
    w(f"{G}/project.yml", y)
    w(f"{G}/.gitignore", "*.xcodeproj/\nbuild/\n")
    eveyml(G, app)

def edit(G, n, path="FeatureB/FeatureB010.swift"):
    """A one-line edit: a string in one function body."""
    p = f"{G}/{path}"; s = open(p).read()
    w(p, re.sub(r'"MARK_(\w+?)_\w*"', lambda m: f'"MARK_{m[1]}_{n:04d}"', s))

def broken(G, n, path="FeatureB/FeatureB010.swift"):
    p = f"{G}/{path}"; s = open(p).read(); w(p, s + f'\nlet oops{n}: Int = "x"\n'); return s

if __name__ == "__main__": generate(sys.argv[1])
