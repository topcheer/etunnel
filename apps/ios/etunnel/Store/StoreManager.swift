import Foundation
import StoreKit

enum StoreError: LocalizedError {
    case unverified

    var errorDescription: String? {
        switch self {
        case .unverified:
            return "StoreKit could not verify the transaction with Apple."
        }
    }
}

/// StoreKit 2 front end for the etunnel plans. Every verified transaction is
/// sent to `POST /api/billing/apple/verify` and `finish()`ed only after the
/// server accepted it, so a purchase is never lost while the server is down.
@MainActor
final class StoreManager: ObservableObject {
    enum Plan: String, CaseIterable {
        case starter = "etunnel.starter.monthly"
        case pro = "etunnel.pro.monthly"
    }
    enum ShortDomain: String, CaseIterable {
        case one = "etunnel.shortdomain.1"
        case two = "etunnel.shortdomain.2"
        case three = "etunnel.shortdomain.3"
    }

    static let planIDs = Plan.allCases.map(\.rawValue)
    static let shortDomainIDs = ShortDomain.allCases.map(\.rawValue)
    static let productIDs = planIDs + shortDomainIDs

    /// Server product id (`short-domain-<n>`) for a StoreKit short-domain product.
    static func serverProductID(_ storeKitID: String) -> String? {
        guard storeKitID.hasPrefix("etunnel.shortdomain.") else { return nil }
        return "short-domain-" + storeKitID.dropFirst("etunnel.shortdomain.".count)
    }

    /// The name length (1...3) a short-domain StoreKit product unlocks.
    static func nameLength(_ storeKitID: String) -> Int? {
        serverProductID(storeKitID).flatMap { Int($0.dropFirst("short-domain-".count)) }
    }

    /// StoreKit product for a server `short-domain-<n>` id (the 402 body).
    static func storeKitProductID(forServerProduct id: String) -> String? {
        guard id.hasPrefix("short-domain-") else { return nil }
        return "etunnel.shortdomain." + id.dropFirst("short-domain-".count)
    }

    @Published private(set) var products: [Product] = []
    @Published private(set) var isLoading = false
    @Published private(set) var purchasingID: String?
    @Published var notice: String?
    @Published var errorMessage: String?
    /// Product the Tunnels tab wants the user to look at (402 on a short name).
    @Published var focusProductID: String?

    let api: APIClient
    private var updates: Task<Void, Never>?
    private var updatesStarted = false
    private var didSync = false

    init(api: APIClient) {
        self.api = api
    }

    deinit {
        updates?.cancel()
    }

    /// The `Transaction.updates` listener starts with the first store access so
    /// a process that never reaches the store (a unit-test host) leaves
    /// StoreKit untouched until the test's SKTestSession is in place.
    private func startUpdates() {
        guard !updatesStarted else { return }
        updatesStarted = true
        updates = Task.detached { [weak self] in
            for await result in Transaction.updates {
                await self?.receive(result)
            }
        }
    }

    func product(_ id: String) -> Product? {
        products.first { $0.id == id }
    }

    var planProducts: [Product] {
        Self.planIDs.compactMap { product($0) }
    }

    var shortDomainProducts: [Product] {
        Self.shortDomainIDs.compactMap { product($0) }
    }

    func load() async {
        startUpdates()
        guard products.isEmpty else { return }
        await reload()
    }

    func reload() async {
        guard !isLoading else { return }
        isLoading = true
        defer { isLoading = false }
        do {
            products = try await Product.products(for: Self.productIDs)
            errorMessage = nil
        } catch {
            errorMessage = "Could not load products: \(error.localizedDescription)"
        }
    }

    /// Buys a product. With `renewing`, the purchase extends the named short
    /// subdomain instead of adding one: the renewal was started on the server
    /// before the sheet opened, so it needs no free name of that length, and
    /// a cancelled sheet takes the renewal back.
    func purchase(_ product: Product, renewing name: String? = nil) async {
        startUpdates()
        guard purchasingID == nil else { return }
        guard api.isSignedIn else {
            errorMessage = "Sign in on the Account tab first so the purchase is linked to your etunnel account."
            return
        }
        purchasingID = product.id
        defer { purchasingID = nil }
        do {
            // A short-domain length can sell out: ask the server right before
            // the sheet, so the last unit is not promised twice. A renewal
            // only extends a name that is already sold, so it cannot sell out.
            if let n = Self.nameLength(product.id), name == nil {
                _ = try? await api.refreshMe()
                if api.me?.shortDomainStock(len: n)?.soldOut == true {
                    errorMessage = "Sold out: every \(n)-character name is taken. Names return to the store when a purchase expires."
                    return
                }
            }
            let token = try await api.appStoreToken()
            let result = try await product.purchase(options: [.appAccountToken(token)])
            switch result {
            case .success(let verification):
                switch verification {
                case .verified(let transaction):
                    let outcome = try await redeem(verification)
                    if let name {
                        notice = renewedMessage(name, outcome: outcome)
                    } else {
                        notice = successMessage(productID: transaction.productID, outcome: outcome)
                    }
                case .unverified(_, let error):
                    errorMessage = "StoreKit could not verify the transaction: \(error.localizedDescription)"
                    if let name { try? await api.cancelDomainRenew(name) }
                }
            case .userCancelled:
                // Nobody paid: the renewal must not wait for a purchase that
                // never comes.
                if let name { try? await api.cancelDomainRenew(name) }
            case .pending:
                notice = name == nil
                    ? "Purchase waiting for approval (Ask to Buy)."
                    : "Renewal waiting for approval (Ask to Buy)."
            @unknown default:
                break
            }
        } catch {
            // A 409 "sold out" (the last unit went between the check and the
            // purchase) carries the server's wording for the buyer; the
            // transaction stays unfinished and the next sync applies it once
            // a name is free.
            errorMessage = (error as? APIError)?.message ?? error.localizedDescription
            if let name { try? await api.cancelDomainRenew(name) }
        }
    }

    /// The renewal's outcome: the new expiry when the server reported it,
    /// else the record's, else that it went through.
    private func renewedMessage(_ name: String, outcome: AppleVerifyResult) -> String {
        let until = GoDate.meaningful(outcome.expiresAt)
            ?? api.me?.shortDomainRecord(named: name)?.expiry
        if let until {
            return "\(name) renewed until \(until.formatted(date: .abbreviated, time: .omitted))."
        }
        return "\(name) renewed."
    }

    func restore() async {
        do {
            try await AppStore.sync()
            notice = "Purchases restored."
        } catch {
            errorMessage = "Could not restore: \(error.localizedDescription)"
            return
        }
        await syncEntitlements(force: true)
    }

    /// Re-sends unfinished transactions and current entitlements once per
    /// launch (or after a restore); the server applies each at most once.
    func syncEntitlements(force: Bool = false) async {
        startUpdates()
        guard api.isSignedIn, force || !didSync else { return }
        didSync = true
        var unfinished: [VerificationResult<Transaction>] = []
        for await result in Transaction.unfinished {
            if case .verified = result {
                unfinished.append(result)
            }
        }
        for result in unfinished {
            do {
                let outcome = try await redeem(result)
                notice = "Purchase \(outcome.status == "active" ? "restored" : outcome.status)."
            } catch {
                errorMessage = "A pending purchase could not be confirmed yet: \((error as? APIError)?.message ?? error.localizedDescription)"
            }
        }
        for await result in Transaction.currentEntitlements {
            guard case .verified(let transaction) = result,
                  Self.planIDs.contains(transaction.productID),
                  transaction.revocationDate == nil
            else { continue }
            _ = try? await redeem(result)
        }
    }

    /// Sends a verified StoreKit transaction (its JWS) to etunnel; finishes
    /// it once the server accepted it. The JWS lives on the VerificationResult.
    func redeem(_ result: VerificationResult<Transaction>) async throws -> AppleVerifyResult {
        guard case .verified(let transaction) = result else {
            throw StoreError.unverified
        }
        let outcome = try await api.verifyApple(result.jwsRepresentation)
        await transaction.finish()
        try? await api.refreshMe()
        return outcome
    }

    private func receive(_ result: VerificationResult<Transaction>) async {
        _ = try? await redeem(result)
    }

    /// Names the transaction the server accepted, not the button that was
    /// tapped: for an in-group upgrade StoreKit can hand back the group's
    /// existing subscription, and the account then holds that one.
    private func successMessage(productID: String, outcome: AppleVerifyResult) -> String {
        let name = product(productID)?.displayName ?? productID
        if outcome.status == "active" {
            if let tier = outcome.tier {
                return "\(name) plan active."
            }
            return "\(name) unlocked."
        }
        if outcome.status == "revoked" {
            return "\(name) was refunded."
        }
        return "\(name): \(outcome.status)."
    }
}
