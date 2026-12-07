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
                        ProductRow(
                            product: product,
                            caption: "One purchase · 30 days",
                            isCurrent: false,
                            purchasingID: store.purchasingID,
                            highlighted: store.focusProductID == product.id
                        ) {
                            await store.purchase(product)
                        }
                    }
                } header: {
                    Text("Short subdomains")
                } footer: {
                    Text("A purchase lets this account register a subdomain of that length for 30 days. Register it under Tunnels → Custom subdomains.")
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
            .task { await store.load() }
            .refreshable { await store.reload() }
        }
    }

    private func isCurrentPlan(_ product: Product) -> Bool {
        guard let sub = api.me?.subscription, sub.source == "apple" else { return false }
        return sub.productId == product.id && api.me?.activeExpiry != nil
    }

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
    let caption: String
    let isCurrent: Bool
    let purchasingID: String?
    var highlighted = false
    let buy: () async -> Void

    var body: some View {
        HStack(alignment: .center, spacing: 12) {
            VStack(alignment: .leading, spacing: 3) {
                Text(product.displayName)
                    .font(.headline)
                Text(product.description)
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
