import StoreKit
import StoreKitTest
import XCTest
@testable import etunnel

/// Store + API flow against the StoreKit test environment
/// (Configuration/etunnel.storekit) and a local stand-in for t.etun.uk
/// (scripts/mock-api.py on 127.0.0.1:8787).
@MainActor
final class StoreFlowTests: XCTestCase {
    private var session: SKTestSession!
    private let mock = URL(string: "http://127.0.0.1:8787")!

    override func setUpWithError() throws {
        continueAfterFailure = false
        // The keychain outlives the app: start every test signed out.
        Keychain.delete()
        session = try SKTestSession(configurationFileNamed: "etunnel")
        session.disableDialogs = true
        session.clearTransactions()
    }

    /// Test control for scripts/mock-api.py (account reset, verify failures).
    private func configure(_ json: String) async throws {
        var request = URLRequest(url: mock.appendingPathComponent("__mock/config"))
        request.httpMethod = "POST"
        request.httpBody = Data(json.utf8)
        _ = try await URLSession.shared.data(for: request)
    }

    func testGoDateParsesGoZeroAndNanoTimes() {
        XCTAssertEqual(GoDate.parse("2026-12-07T00:24:03Z")?.timeIntervalSince1970, 1796603043)
        XCTAssertEqual(GoDate.parse("2026-12-07T00:24:03.123456789Z")?.timeIntervalSince1970, 1796603043)
        XCTAssertEqual(GoDate.parse("2026-12-07T08:24:03.5+08:00")?.timeIntervalSince1970, 1796603043)
        XCTAssertNil(GoDate.meaningful(GoDate.parse("0001-01-01T00:00:00Z")))
        XCTAssertNil(GoDate.parse("yesterday"))
    }

    func testSignInProductsAndRedeemPurchases() async throws {
        try await configure(#"{"reset": true}"#)
        let api = APIClient(baseURL: mock)

        // A wrong key is rejected and not stored.
        await api.signIn("wrong-key")
        XCTAssertNil(api.apiKey)
        XCTAssertNotNil(api.lastError)

        await api.signIn("test-key")
        XCTAssertEqual(api.me?.email, "tester@example.com")
        XCTAssertEqual(api.me?.tier, "free")
        XCTAssertNil(api.me?.activeExpiry, "Go zero time decodes as no expiry")

        let store = StoreManager(api: api)
        await store.load()
        XCTAssertEqual(store.products.count, 5, "all StoreKit test products load")

        // A 2-char name needs its entitlement: the 402 names the product.
        do {
            try await api.addDomain("ab")
            XCTFail("expected the premium-name 402")
        } catch let error as APIError {
            XCTAssertEqual(error.status, 402)
            XCTAssertEqual(error.product, "short-domain-2")
        }

        let starter = try XCTUnwrap(store.product("etunnel.starter.monthly"))
        await store.purchase(starter)
        XCTAssertNil(store.errorMessage)
        XCTAssertEqual(store.notice, "Starter plan active.")
        XCTAssertEqual(api.me?.tier, "starter")
        XCTAssertEqual(api.me?.subscription?.source, "apple")
        XCTAssertNotNil(api.me?.activeExpiry)

        let two = try XCTUnwrap(store.product("etunnel.shortdomain.2"))
        await store.purchase(two)
        XCTAssertEqual(store.notice, "2-Character Subdomain unlocked.")
        XCTAssertEqual(api.me?.shortDomainRecords.count, 1)
        XCTAssertEqual(api.me?.shortDomainRecords.first?.len, 2)
        XCTAssertEqual(api.me?.shortDomainRecords.first?.lengthText, "2 characters")
        XCTAssertNil(api.me?.shortDomainRecords.first?.registeredName, "the purchase has no name until it is picked")

        try await api.addDomain("ab")
        XCTAssertEqual(api.lastAction, "domain ab added")
        XCTAssertTrue(api.me?.domains.contains { $0.name == "ab" } ?? false)
        XCTAssertEqual(api.me?.shortDomainRecord(named: "ab")?.registeredName, "ab", "the purchase is spent on the name it registered")

        // Everything the server accepted is finished; nothing waits for a retry.
        // finish() settles asynchronously in the StoreKit daemon, so poll briefly.
        let unfinished = await unfinishedCount(settlesTo: 0)
        XCTAssertEqual(unfinished, 0)
    }

    /// Counts `Transaction.unfinished`, retrying until it reaches `expected`
    /// (the daemon applies finish() a moment after the call returns).
    private func unfinishedCount(settlesTo expected: Int, timeout: TimeInterval = 5) async -> Int {
        let deadline = Date().addingTimeInterval(timeout)
        while true {
            var count = 0
            for await _ in Transaction.unfinished {
                count += 1
            }
            if count == expected || Date() > deadline {
                return count
            }
            try? await Task.sleep(nanoseconds: 100_000_000)
        }
    }

    /// Buying Pro while Starter is active is an upgrade: it takes effect at
    /// once. With the levels as in App Store Connect (Pro = 1, Starter = 2) the
    /// StoreKit environment hands back the new Pro transaction; the assertion
    /// stays about the app's honesty - the notice names what the server
    /// actually granted - so it also holds where an environment answers with
    /// another transaction of the group.
    func testInGroupUpgradeNoticeMatchesGrantedProduct() async throws {
        try await configure(#"{"reset": true}"#)
        let api = APIClient(baseURL: mock)
        await api.signIn("test-key")
        let store = StoreManager(api: api)
        await store.load()
        await store.purchase(try XCTUnwrap(store.product("etunnel.starter.monthly")))
        XCTAssertEqual(api.me?.tier, "starter")

        await store.purchase(try XCTUnwrap(store.product("etunnel.pro.monthly")))
        XCTAssertNil(store.errorMessage)
        let granted = try XCTUnwrap(api.me?.subscription?.productId)
        let grantedProduct = try XCTUnwrap(store.product(granted))
        XCTAssertTrue(store.notice?.hasPrefix(grantedProduct.displayName) == true,
                      "\(store.notice ?? "nil") does not describe \(granted)")
        XCTAssertEqual(api.me?.tier, granted == "etunnel.pro.monthly" ? "pro" : "starter")
    }

    /// Polls until `condition` holds (the StoreKit daemon delivers a renewal
    /// a moment after the accelerated period ends).
    private func waitUntil(timeout: TimeInterval = 10, _ condition: () async -> Bool) async -> Bool {
        let deadline = Date().addingTimeInterval(timeout)
        while Date() < deadline {
            if await condition() { return true }
            try? await Task.sleep(nanoseconds: 500_000_000)
        }
        return await condition()
    }

    /// Buying Starter while Pro runs is a downgrade. The StoreKit environment
    /// (Pro = level 1, Starter = level 2, as in App Store Connect) confirms the
    /// purchase at once but hands back the group's CURRENT transaction - the
    /// Pro one, with its original expiry - and records Starter as the renewal
    /// preference. The Starter transaction itself only arrives with the
    /// renewal, through `Transaction.updates`. So nothing may switch the
    /// account at the tap: it stays Pro until the period ends and then
    /// changes without another tap.
    func testDowngradeKeepsProUntilThePeriodEnds() async throws {
        try await configure(#"{"reset": true}"#)
        session.timeRate = .monthlyRenewalEveryThirtySeconds
        let api = APIClient(baseURL: mock)
        await api.signIn("test-key")
        let store = StoreManager(api: api)
        await store.load()
        await store.purchase(try XCTUnwrap(store.product("etunnel.pro.monthly")))
        XCTAssertEqual(api.me?.tier, "pro")
        let group = try XCTUnwrap(store.product("etunnel.pro.monthly")?.subscription?.subscriptionGroupID)
        let statusBefore = try await Product.SubscriptionInfo.status(for: group).first
        let before = try XCTUnwrap(statusBefore)
        guard case .verified(let runningBefore) = before.transaction else {
            return XCTFail("the subscription status is not verified")
        }

        await store.purchase(try XCTUnwrap(store.product("etunnel.starter.monthly")))
        XCTAssertNil(store.errorMessage)
        // The tap changed nothing yet: the account and the notice stay on Pro.
        XCTAssertEqual(api.me?.tier, "pro")
        XCTAssertEqual(api.me?.subscription?.productId, "etunnel.pro.monthly")
        XCTAssertFalse(store.notice?.hasPrefix("Starter") == true, "\(store.notice ?? "nil") names a plan that is not running")
        XCTAssertEqual(store.notice, "Pro plan active.")

        // The downgrade is on record as the plan of the next period.
        let statusAfter = try await Product.SubscriptionInfo.status(for: group).first
        let after = try XCTUnwrap(statusAfter)
        guard case .verified(let runningAfter) = after.transaction,
              case .verified(let renewal) = after.renewalInfo else {
            return XCTFail("the subscription status is not verified")
        }
        XCTAssertEqual(runningAfter.productID, "etunnel.pro.monthly")
        XCTAssertEqual(runningAfter.expirationDate, runningBefore.expirationDate, "the running period was not cut short")
        XCTAssertEqual(renewal.currentProductID, "etunnel.pro.monthly")
        XCTAssertEqual(renewal.autoRenewPreference, "etunnel.starter.monthly")
        XCTAssertTrue(renewal.willAutoRenew)

        // At the period end the Starter transaction arrives through
        // `Transaction.updates` and the account changes by itself.
        let switched = await waitUntil(timeout: 50) { api.me?.tier == "starter" }
        XCTAssertTrue(switched, "the account never changed to Starter (tier \(api.me?.tier ?? "nil"))")
        XCTAssertEqual(api.me?.subscription?.productId, "etunnel.starter.monthly")
        var entitlements: [String] = []
        for await result in Transaction.currentEntitlements {
            if case .verified(let t) = result { entitlements.append(t.productID) }
        }
        XCTAssertEqual(entitlements, ["etunnel.starter.monthly"])
    }

    /// The records follow the server's list: a name a record holds bypasses
    /// the plan quota (the server's TryClaimDomain rule, mirrored by the
    /// mock), other names hit the quota 403, a removed name stays reserved
    /// for its record (restore) and a lapsed record is not offered any more.
    func testShortDomainRecordsAndPlanQuota() async throws {
        try await configure(#"{"reset": true}"#)
        let api = APIClient(baseURL: mock)
        await api.signIn("test-key")
        XCTAssertTrue(api.me?.shortDomainRecords.isEmpty ?? false)

        // Free plan: one slot, no record - the second long name is 403.
        try await api.addDomain("webhook")
        do {
            try await api.addDomain("api2")
            XCTFail("expected the plan-quota 403")
        } catch let error as APIError {
            XCTAssertEqual(error.status, 403)
        }

        // A bought 3-character name bypasses the quota.
        let future = ISO8601DateFormatter().string(from: Date().addingTimeInterval(10 * 86400))
        try await configure(#"{"shortDomains": [{"len": 3, "expiresAt": "\#(future)"}]}"#)
        try await api.refreshMe()
        XCTAssertEqual(api.me?.shortDomainRecords.count, 1)
        XCTAssertEqual(api.me?.shortDomainRecords.first?.len, 3)
        XCTAssertEqual(api.me?.shortDomainRecords.first?.lengthText, "3 characters")
        XCTAssertFalse(api.me?.shortDomainRecords.first?.isRenewable ?? true, "ten days ahead is outside the renewal window")
        try await api.addDomain("dev")
        XCTAssertTrue(api.me?.domains.contains { $0.name == "dev" } ?? false)
        XCTAssertEqual(api.me?.shortDomainRecord(named: "dev")?.registeredName, "dev")
        XCTAssertTrue(api.me?.shortDomainRecord(named: "dev")?.summary().hasPrefix("dev · until ") == true, api.me?.shortDomainRecord(named: "dev")?.summary() ?? "nil")

        // One purchase is one name: a second 3-character name is another
        // purchase, also once the first was removed.
        XCTAssertEqual(api.me?.shortDomainStock(len: 3)?.total, 47_952)
        do {
            try await api.addDomain("api")
            XCTFail("expected the second name to need its own purchase")
        } catch let error as APIError {
            XCTAssertEqual(error.status, 402)
            XCTAssertEqual(error.product, "short-domain-3")
        }
        try await api.removeDomain("dev")
        XCTAssertFalse(api.me?.domains.contains { $0.name == "dev" } ?? true)
        XCTAssertTrue(api.me?.shortDomainRecord(named: "dev")?.isReleased ?? false, "the removal keeps the record and reserves the name")
        XCTAssertTrue(api.me?.shortDomainRecord(named: "dev")?.summary().hasPrefix("dev · removed · until ") == true)
        do {
            try await api.addDomain("api")
            XCTFail("a released record only covers its own name")
        } catch let error as APIError {
            XCTAssertEqual(error.status, 402)
        }
        // Restore: the record still covers its own name.
        try await api.addDomain("dev")
        XCTAssertTrue(api.me?.domains.contains { $0.name == "dev" } ?? false)
        XCTAssertFalse(api.me?.shortDomainRecord(named: "dev")?.isReleased ?? true)

        // Lapsed: the server released the name and lists no record, the UI
        // must not offer it either.
        try await configure(#"{"shortDomains": [{"len": 3, "name": "dev", "expiresAt": "2020-01-01T00:00:00Z"}]}"#)
        try await api.refreshMe()
        XCTAssertTrue(api.me?.shortDomainRecords.isEmpty ?? false, "a lapsed record is not listed")
        XCTAssertTrue(Me.needsShortDomainEntitlement("ab"))
        XCTAssertFalse(Me.needsShortDomainEntitlement("abcd"))
    }

    /// A renewal: the record reports its window, the app starts the renewal
    /// on the server, the purchase of the length extends the SAME record, and
    /// a cancelled sheet takes the renewal back.
    func testShortDomainRenewalExtendsTheRecord() async throws {
        try await configure(#"{"reset": true}"#)
        let api = APIClient(baseURL: mock)
        await api.signIn("test-key")
        let soon = ISO8601DateFormatter().string(from: Date().addingTimeInterval(2 * 86400))
        try await configure(#"{"shortDomains": [{"len": 2, "name": "ab", "expiresAt": "\#(soon)"}]}"#)
        try await api.refreshMe()
        let record = try XCTUnwrap(api.me?.shortDomainRecord(named: "ab"))
        XCTAssertTrue(record.isRenewable, "the last five days open the renewal window")
        XCTAssertNil(record.renewalOpensAt)
        XCTAssertEqual(record.storeKitProductID, "etunnel.shortdomain.2")
        XCTAssertTrue(record.summary().hasPrefix("ab · until "))

        // Outside the window: the record names the date, the server's 409 too.
        let later = ISO8601DateFormatter().string(from: Date().addingTimeInterval(20 * 86400))
        try await configure(#"{"shortDomains": [{"len": 2, "name": "ab", "expiresAt": "\#(later)"}]}"#)
        try await api.refreshMe()
        XCTAssertFalse(api.me?.shortDomainRecord(named: "ab")?.isRenewable ?? true)
        XCTAssertNotNil(api.me?.shortDomainRecord(named: "ab")?.renewalOpensAt)
        do {
            try await api.requestDomainRenew("ab")
            XCTFail("expected the renewal-window 409")
        } catch let error as APIError {
            XCTAssertEqual(error.status, 409)
            XCTAssertNotNil(error.renewalOpensAt, "the 409 names when the window opens")
        }

        // Inside the window: start the renewal, buy the length, the record moves.
        try await configure(#"{"shortDomains": [{"len": 2, "name": "ab", "expiresAt": "\#(soon)"}]}"#)
        try await api.requestDomainRenew("ab")
        try await api.refreshMe()
        XCTAssertTrue(api.me?.shortDomainRecord(named: "ab")?.isRenewing ?? false)
        let store = StoreManager(api: api)
        await store.load()
        await store.purchase(try XCTUnwrap(store.product("etunnel.shortdomain.2")), renewing: "ab")
        XCTAssertNil(store.errorMessage)
        XCTAssertTrue(store.notice?.hasPrefix("ab renewed until ") == true, store.notice ?? "nil")
        let renewed = try XCTUnwrap(api.me?.shortDomainRecord(named: "ab"))
        XCTAssertEqual(api.me?.shortDomainRecords.count, 1, "the renewal extends the record instead of adding one")
        XCTAssertEqual(renewed.registeredName, "ab")
        XCTAssertFalse(renewed.isRenewing)
        XCTAssertFalse(renewed.isRenewable, "the new expiry is outside the window")
        let unfinished = await unfinishedCount(settlesTo: 0)
        XCTAssertEqual(unfinished, 0)

        // A backed-out renewal: the intent is taken back, nothing waits for a purchase.
        try await configure(#"{"shortDomains": [{"len": 2, "name": "ab", "expiresAt": "\#(soon)"}]}"#)
        try await api.requestDomainRenew("ab")
        try await api.cancelDomainRenew("ab")
        try await api.refreshMe()
        XCTAssertFalse(api.me?.shortDomainRecord(named: "ab")?.isRenewing ?? true)
    }

    /// Finite supply: a sold-out length is refused before StoreKit opens a
    /// sheet, and the server's 409 (the last unit gone between the check and
    /// the purchase) leaves the transaction unfinished until the next sync
    /// applies it.
    func testSoldOutLengthIsNotPurchased() async throws {
        try await configure(#"{"reset": true, "soldOut": [2]}"#)
        let api = APIClient(baseURL: mock)
        await api.signIn("test-key")
        XCTAssertEqual(api.me?.shortDomainStock(len: 1)?.text, "36 of 36 left")
        XCTAssertEqual(api.me?.shortDomainStock(len: 2)?.soldOut, true)
        let store = StoreManager(api: api)
        await store.load()
        await store.purchase(try XCTUnwrap(store.product("etunnel.shortdomain.2")))
        XCTAssertEqual(store.errorMessage, "Sold out: every 2-character name is taken. Names return to the store when a purchase expires.")
        XCTAssertNil(store.notice)
        XCTAssertTrue(api.me?.shortDomainRecords.isEmpty ?? false)

        try await configure(#"{"reset": true, "soldOutOnVerify": [2]}"#)
        await store.purchase(try XCTUnwrap(store.product("etunnel.shortdomain.2")))
        XCTAssertTrue(store.errorMessage?.hasPrefix("sold out") == true, "\(store.errorMessage ?? "nil")")
        XCTAssertTrue(api.me?.shortDomainRecords.isEmpty ?? false, "a sold-out purchase grants nothing yet")
        let waiting = await unfinishedCount(settlesTo: 1)
        XCTAssertEqual(waiting, 1, "the purchase waits for a name instead of being finished")

        try await configure(#"{"soldOutOnVerify": []}"#)
        await store.syncEntitlements(force: true)
        XCTAssertEqual(store.notice, "Purchase restored.")
        XCTAssertEqual(api.me?.shortDomainRecords.first?.len, 2)
        let settled = await unfinishedCount(settlesTo: 0)
        XCTAssertEqual(settled, 0)
    }

    func testPurchaseSurvivesServerOutage() async throws {
        try await configure(#"{"reset": true}"#)
        let api = APIClient(baseURL: mock)
        await api.signIn("test-key")
        let store = StoreManager(api: api)
        await store.load()
        let starter = try XCTUnwrap(store.product("etunnel.starter.monthly"))

        // Server down for verification: the transaction must stay unfinished.
        try await configure(#"{"failVerify": true}"#)

        await store.purchase(starter)
        XCTAssertEqual(api.me?.tier, "free", "nothing applied while the server fails")
        var unfinished = 0
        for await _ in Transaction.unfinished {
            unfinished += 1
        }
        XCTAssertEqual(unfinished, 1, "an unverified purchase is not finished")

        // Server back: the next sync re-sends it and finishes it.
        try await configure(#"{"failVerify": false}"#)
        await store.syncEntitlements(force: true)
        XCTAssertEqual(store.notice, "Purchase restored.")
        XCTAssertEqual(api.me?.tier, "starter")
        unfinished = 0
        for await _ in Transaction.unfinished {
            unfinished += 1
        }
        XCTAssertEqual(unfinished, 0)
    }
}
