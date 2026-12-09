import Foundation
import Security
import UIKit

// MARK: - Errors

/// A non-2xx answer from the etunnel API (`{"error": "...", ...}`).
struct APIError: LocalizedError {
    let status: Int
    let message: String
    /// Server product id on a 402 "premium subdomain: purchase required".
    var product: String?
    /// RFC3339 date on a 409 "the renewal window is not open yet".
    var renewalOpensAt: String?
    var errorDescription: String? { message }
}

// MARK: - Models (mirror the JSON of server/api_user.go)

struct Me: Codable {
    let email: String
    let name: String
    let provider: String?
    let tier: String
    let tierName: String
    let expiresAt: Date?
    let domains: [DomainView]
    /// Every short-subdomain purchase record (`shortDomains` in /api/me):
    /// one purchase is ONE 1-3 character name until `expiresAt`. The server
    /// lists the live ones only.
    let shortDomains: [ShortDomainRecord]?
    /// Inventory per name length ("1", "2", "3"): the supply of 1-3
    /// character names is finite, a sold-out length cannot be bought.
    let shortDomainStock: [String: ShortDomainStock]?
    let subscription: Subscription?
    let limits: Limits?
    let tunnels: TunnelsCount?

    struct DomainView: Codable, Hashable, Identifiable {
        let name: String
        let url: String
        var id: String { name }
    }
    /// One short-subdomain purchase: a record bound to one name until it
    /// expires. Removing the name keeps the record (the name stays reserved
    /// for its owner until the expiry: restore it, or renew it in the last
    /// five days before the expiry).
    struct ShortDomainRecord: Codable, Identifiable, Hashable {
        let len: Int
        let expiresAt: Date?
        /// The registered name; nil while the purchase has no name yet.
        let name: String?
        /// The owner removed the name: reserved until the expiry, restorable.
        let released: Bool?
        /// The renewal window is open (the last five days).
        let renewable: Bool?
        /// When the renewal window opens (only while it is still shut).
        let renewalOpensAt: Date?
        /// A renewal is being paid for.
        let renewing: Bool?

        var id: String { registeredName ?? "pick-\(len)" }

        var registeredName: String? {
            guard let name, !name.isEmpty else { return nil }
            return name
        }
        var isReleased: Bool { released == true }
        var isRenewable: Bool { renewable == true }
        var isRenewing: Bool { renewing == true }
        /// The expiry while it is still ahead; nil once it lapsed.
        var expiry: Date? {
            guard let date = GoDate.meaningful(expiresAt), date > Date() else { return nil }
            return date
        }
        /// "1 character" / "3 characters": the name length this purchase unlocks.
        var lengthText: String { "\(len) character\(len == 1 ? "" : "s")" }
        /// The StoreKit product that buys or renews this length.
        var storeKitProductID: String { "etunnel.shortdomain.\(len)" }

        /// One line for the Account and Home tabs: "ab · until Jan 8, 2027",
        /// "ab · removed · until …", "1 name of 2 characters · until …".
        func summary() -> String {
            let who = registeredName ?? "1 name of \(lengthText)"
            let state = isReleased ? "removed · " : ""
            if let until = expiry?.formatted(date: .abbreviated, time: .omitted) {
                return "\(who) · \(state)until \(until)"
            }
            return "\(who) · \(state)\(isRenewing ? "renewal in progress" : "expired")"
        }
    }
    struct ShortDomainStock: Codable {
        let total: Int
        let remaining: Int

        var soldOut: Bool { remaining <= 0 }
        /// "35 of 36 left"
        var text: String { "\(remaining.formatted()) of \(total.formatted()) left" }
    }
    struct Subscription: Codable {
        let source: String
        let productId: String?
        let autoRenew: Bool
        let expiresAt: Date?
        let environment: String?
    }
    struct Limits: Codable {
        let customDomains: Int
        let maxTunnels: Int
        let bandwidthMbps: Int
        let ttlSeconds: Int
        let paid: Bool
    }
    struct TunnelsCount: Codable {
        let active: Int
        let max: Int
    }

    /// Expiry that is still in the future; nil when the account has no running period.
    var activeExpiry: Date? {
        guard let e = GoDate.meaningful(expiresAt), e > Date() else { return nil }
        return e
    }

    /// The account's live short-subdomain records (nil-safe: an older
    /// server lists none).
    var shortDomainRecords: [ShortDomainRecord] { shortDomains ?? [] }

    /// The records whose name is in use (a removed one is reserved, not in
    /// use, until its expiry).
    var activeShortDomainRecords: [ShortDomainRecord] {
        shortDomainRecords.filter { $0.registeredName != nil && !$0.isReleased }
    }

    /// The record behind one of the account's short names, if any.
    func shortDomainRecord(named name: String) -> ShortDomainRecord? {
        shortDomainRecords.first { $0.registeredName == name }
    }

    /// Short enough to need the paid entitlement (1-3 characters).
    static func needsShortDomainEntitlement(_ name: String) -> Bool { (1...3).contains(name.count) }

    /// Names outside the short-subdomain purchase: the ones that count
    /// against the plan's custom-subdomain quota.
    var planDomains: [DomainView] { domains.filter { !Self.needsShortDomainEntitlement($0.name) } }

    /// The inventory of one name length (nil on a server without it).
    func shortDomainStock(len: Int) -> ShortDomainStock? { shortDomainStock?[String(len)] }

}

struct Tunnel: Codable, Identifiable {
    let subdomain: String
    let url: String
    let custom: Bool
    let live: Bool
    let started: Date
    let expiresAt: Date?
    let durationSeconds: Int
    let requests: Int
    let bytesIn: Int
    let bytesOut: Int
    let visitors: Int
    var id: String { subdomain + "@" + String(Int(started.timeIntervalSince1970)) }
}

struct AppStoreToken: Codable { let token: String }

/// `POST /api/auth/apple` answer: the account behind the Apple identity and
/// its API key (kept in the keychain; the user never sees or types a key).
struct AppleSignInResponse: Codable {
    let apiKey: String
    let email: String?
    let tier: String?
}

struct AppleVerifyResult: Codable {
    let ok: Bool
    let status: String
    let productId: String?
    let productType: String?
    let environment: String?
    let tier: String?
    let entitlement: String?
    let expiresAt: Date?
}

/// `{ok}` / `{message}` / `{closed}` answers of the action endpoints.
struct ActionResponse: Codable {
    let ok: Bool?
    let message: String?
    let closed: Int?
    var text: String {
        if let message = message { return message }
        if let closed = closed { return "Closed \(closed) tunnel\(closed == 1 ? "" : "s")" }
        return ok == true ? "Done" : ""
    }
}

// MARK: - Dates

enum GoDate {
    private static let formatter: ISO8601DateFormatter = {
        let f = ISO8601DateFormatter()
        f.formatOptions = [.withInternetDateTime]
        return f
    }()

    /// Parses Go's RFC3339Nano output by dropping the fractional seconds.
    static func parse(_ raw: String) -> Date? {
        var text = Substring(raw)
        if let dot = text.firstIndex(of: ".") {
            let rest = text[text.index(after: dot)...]
            if let tz = rest.firstIndex(where: { $0 == "Z" || $0 == "+" || $0 == "-" }) {
                text = text[text.startIndex..<dot] + rest[tz...]
            } else {
                text = text[text.startIndex..<dot] + "Z"
            }
        }
        return formatter.date(from: String(text))
    }

    /// Go's zero time ("0001-01-01T00:00:00Z") is how the server says "none".
    static func meaningful(_ date: Date?) -> Date? {
        guard let date = date, date.timeIntervalSince1970 > 0 else { return nil }
        return date
    }
}

// MARK: - Keychain

enum Keychain {
    private static let service = "dev.ggcode.etunnel"
    private static let account = "api-key"

    static func read() -> String? {
        let query: [String: Any] = [
            kSecClass as String: kSecClassGenericPassword,
            kSecAttrService as String: service,
            kSecAttrAccount as String: account,
            kSecReturnData as String: true,
            kSecMatchLimit as String: kSecMatchLimitOne,
        ]
        var item: CFTypeRef?
        guard SecItemCopyMatching(query as CFDictionary, &item) == errSecSuccess, let data = item as? Data else {
            return nil
        }
        return String(data: data, encoding: .utf8)
    }

    static func write(_ value: String) {
        let base: [String: Any] = [
            kSecClass as String: kSecClassGenericPassword,
            kSecAttrService as String: service,
            kSecAttrAccount as String: account,
        ]
        SecItemDelete(base as CFDictionary)
        var add = base
        add[kSecValueData as String] = Data(value.utf8)
        add[kSecAttrAccessible as String] = kSecAttrAccessibleAfterFirstUnlock
        SecItemAdd(add as CFDictionary, nil)
    }

    static func delete() {
        let query: [String: Any] = [
            kSecClass as String: kSecClassGenericPassword,
            kSecAttrService as String: service,
            kSecAttrAccount as String: account,
        ]
        SecItemDelete(query as CFDictionary)
    }
}

// MARK: - API client

/// JSON client for the `/api/me*` companion surface. Authenticated with the
/// account's API key (`Authorization: Bearer`), minted by Sign in with Apple
/// and stored in the keychain - the only login the app offers.
@MainActor
final class APIClient: ObservableObject {
    static let shared = APIClient()

    let baseURL: URL
    @Published private(set) var apiKey: String?
    @Published private(set) var me: Me?
    @Published var lastError: String?
    @Published var lastAction: String?

    private let session: URLSession
    private let decoder: JSONDecoder

    init(baseURL: URL? = nil) {
        self.baseURL = baseURL ?? Self.configuredBaseURL()
        let cfg = URLSessionConfiguration.default
        cfg.timeoutIntervalForRequest = 20
        session = URLSession(configuration: cfg)
        decoder = JSONDecoder()
        decoder.dateDecodingStrategy = .custom { decoder in
            let raw = try decoder.singleValueContainer().decode(String.self)
            guard let date = GoDate.parse(raw) else {
                throw DecodingError.dataCorrupted(DecodingError.Context(codingPath: decoder.codingPath, debugDescription: "unsupported date \(raw)"))
            }
            return date
        }
        apiKey = Keychain.read()
    }

    /// `-apiBaseURL <url>` (launch argument) points the app at a local server for tests.
    private static func configuredBaseURL() -> URL {
        if let raw = UserDefaults.standard.string(forKey: "apiBaseURL"),
           let url = URL(string: raw), let scheme = url.scheme, !scheme.isEmpty {
            return url
        }
        return URL(string: "https://t.etun.uk")!
    }

    var isSignedIn: Bool { apiKey != nil }
    var tierName: String { me?.tierName ?? "Free" }

    /// The base a custom name is registered under: `t.etun.uk` in
    /// `name.t.etun.uk`. The API host is the tunnel domain itself; nil for
    /// an IP literal (the mock API).
    var subdomainBase: String? {
        guard let host = baseURL.host?.lowercased(), host.contains(".") else { return nil }
        let labels = host.split(separator: ".").map(String.init)
        if labels.allSatisfy({ Int($0) != nil }) { return nil }
        return host
    }

    // MARK: Account

    #if DEBUG
    /// Key sign-in for the hosted tests only (they drive `scripts/mock-api.py`).
    /// Shipping builds have exactly one login: `signInWithApple`.
    func signIn(_ key: String) async {
        let trimmed = key.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmed.isEmpty else { return }
        let previous = apiKey
        apiKey = trimmed
        do {
            try await refreshMe()
            Keychain.write(trimmed)
            lastError = nil
        } catch {
            apiKey = previous
            fail(error)
        }
    }
    #endif

    /// Sign in with Apple: exchanges the identity token for the account's API
    /// key. `nonce` is the raw nonce whose SHA-256 the token carries (the
    /// server rejects a token that does not); `name` is the full name Apple
    /// delivers on the first authorization only.
    func signInWithApple(identityToken: String, nonce: String, name: String) async {
        let previous = apiKey
        apiKey = nil
        do {
            let response: AppleSignInResponse = try decoder.decode(
                AppleSignInResponse.self,
                from: try await raw("POST", "api/auth/apple",
                                    body: ["identityToken": identityToken, "nonce": nonce, "name": name]))
            guard !response.apiKey.isEmpty else {
                throw APIError(status: 200, message: "server returned no API key")
            }
            apiKey = response.apiKey
            try await refreshMe()
            Keychain.write(response.apiKey)
            lastError = nil
        } catch {
            apiKey = previous
            fail(error)
        }
    }

    /// Registers this device's APNs token so tunnel events reach it
    /// (`POST /api/me/devices`). The entitlement pins `aps-environment` to
    /// production for every build, so the environment is always production.
    func registerDevice(token: String) async throws {
        let response: ActionResponse = try await post("api/me/devices", body: [
            "token": token,
            "environment": "production",
            "locale": Locale.current.identifier,
            "name": UIDevice.current.name,
        ])
        if response.ok != true {
            throw APIError(status: 200, message: "device registration was not acknowledged")
        }
    }

    func signOut() {
        Keychain.delete()
        apiKey = nil
        me = nil
        lastError = nil
    }

    /// Refreshes the account; a 401 means the stored key is no longer valid.
    func bootstrap() async {
        guard isSignedIn else { return }
        do {
            try await refreshMe()
        } catch {
            if (error as? APIError)?.status == 401 {
                signOut()
                lastError = "Your Apple ID could not be verified - please sign in again."
            } else {
                fail(error)
            }
        }
    }

    // MARK: Endpoints

    func refreshMe() async throws { me = try await get("api/me") }

    /// The stable UUID sent as StoreKit `appAccountToken`.
    func appStoreToken() async throws -> UUID {
        let response: AppStoreToken = try await get("api/me/appstore-token")
        guard let uuid = UUID(uuidString: response.token) else {
            throw APIError(status: 200, message: "server returned an invalid appAccountToken")
        }
        return uuid
    }

    func verifyApple(_ signedTransaction: String) async throws -> AppleVerifyResult {
        try await post("api/billing/apple/verify", body: ["signedTransaction": signedTransaction])
    }

    func tunnels() async throws -> [Tunnel] { try await get("api/me/tunnels") }

    /// Forgets this device's APNs token (`DELETE /api/me/devices/{token}`).
    func removeDevice(token: String) async throws {
        let response: ActionResponse = try await send("DELETE", "api/me/devices/\(token)")
        if response.ok != true {
            throw APIError(status: 200, message: "device removal was not acknowledged")
        }
    }

    func closeTunnels() async throws {
        let response: ActionResponse = try await post("api/me/close", body: [:])
        lastAction = response.text
    }

    func addDomain(_ name: String) async throws {
        let response: ActionResponse = try await post("api/me/domain", body: ["domain": name])
        lastAction = response.text
        try await refreshMe()
    }

    func removeDomain(_ name: String) async throws {
        let response: ActionResponse = try await send("DELETE", "api/me/domain/\(name)")
        lastAction = response.text
        try await refreshMe()
    }

    /// Starts the renewal of a short subdomain (`POST /api/me/domain/renew`):
    /// the purchase of its length that follows extends the record by a
    /// period. Before the window opens the server answers 409 with the date.
    func requestDomainRenew(_ name: String) async throws {
        let response: ActionResponse = try await post("api/me/domain/renew", body: ["domain": name])
        lastAction = response.text
    }

    /// Takes a renewal back (`DELETE /api/me/domain/renew`) when the user
    /// backed out of the purchase.
    func cancelDomainRenew(_ name: String) async throws {
        let response: ActionResponse = try await send("DELETE", "api/me/domain/renew", body: ["domain": name])
        lastAction = response.text
    }

    // MARK: Transport

    private func fail(_ error: Error) {
        lastError = (error as? APIError)?.message ?? error.localizedDescription
    }

    private func get<T: Decodable>(_ path: String) async throws -> T {
        try await send("GET", path)
    }

    private func post<T: Decodable>(_ path: String, body: [String: Any]) async throws -> T {
        try await send("POST", path, body: body)
    }

    private func send<T: Decodable>(_ method: String, _ path: String, body: [String: Any]? = nil) async throws -> T {
        try decoder.decode(T.self, from: try await raw(method, path, body: body))
    }

    private func raw(_ method: String, _ path: String, body: [String: Any]? = nil) async throws -> Data {
        var request = URLRequest(url: baseURL.appendingPathComponent(path))
        request.httpMethod = method
        request.setValue("application/json", forHTTPHeaderField: "Accept")
        if let apiKey = apiKey {
            request.setValue("Bearer \(apiKey)", forHTTPHeaderField: "Authorization")
        }
        if let body = body {
            request.httpBody = try JSONSerialization.data(withJSONObject: body)
            request.setValue("application/json", forHTTPHeaderField: "Content-Type")
        }
        let (data, response) = try await session.data(for: request)
        let status = (response as? HTTPURLResponse)?.statusCode ?? 0
        guard (200..<300).contains(status) else {
            throw APIError(status: status,
                           message: Self.field(data, "error") ?? "HTTP \(status)",
                           product: Self.field(data, "product"),
                           renewalOpensAt: Self.field(data, "renewalOpensAt"))
        }
        return data
    }

    private static func field(_ data: Data, _ key: String) -> String? {
        guard let object = try? JSONSerialization.jsonObject(with: data) as? [String: Any] else { return nil }
        return object[key] as? String
    }
}
