import XCTest

/// Generates the App Store screenshots of the app's tabs.
///
/// Opt-in through environment variables, so an ordinary `xcodebuild test` run
/// skips it (the same scheme runs the hosted `etunnelTests`):
///
/// - `SCREENSHOT_DIR`: output directory for `<n>-<tab>.png`. The simulator
///   shares the Mac's file system, so a host path works. Unset = skipped.
/// - `SCREENSHOT_API_URL`: optional `-apiBaseURL` value. Point it at
///   `scripts/mock-api.py` to shoot a demo account instead of a real one -
///   Home and Account show the signed-in email, which must not be a personal
///   address on a public screenshot.
/// - `SCREENSHOT_TABS`: optional comma separated subset of the tabs.
/// - `SCREENSHOT_SIGNED_OUT=1`: shoot only the logged-out home. The mock
///   must reject the stored key first (`POST /__mock/config {"rejectKey":
///   true}`): the app signs out on a 401 and shows the welcome screen.
///
/// Taps go through XCTest's automation, not the pointer: they work on a
/// simulator without a window, which cannot take `idb` taps.
///
///     python3 scripts/mock-api.py 8787 &
///     TEST_RUNNER_SCREENSHOT_DIR=/tmp/etunnel-shots \
///     TEST_RUNNER_SCREENSHOT_API_URL=http://127.0.0.1:8787 \
///     xcodebuild test -project etunnel.xcodeproj -scheme etunnel \
///       -destination 'platform=iOS Simulator,name=iPhone 18 Pro Max' \
///       -only-testing:etunnelUITests/StoreScreenshotTests
///
/// Shoot on a 6.9-inch simulator: 1320 x 2868 is the size App Store Connect
/// expects for the iPhone 6.9" display type. The mock session has to exist
/// first (a hosted AppleSignInTests run leaves `test-key` in the keychain).
final class StoreScreenshotTests: XCTestCase {
    /// Each tab is captured once its marker - text only that tab shows - is on
    /// screen, plus a settle delay for the async content (plan, prices).
    private let tabs: [(name: String, marker: String)] = [
        ("Home", "Upgrade in the App Store"),
        ("Tunnels", "Custom subdomains"),
        ("Store", "Restore Purchases"),
        ("Account", "API key"),
    ]

    func testCaptureTabs() throws {
        let env = ProcessInfo.processInfo.environment
        guard let dir = env["SCREENSHOT_DIR"], !dir.isEmpty else {
            throw XCTSkip("SCREENSHOT_DIR is not set: screenshot generation is opt-in")
        }
        let wanted = (env["SCREENSHOT_TABS"] ?? "")
            .split(separator: ",")
            .map { $0.trimmingCharacters(in: .whitespaces) }
            .filter { !$0.isEmpty }
        let apiURL = env["SCREENSHOT_API_URL"] ?? ""
        let signedOut = env["SCREENSHOT_SIGNED_OUT"] == "1"
        let shots: [(name: String, marker: String)] = signedOut
            ? [("Home", "Your localhost, on the internet.")]
            : tabs

        let app = XCUIApplication()
        if !apiURL.isEmpty {
            app.launchArguments += ["-apiBaseURL", apiURL]
        }
        app.launch()
        defer { app.terminate() }

        try FileManager.default.createDirectory(atPath: dir, withIntermediateDirectories: true)
        let outDir = URL(fileURLWithPath: dir)
        for (index, tab) in shots.enumerated() where wanted.isEmpty || wanted.contains(tab.name) {
            let button = app.tabBars.buttons[tab.name].firstMatch
            XCTAssertTrue(button.waitForExistence(timeout: 30), "the \(tab.name) tab is missing")
            button.tap()
            // The marker may be a button ("Restore Purchases") or a text.
            let marker = app.descendants(matching: .any)[tab.marker].firstMatch
            XCTAssertTrue(marker.waitForExistence(timeout: 30), "'\(tab.marker)' never appeared on the \(tab.name) tab")
            Thread.sleep(forTimeInterval: 2)

            let file = outDir.appendingPathComponent(String(format: "%02d-", index + 1) + tab.name.lowercased() + (signedOut ? "-signed-out" : "") + ".png")
            try XCUIScreen.main.screenshot().pngRepresentation.write(to: file)
        }
    }
}
