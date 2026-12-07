import XCTest
@testable import etunnel

/// Sign in with Apple (the app's only login) and device registration against
/// scripts/mock-api.py on 127.0.0.1:8787.
@MainActor
final class AppleSignInTests: XCTestCase {
    private let mock = URL(string: "http://127.0.0.1:8787")!

    override func setUpWithError() throws {
        continueAfterFailure = false
        // The keychain outlives the app: start every test signed out.
        Keychain.delete()
    }

    private func mockCall(_ method: String, _ path: String, body: [String: Any]? = nil, key: String? = nil) async throws -> (Data, Int) {
        var request = URLRequest(url: mock.appendingPathComponent(path))
        request.httpMethod = method
        if let key {
            request.setValue("Bearer \(key)", forHTTPHeaderField: "Authorization")
        }
        if let body {
            request.httpBody = try JSONSerialization.data(withJSONObject: body)
            request.setValue("application/json", forHTTPHeaderField: "Content-Type")
        }
        let (data, response) = try await URLSession.shared.data(for: request)
        return (data, (response as? HTTPURLResponse)?.statusCode ?? 0)
    }

    private func reset() async throws {
        _ = try await mockCall("POST", "__mock/config", body: ["reset": true])
    }

    /// What `/__mock/debug` reports (registered devices, signed-in Apple user).
    private func mockState() async throws -> [String: Any] {
        let (data, status) = try await mockCall("GET", "__mock/debug", key: "test-key")
        XCTAssertEqual(status, 200)
        return try XCTUnwrap(JSONSerialization.jsonObject(with: data) as? [String: Any])
    }

    /// An identity token with Apple's claims; the mock decodes it without
    /// checking the signature (the real server's check is covered in
    /// server/auth_apple_native_test.go).
    private func identityToken(sub: String, nonce: String, email: String? = "ada@example.com") -> String {
        func b64(_ value: Any) -> String {
            Data(try! JSONSerialization.data(withJSONObject: value)).base64EncodedString().replacingOccurrences(of: "+", with: "-").replacingOccurrences(of: "/", with: "_").replacingOccurrences(of: "=", with: "")
        }
        var claims: [String: Any] = [
            "iss": "https://appleid.apple.com", "aud": "dev.ggcode.etunnel", "sub": sub,
            "nonce": AppleSignInNonce.sha256(nonce),
            "iat": Date().timeIntervalSince1970, "exp": Date().addingTimeInterval(600).timeIntervalSince1970,
        ]
        if let email { claims["email"] = email; claims["email_verified"] = true }
        return b64(["alg": "ES256"]) + "." + b64(claims) + ".sig"
    }

    func testNonceIsRandomAndHashedLikeAppleExpects() {
        XCTAssertEqual(AppleSignInNonce.sha256("hello"),
                       "2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824")
        XCTAssertNotEqual(AppleSignInNonce.make(), AppleSignInNonce.make())
    }

    /// A tap while the system sheet is still opening starts a second request.
    /// Its nonce replaced the first request's, so the first request's token
    /// was posted with the wrong raw nonce (the real server: "nonce mismatch").
    func testOverlappingAuthorizationRequestsShareOneNonce() {
        var session = AppleSignInSession()
        let first = session.start()
        XCTAssertEqual(session.start(), first, "the overlapping request reuses the first nonce")
        XCTAssertEqual(session.pending, 2)

        session.end() // the second request fails with -7071 and answers first
        XCTAssertEqual(session.start(), first, "one request is still in flight")
        session.end()
        session.end()
        XCTAssertEqual(session.pending, 0)

        XCTAssertNotEqual(session.start(), first, "all requests answered: a fresh nonce")
    }

    func testEndNeverMakesThePendingCountNegative() {
        var session = AppleSignInSession()
        session.end()
        XCTAssertEqual(session.pending, 0)
        XCTAssertNotEqual(session.start(), "", "a stray end() must not disable nonce generation")
    }

    func testSignInWithAppleExchangesTheTokenForTheAccountKey() async throws {
        try await reset()
        let api = APIClient(baseURL: mock)

        await api.signInWithApple(identityToken: identityToken(sub: "apple-user-1", nonce: "nonce-1"),
                                   nonce: "nonce-1", name: "Ada Lovelace")
        XCTAssertNil(api.lastError)
        let key = try XCTUnwrap(api.apiKey, "the server's key becomes the session credential")
        XCTAssertEqual(api.me?.email, "ada@example.com")
        XCTAssertEqual(api.me?.provider, "apple")
        XCTAssertEqual(Keychain.read(), key, "a relaunch signs in on its own")
        let state = try await mockState()
        let identity = try XCTUnwrap(state["identity"] as? [String: Any])
        XCTAssertEqual(identity["name"] as? String, "Ada Lovelace")

        // Returning user: no email, no name in the second token - same account.
        await api.signInWithApple(identityToken: identityToken(sub: "apple-user-1", nonce: "nonce-2", email: nil),
                                   nonce: "nonce-2", name: "")
        XCTAssertEqual(api.me?.email, "ada@example.com")
        XCTAssertEqual(api.apiKey, key)

        // The stored key is what the next launch boots with.
        let relaunched = APIClient(baseURL: mock)
        XCTAssertTrue(relaunched.isSignedIn)
        await relaunched.bootstrap()
        XCTAssertEqual(relaunched.me?.email, "ada@example.com")
        XCTAssertNil(relaunched.lastError)
    }

    func testSignInWithAppleRejectsAMismatchedNonce() async throws {
        try await reset()
        let api = APIClient(baseURL: mock)
        await api.signInWithApple(identityToken: identityToken(sub: "apple-user-1", nonce: "nonce-1"),
                                   nonce: "another-nonce", name: "Ada")
        XCTAssertNil(api.apiKey, "a rejected token must not open a session")
        XCTAssertNil(Keychain.read())
        XCTAssertNotNil(api.lastError)
    }

    func testDeviceRegistrationRoundTrip() async throws {
        try await reset()
        let api = APIClient(baseURL: mock)
        await api.signIn("test-key")
        let token = String(repeating: "ab", count: 32)

        try await api.registerDevice(token: token.uppercased())
        var state = try await mockState()
        XCTAssertEqual(state["devices"] as? [String], [token], "tokens are stored lowercase, as APNs and the server expect them")

        try await api.registerDevice(token: token)
        state = try await mockState()
        XCTAssertEqual((state["devices"] as? [String])?.count, 1, "re-registering never duplicates a device")

        try await api.removeDevice(token: token)
        state = try await mockState()
        XCTAssertEqual((state["devices"] as? [String])?.isEmpty, true)

        do {
            try await api.registerDevice(token: "not-hex")
            XCTFail("expected the server's 400")
        } catch let error as APIError {
            XCTAssertEqual(error.status, 400)
        }
    }
}
