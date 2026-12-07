import StoreKit
import SwiftUI

struct TunnelsView: View {
    @EnvironmentObject private var api: APIClient
    @ObservedObject var store: StoreManager
    var openStore: () -> Void

    @State private var tunnels: [Tunnel] = []
    @State private var loading = false
    @State private var error: String?
    @State private var newDomain = ""
    /// A 402 on the typed name: the premium purchase that unlocks it.
    @State private var premium: Premium?
    /// A 403 on the typed name: the plan's custom-subdomain quota is full.
    @State private var quotaFull = false

    struct Premium: Equatable {
        let product: String
    }

    var body: some View {
        NavigationStack {
            List {
                if let error = error {
                    Section { Text(error).foregroundStyle(.red).font(.callout) }
                }
                if let action = api.lastAction {
                    Section { Text(action).font(.callout).foregroundStyle(.secondary) }
                }
                Section("Live tunnels") {
                    if loading && tunnels.isEmpty {
                        HStack { Spacer(); ProgressView(); Spacer() }
                    } else if tunnels.isEmpty {
                        Text("No tunnels running. Start one with the etunnel CLI or SDK using your API key.")
                            .foregroundStyle(.secondary)
                            .font(.callout)
                    }
                    ForEach(tunnels) { tunnel in
                        TunnelRow(tunnel: tunnel)
                    }
                    if !tunnels.isEmpty {
                        Button("Close all tunnels", role: .destructive) {
                            Task { await close() }
                        }
                    }
                }
                customSubdomains
            }
            .navigationTitle("Tunnels")
            .task { await refresh() }
            .refreshable { await refresh() }
            .onChange(of: newDomain) { _ in
                premium = nil
                quotaFull = false
            }
        }
    }

    // MARK: Custom subdomains

    private var customSubdomains: some View {
        Section {
            ForEach(api.me?.domains ?? [], id: \.name) { domain in
                VStack(alignment: .leading, spacing: 2) {
                    Text(domain.name)
                    Text(domain.url)
                        .font(.caption)
                        .foregroundStyle(.secondary)
                }
                .swipeActions {
                    Button("Remove", role: .destructive) {
                        Task { await remove(domain.name) }
                    }
                }
            }
            addRow
            if let me = api.me, let limits = me.limits {
                // The short-subdomain purchase sits outside the plan quota, so
                // only the other names count against it.
                Text("\(me.planDomains.count) of \(limits.customDomains) plan subdomain\(limits.customDomains == 1 ? "" : "s") used" + suffixNote)
                    .font(.caption)
                    .foregroundStyle(.secondary)
            }
            if let short = api.me?.activePaidShort {
                HStack(alignment: .top, spacing: 10) {
                    Image(systemName: "tag.fill")
                        .foregroundStyle(.purple)
                        .padding(.top, 2)
                    VStack(alignment: .leading, spacing: 2) {
                        Text("Short subdomain included")
                            .font(.callout.weight(.semibold))
                        // One purchase covers exactly one name: either the one
                        // it registered, or the one still to pick.
                        if let name = short.registeredName {
                            Text("\(displayName(name)) is registered under your short-subdomain purchase (\(short.lengthText)), until \(shortDate(short)). Remove it to pick a different name of that length.")
                                .font(.caption)
                                .foregroundStyle(.secondary)
                        } else {
                            Text("Register one \(short.lengthText) name in addition to the plan quota, until \(shortDate(short)).")
                                .font(.caption)
                                .foregroundStyle(.secondary)
                        }
                    }
                }
                .accessibilityIdentifier("tunnels.shortEntitlement")
            }
            if let premium = premium,
               let storeKitID = StoreManager.storeKitProductID(forServerProduct: premium.product),
               let product = store.product(storeKitID) {
                VStack(alignment: .leading, spacing: 8) {
                    Text("\"\(typedName)\" is a premium \(typedName.count) character\(typedName.count == 1 ? "" : "s") name.")
                        .font(.callout)
                    if api.me?.shortDomainStock(len: typedName.count)?.soldOut == true {
                        // Finite supply: nothing to buy until a name is released.
                        Text("Sold out: every \(typedName.count)-character name is taken. Names return to the store when a purchase expires.")
                            .font(.caption)
                            .foregroundStyle(.secondary)
                    } else {
                        Text("Buy \(product.displayName) (\(product.displayPrice)) to register it for 30 days.")
                            .font(.caption)
                            .foregroundStyle(.secondary)
                        Button("Buy \(product.displayName) · \(product.displayPrice)") {
                            Task { await buyThenAdd(product) }
                        }
                        .buttonStyle(.borderedProminent)
                        .disabled(store.purchasingID != nil)
                        .accessibilityIdentifier("tunnels.buyPremium")
                    }
                }
            } else if quotaFull, let me = api.me, let limits = me.limits {
                VStack(alignment: .leading, spacing: 8) {
                    Text("\(me.tierName) holds \(limits.customDomains) custom subdomain\(limits.customDomains == 1 ? "" : "s"), and all are in use.")
                        .font(.callout)
                    Button("Upgrade in the App Store") { openStore() }
                        .buttonStyle(.borderedProminent)
                }
            }
        } header: {
            Text("Custom subdomains")
        } footer: {
            Text(base == nil
                 ? "Names are registered under your account and can be used by the etunnel CLI and SDKs."
                 : "Names live under .\(base!). 1-3 character names are premium: buy the matching length in the Store.")
        }
    }

    private var addRow: some View {
        HStack(spacing: 8) {
            TextField("add a name", text: $newDomain)
                .textInputAutocapitalization(.never)
                .autocorrectionDisabled()
                .submitLabel(.done)
                .onSubmit { Task { await add() } }
                .accessibilityIdentifier("tunnels.domainField")
            if let base = base {
                Text("." + base)
                    .font(.callout)
                    .foregroundStyle(.secondary)
                    .lineLimit(1)
                    .minimumScaleFactor(0.6)
            }
            Button("Add") {
                Task { await add() }
            }
            .buttonStyle(.bordered)
            .disabled(typedName.isEmpty || store.purchasingID != nil)
            .accessibilityIdentifier("tunnels.addDomain")
        }
    }

    private var typedName: String {
        newDomain.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
    }

    private var base: String? { api.subdomainBase }

    /// A subdomain as the user types it - with the base when it is known.
    private func displayName(_ name: String) -> String {
        base.map { "\(name).\($0)" } ?? name
    }

    private var suffixNote: String {
        guard let short = api.me?.activePaidShort else { return "" }
        if let name = short.registeredName { return " · + 1 short (\(name))" }
        return " · + 1 short (\(short.lengthText))"
    }

    private func shortDate(_ short: Me.PaidShort) -> String {
        (GoDate.meaningful(short.expiresAt) ?? Date()).formatted(date: .abbreviated, time: .omitted)
    }

    // MARK: Actions

    private func refresh() async {
        loading = true
        defer { loading = false }
        do {
            tunnels = try await api.tunnels()
            error = nil
        } catch {
            self.error = (error as? APIError)?.message ?? error.localizedDescription
        }
    }

    private func close() async {
        do {
            try await api.closeTunnels()
            await refresh()
        } catch {
            self.error = (error as? APIError)?.message ?? error.localizedDescription
        }
    }

    /// Adds the typed name. A 402 turns into the purchase offer for the
    /// matching length, a 403 into the plan's quota notice; anything else is
    /// shown verbatim (invalid name, taken by another account).
    private func add() async {
        let name = typedName
        guard !name.isEmpty else { return }
        do {
            try await api.addDomain(name)
            premium = nil
            quotaFull = false
            newDomain = ""
            error = nil
        } catch let apiError as APIError {
            switch apiError.status {
            case 402:
                // Premium short name without an entitlement: offer the matching IAP.
                premium = Premium(product: apiError.product ?? "")
                if let storeKitID = StoreManager.storeKitProductID(forServerProduct: apiError.product ?? "") {
                    store.focusProductID = storeKitID
                }
                error = nil
            case 403:
                quotaFull = true
                error = nil
            default:
                self.error = apiError.message
            }
        } catch {
            self.error = error.localizedDescription
        }
    }

    /// The premium offer's button: buy the entitlement, then finish the add
    /// the user came for instead of making them type the name again.
    private func buyThenAdd(_ product: Product) async {
        let name = typedName
        await store.purchase(product)
        // The Store tab shows store.errorMessage; this tab must say it too
        // (sold out, not signed in), or the tapped button does nothing.
        if let message = store.errorMessage { error = message }
        guard api.me?.activePaidShort != nil else { return } // cancelled, failed or still pending
        error = nil
        newDomain = name
        await add()
    }

    private func remove(_ name: String) async {
        do {
            try await api.removeDomain(name)
            error = nil
        } catch {
            self.error = (error as? APIError)?.message ?? error.localizedDescription
        }
    }
}

struct TunnelRow: View {
    let tunnel: Tunnel

    var body: some View {
        VStack(alignment: .leading, spacing: 4) {
            HStack {
                Text(tunnel.subdomain)
                    .font(.headline)
                if tunnel.custom {
                    Text("custom")
                        .font(.caption2)
                        .padding(.horizontal, 6)
                        .padding(.vertical, 2)
                        .background(Color.secondary.opacity(0.15))
                        .clipShape(Capsule())
                }
                Spacer()
                Text(tunnel.live ? "live" : "ended")
                    .font(.caption)
                    .foregroundStyle(tunnel.live ? .green : .secondary)
            }
            Link(tunnel.url, destination: URL(string: tunnel.url) ?? URL(string: "https://t.etun.uk")!)
                .font(.caption)
            HStack(spacing: 12) {
                Label("\(tunnel.requests)", systemImage: "arrow.down.circle")
                Label("\(tunnel.visitors)", systemImage: "person.2")
                Label(bytes(tunnel.bytesIn + tunnel.bytesOut), systemImage: "arrow.up.arrow.down.circle")
            }
            .font(.caption)
            .foregroundStyle(.secondary)
        }
        .padding(.vertical, 2)
    }

    private func bytes(_ n: Int) -> String {
        ByteCountFormatter.string(fromByteCount: Int64(n), countStyle: .file)
    }
}
