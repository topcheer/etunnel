import StoreKit
import SwiftUI

struct TunnelsView: View {
    @EnvironmentObject private var api: APIClient
    @ObservedObject var store: StoreManager
    var openStore: () -> Void

    @State private var tunnels: [Tunnel] = []
    @State private var loading = false
    @State private var error: String?
    /// The outcome of the last domain action ("renewed until ...", "removed,
    /// reserved until ..."); nil when there is nothing to say.
    @State private var notice: String?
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
                if let error {
                    Section { Text(error).foregroundStyle(.red).font(.callout) }
                }
                if let notice {
                    Section {
                        Label(notice, systemImage: "checkmark.circle.fill")
                            .foregroundStyle(.green)
                            .font(.callout)
                    }
                }
                // The server's one-line echo of the action; the notice above
                // already says more when there is something to say.
                if let action = api.lastAction, notice == nil {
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
            // Edit mode puts a minus circle on every name: removing one must
            // not depend on discovering the swipe gesture.
            .toolbar {
                ToolbarItem(placement: .navigationBarTrailing) { EditButton() }
            }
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
            // Every registered name has its own remove: swipe, the long-press
            // menu, or the Edit button's minus circles. A 1-3 character name
            // is only released by it - it stays reserved until its purchase
            // expires (see the short-subdomain rows below).
            ForEach(api.me?.domains ?? [], id: \.name) { domain in
                VStack(alignment: .leading, spacing: 2) {
                    Text(domain.name)
                    Text(domain.url)
                        .font(.caption)
                        .foregroundStyle(.secondary)
                }
                .contextMenu {
                    Button("Remove \(domain.name)", role: .destructive) {
                        Task { await remove(domain.name) }
                    }
                }
                .swipeActions {
                    Button("Remove", role: .destructive) {
                        Task { await remove(domain.name) }
                    }
                }
            }
            .onDelete { offsets in
                let names = api.me?.domains ?? []
                for index in offsets where names.indices.contains(index) {
                    Task { await remove(names[index].name) }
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
            ForEach(api.me?.shortDomainRecords ?? []) { record in
                shortDomainRow(record)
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
                 : "Names live under .\(base!). 1-3 character names are premium: buy the matching length in the Store. Each purchase is one name until it expires; a removed one stays reserved for you, and you can renew it here in the last 5 days.")
        }
    }

    /// One short-subdomain purchase: what it holds, until when, and what may
    /// be done with it now - pick its name, restore a removed name, renew.
    private func shortDomainRow(_ record: Me.ShortDomainRecord) -> some View {
        HStack(alignment: .top, spacing: 10) {
            Image(systemName: "tag.fill")
                .foregroundStyle(.purple)
                .padding(.top, 2)
            VStack(alignment: .leading, spacing: 2) {
                if let name = record.registeredName {
                    Text(displayName(name))
                        .font(.callout.weight(.semibold))
                } else {
                    Text("Pick a \(record.lengthText) name")
                        .font(.callout.weight(.semibold))
                }
                Text(recordState(record))
                    .font(.caption)
                    .foregroundStyle(.secondary)
            }
            Spacer(minLength: 8)
            VStack(alignment: .trailing, spacing: 6) {
                if record.isRenewing {
                    ProgressView()
                        .controlSize(.small)
                } else {
                    if record.isReleased, let name = record.registeredName {
                        Button("Restore") {
                            Task { await restore(name) }
                        }
                        .buttonStyle(.bordered)
                        .controlSize(.small)
                        .disabled(store.purchasingID != nil)
                        .accessibilityIdentifier("tunnels.short.restore")
                    }
                    if record.isRenewable {
                        Button("Renew") {
                            Task { await renew(record) }
                        }
                        .buttonStyle(.borderedProminent)
                        .controlSize(.small)
                        .disabled(store.purchasingID != nil)
                        .accessibilityIdentifier("tunnels.short.renew")
                    }
                }
            }
        }
        .accessibilityIdentifier("tunnels.short.\(record.registeredName ?? "pick\(record.len)")")
    }

    /// The record's state in one sentence.
    private func recordState(_ record: Me.ShortDomainRecord) -> String {
        let until = record.expiry?.formatted(date: .abbreviated, time: .omitted) ?? "its expiry"
        var text: String
        if record.registeredName == nil {
            text = "Type its name above and add it - until \(until)."
        } else if record.isReleased {
            text = "Removed - reserved for you until \(until). Restore it, or renew it to keep it."
        } else {
            text = "Yours until \(until). Renew it in the last 5 days to keep it."
        }
        if record.isRenewing {
            text += " Renewal in progress - complete the payment."
        }
        return text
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

    /// The short names in use, for the plan-quota caption.
    private var suffixNote: String {
        let active = api.me?.activeShortDomainRecords ?? []
        let names = active.compactMap(\.registeredName)
        return names.isEmpty ? "" : " · + \(names.count) short (\(names.joined(separator: ", ")))"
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
            notice = nil // the server's "domain x added" echo says it
        } catch let apiError as APIError {
            switch apiError.status {
            case 402:
                // Premium short name without a purchase: offer the matching IAP.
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

    /// Puts a removed short name back in use: its purchase still covers it,
    /// so this is the plain add.
    private func restore(_ name: String) async {
        newDomain = name
        await add()
        if error == nil {
            notice = "\(name) is yours again."
        }
    }

    /// The premium offer's button: buy the purchase, then finish the add
    /// the user came for instead of making them type the name again.
    private func buyThenAdd(_ product: Product) async {
        let name = typedName
        await store.purchase(product)
        // The Store tab shows store.errorMessage; this tab must say it too
        // (sold out, not signed in), or the tapped button does nothing.
        if let message = store.errorMessage { error = message }
        // The purchase landed when it left a record with no name yet.
        let unpicked = api.me?.shortDomainRecords.contains { $0.registeredName == nil && $0.len == name.count } == true
        guard unpicked else { return } // cancelled, failed or still pending
        error = nil
        newDomain = name
        await add()
    }

    /// Renews a short subdomain in its renewal window: the server notes the
    /// renewal, the StoreKit purchase of its length then extends the record.
    private func renew(_ record: Me.ShortDomainRecord) async {
        guard let name = record.registeredName else { return }
        do {
            try await api.requestDomainRenew(name)
        } catch let apiError as APIError {
            if apiError.status == 409, let opens = apiError.renewalOpensAt.flatMap(GoDate.parse) {
                error = "Renewal opens on \(opens.formatted(date: .abbreviated, time: .omitted))."
            } else {
                self.error = apiError.message
            }
            return
        } catch {
            self.error = error.localizedDescription
            return
        }
        guard let product = store.product(record.storeKitProductID) else {
            try? await api.cancelDomainRenew(name)
            error = "The renewal could not start: \(record.storeKitProductID) is not available in the Store."
            return
        }
        await store.purchase(product, renewing: name)
        error = store.errorMessage
        notice = error == nil ? store.notice : nil
    }

    private func remove(_ name: String) async {
        do {
            try await api.removeDomain(name)
            error = nil
            // A short name's record outlives the removal: say so, or the
            // row below looks like the removal failed.
            if let record = api.me?.shortDomainRecord(named: name), record.isReleased, let until = record.expiry {
                notice = "\(name) removed. It stays reserved for you until \(until.formatted(date: .abbreviated, time: .omitted)) - restore or renew it below."
            } else {
                notice = nil
            }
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
