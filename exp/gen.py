import os, sys
root = sys.argv[1]
def w(p, s):
    p = os.path.join(root, p); os.makedirs(os.path.dirname(p), exist_ok=True); open(p, "w").write(s)
w("project.yml", """name: Bench
options:
  bundleIdPrefix: dev.example
  deploymentTarget: {iOS: "18.0"}
settings:
  base: {SWIFT_VERSION: "5.0", GENERATE_INFOPLIST_FILE: "YES", MARKETING_VERSION: "1.0", CURRENT_PROJECT_VERSION: "1"}
targets:
  Bench:
    type: application
    platform: iOS
    sources: [App]
    settings: {base: {INFOPLIST_KEY_UILaunchScreen_Generation: "YES", PRODUCT_BUNDLE_IDENTIFIER: dev.example.Bench}}
  BenchTests:
    type: bundle.unit-test
    platform: iOS
    sources: [Unit]
    dependencies: [{target: Bench}]
  BenchUITests:
    type: bundle.ui-testing
    platform: iOS
    sources: [UI]
    dependencies: [{target: Bench}]
schemes:
  Bench:
    build: {targets: {Bench: all, BenchTests: [test], BenchUITests: [test]}}
    test: {config: Debug, targets: [BenchTests, BenchUITests]}
""")
w("App/BenchApp.swift", """import SwiftUI
import UIKit

@main struct BenchApp: App {
    init() { if CommandLine.arguments.contains("-noanim") { UIView.setAnimationsEnabled(false) } }
    var body: some Scene { WindowGroup { Home() } }
}

struct Home: View {
    @State private var text = ""
    @State private var sheet = false
    var body: some View {
        NavigationStack {
            List {
                TextField("Type here", text: $text).accessibilityIdentifier("field")
                Text("echo " + text).accessibilityIdentifier("echo")
                Button("Open sheet") { sheet = true }.accessibilityIdentifier("open")
                ForEach(0..<6, id: \\.self) { i in NavigationLink("Item \\(i)") { Detail(i: i) } }
            }
            .navigationTitle("Bench")
            .sheet(isPresented: $sheet) {
                Button("Close sheet") { sheet = false }.accessibilityIdentifier("close")
            }
        }
    }
}

struct Detail: View {
    let i: Int
    @State private var n = 0
    var body: some View {
        VStack(spacing: 20) {
            Text("count \\(n)").accessibilityIdentifier("count")
            Button("Add") { n += 1 }.accessibilityIdentifier("add")
        }.navigationTitle("Detail \\(i)")
    }
}
""")
# Filler so that planning and compiling are not trivially small.
for i in range(150):
    w(f"App/Fill/Fill{i:03}.swift", f"""import SwiftUI
struct Fill{i:03}: View, Identifiable {{
    let id = {i}
    var values: [Int] = (0..<20).map {{ $0 * {i+1} }}
    var total: Int {{ values.filter {{ $0 % 2 == 0 }}.map {{ $0 + {i} }}.reduce(0, +) }}
    var body: some View {{
        VStack(alignment: .leading, spacing: 4) {{
            Text("Fill {i} \\(total)").font(.headline).padding(.horizontal, 8)
            HStack {{ ForEach(values, id: \\.self) {{ v in Text("\\(v)").foregroundStyle(v > {i} ? .red : .blue) }} }}
            Button("Tap") {{ print(total) }}.buttonStyle(.bordered).disabled(total == 0)
        }}
    }}
}}
""")
for c in range(5):
    body = "\n".join(f"    func test{t:02}() {{ XCTAssertEqual(Fill{c*10+t:03}().id, {c*10+t}) }}" for t in range(10))
    w(f"Unit/Unit{c}Tests.swift", f"import XCTest\n@testable import Bench\n@MainActor final class Unit{c}Tests: XCTestCase {{\n{body}\n}}\n")
w("UI/Base.swift", """import XCTest
@MainActor class UIBase: XCTestCase {
    var app: XCUIApplication!
    func start() {
        continueAfterFailure = false
        app = XCUIApplication()
        if ProcessInfo.processInfo.environment["NOANIM"] == "1" { app.launchArguments = ["-noanim"] }
        app.launch()
    }
    func counts(_ item: Int) {
        start()
        app.buttons["Item \\(item)"].firstMatch.tap()
        let add = app.buttons["add"]
        XCTAssertTrue(add.waitForExistence(timeout: 20))
        for _ in 0..<4 { add.tap() }
        XCTAssertEqual(app.staticTexts["count"].label, "count 4")
    }
    func types(_ s: String) {
        start()
        let f = app.textFields["field"]
        XCTAssertTrue(f.waitForExistence(timeout: 20))
        f.tap(); f.typeText(s)
        XCTAssertEqual(app.staticTexts["echo"].label.lowercased(), "echo " + s)
    }
    func sheets() {
        start()
        app.buttons["open"].tap()
        let close = app.buttons["close"]
        XCTAssertTrue(close.waitForExistence(timeout: 20))
        close.tap()
        XCTAssertTrue(app.buttons["open"].waitForExistence(timeout: 20))
    }
}
""")
for c in range(4):
    w(f"UI/Flow{c}UITests.swift", f"""import XCTest
@MainActor final class Flow{c}UITests: UIBase {{
    func testCounts() {{ counts({c}) }}
    func testTypes() {{ types("hello{c}") }}
    func testSheets() {{ sheets() }}
}}
""")
