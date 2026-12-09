import StoreKit
import SwiftUI

struct StoreView: View {
    @EnvironmentObject private var api: APIClient
    @ObservedObject var store: StoreManager
    var openAccount: () -> Void

    var body: some View {
        NavigationStack {
            List {
                if let notice = store.notice {
                    Section {
                        Label(notice, systemImage: "checkmark.circle.fill")
                            .foregroundStyle(.green)
                            .font(.callout)
                    }
                }
                if let error = store.errorMessage {
                    Section {
                        Label(error, systemImage: "exclamationmark.triangle.fill")
                            .foregroundStyle(.red)
                            .font(.callout)
                    }
                }
                if !api.isSignedIn {
                    Section {
                        VStack(alignment: .leading, spacing: 8) {
                            Text("Sign in first so purchases are linked to your etunnel account.")
                                .font(.callout)
                            Button("Go to Account", action: openAccount)
                                .buttonStyle(.bordered)
                        }
                    }
                }
                Section("Plans") {
                    if store.isLoading && store.products.isEmpty {
                        HStack { Spacer(); ProgressView(); Spacer() }
                    } else if store.planProducts.isEmpty {
                        Text("Plans are not available right now.")
                            .foregroundStyle(.secondary)
                    }
                    ForEach(store.planProducts, id: \.id) { product in
                        ProductRow(
                            product: product,
                            caption: periodCaption(product),
                            isCurrent: isCurrentPlan(product),
                            purchasingID: store.purchasingID
                        ) {
                            await store.purchase(product)
                        }
                    }
                }
                Section {
                    if store.shortDomainProducts.isEmpty && !store.isLoading {
                        Text("Short subdomains are not available right now.")
                            .foregroundStyle(.secondary)
                    }
                    ForEach(store.shortDomainProducts, id: \.id) { product in
                        shortDomainRow(product)
                    }
                } header: {
                    Text("Short subdomains")
                } footer: {
                    shortDomainFooter
                }
                Section {
                    Button("Restore Purchases") {
                        Task { await store.restore() }
                    }
                    .disabled(!api.isSignedIn)
                } footer: {
                    Text("Payment is charged to your Apple ID. Subscriptions renew monthly until cancelled in Settings → Apple ID → Subscriptions.")
                }
            }
            .navigationTitle("Store")
            .task {
                await store.load()
                // Stock counts move with every purchase: read them fresh.
                _ = try? await api.refreshMe()
            }
            .refreshable {
                await store.reload()
                _ = try? await api.refreshMe()
            }
        }
    }

    private func isCurrentPlan(_ product: Product) -> Bool {
        guard let sub = api.me?.subscription, sub.source == "apple" else { return false }
        return sub.productId == product.id && api.me?.activeExpiry != nil
    }

    /// One short-subdomain product. The number in the product is the NAME
    /// LENGTH it unlocks (1-3 characters), not a quantity - the row says so
    /// with an example, because "1 costs more than 3" reads as reversed
    /// otherwise. The supply is finite, so the caption shows what is left
    /// and a sold-out length has no buy button.
    private func shortDomainRow(_ product: Product) -> some View {
        let n = StoreManager.nameLength(product.id) ?? 0
        let stock = n > 0 ? api.me?.shortDomainStock(len: n) : nil
        return ProductRow(
            product: product,
            title: n > 0 ? "\(n)-character name" : product.displayName,
            subtitle: n > 0 ? "Register one \(n)-character subdomain, e.g. \(example(n)).\(base)" : product.description,
            caption: stock.map { "\($0.text) · 30 days" } ?? "One purchase · 30 days",
            isCurrent: false,
            purchasingID: store.purchasingID,
            highlighted: store.focusProductID == product.id,
            soldOut: stock?.soldOut == true
        ) {
            await store.purchase(product)
        }
    }

    private var shortDomainFooter: Text {
        let prices = store.shortDomainProducts.compactMap { product in
            StoreManager.nameLength(product.id).map { "\($0) char\($0 == 1 ? "" : "s") \(product.displayPrice)" }
        }.joined(separator: " · ")
        return Text("The number is the name's length, not a quantity: shorter names are rarer, so they cost more."
                    + (prices.isEmpty ? "" : " Prices: " + prices + ".")
                    + " The supply is finite - " + supplyText + " exist - and one purchase registers one name of that length for 30 days, under Tunnels → Custom subdomains. Renew it there in the last 5 days to keep the name.")
    }

    /// "36 one-, 1,296 two- and 47,952 three-character names", from the
    /// server's inventory (the fallback is the server's own supply table).
    private var supplyText: String {
        func total(_ n: Int) -> Int {
            api.me?.shortDomainStock(len: n)?.total ?? [1: 36, 2: 1_296, 3: 47_952][n]!
        }
        return "\(total(1).formatted()) one-, \(total(2).formatted()) two- and \(total(3).formatted()) three-character names"
    }

    private func example(_ n: Int) -> String {
        ["a", "ai", "dev"][max(1, min(3, n)) - 1]
    }

    private var base: String { api.subdomainBase ?? "t.etun.uk" }

    private func periodCaption(_ product: Product) -> String {
        if let subscription = product.subscription {
            switch subscription.subscriptionPeriod.unit {
            case .month: return "\(subscription.subscriptionPeriod.value) month\(subscription.subscriptionPeriod.value == 1 ? "" : "s") · cancels anytime"
            case .year: return "\(subscription.subscriptionPeriod.value) year\(subscription.subscriptionPeriod.value == 1 ? "" : "s") · cancels anytime"
            default: return "Recurring · cancels anytime"
            }
        }
        return "One-time purchase"
    }
}

struct ProductRow: View {
    let product: Product
    /// Overrides for the StoreKit display name/description (the consumable
    /// rows spell out what the product's number means).
    var title: String?
    var subtitle: String?
    let caption: String
    let isCurrent: Bool
    let purchasingID: String?
    var highlighted = false
    /// No buy button: every name of this length is taken.
    var soldOut = false
    let buy: () async -> Void

    var body: some View {
        HStack(alignment: .center, spacing: 12) {
            VStack(alignment: .leading, spacing: 3) {
                Text(title ?? product.displayName)
                    .font(.headline)
                Text(subtitle ?? product.description)
                    .font(.caption)
                    .foregroundStyle(.secondary)
                Text(caption)
                    .font(.caption2)
                    .foregroundStyle(.secondary)
            }
            .frame(maxWidth: .infinity, alignment: .leading)
            if isCurrent {
                Text("Current plan")
                    .font(.caption.weight(.semibold))
                    .foregroundStyle(.green)
            } else if purchasingID == product.id {
                ProgressView()
            } else if soldOut {
                Text("Sold out")
                    .font(.caption.weight(.semibold))
                    .foregroundStyle(.secondary)
                    .accessibilityIdentifier("soldout.\(product.id)")
            } else {
                Button(product.displayPrice) {
                    Task { await buy() }
                }
                .buttonStyle(.borderedProminent)
                .disabled(purchasingID != nil)
                .accessibilityIdentifier("buy.\(product.id)")
            }
        }
        .listRowBackground(highlighted ? Color.yellow.opacity(0.15) : (isCurrent ? Color.green.opacity(0.08) : nil))
    }
}
