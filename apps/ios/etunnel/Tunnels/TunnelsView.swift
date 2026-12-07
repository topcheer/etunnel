import SwiftUI

struct TunnelsView: View {
    @EnvironmentObject private var api: APIClient
    @ObservedObject var store: StoreManager
    var openStore: () -> Void

    @State private var tunnels: [Tunnel] = []
    @State private var loading = false
    @State private var error: String?
    @State private var newDomain = ""
    @State private var premium: Premium?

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
                Section("Custom subdomains") {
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
                    HStack {
                        TextField("name", text: $newDomain)
                            .textInputAutocapitalization(.never)
                            .autocorrectionDisabled()
                            .accessibilityIdentifier("tunnels.domainField")
                        Button("Add") {
                            Task { await add() }
                        }
                        .disabled(newDomain.trimmingCharacters(in: .whitespaces).isEmpty)
                        .accessibilityIdentifier("tunnels.addDomain")
                    }
                    if let me = api.me, let limits = me.limits {
                        Text("\(me.domains.count) of \(limits.customDomains) used · \(api.baseURL.host ?? "")")
                            .font(.caption)
                            .foregroundStyle(.secondary)
                    }
                    if let premium = premium,
                       let storeKitID = StoreManager.storeKitProductID(forServerProduct: premium.product),
                       let product = store.product(storeKitID) {
                        VStack(alignment: .leading, spacing: 6) {
                            Text("\"\(newDomain)\" is a premium short subdomain. Buy \(product.displayName) access to register it.")
                                .font(.callout)
                            Button("Buy \(product.displayName) · \(product.displayPrice)") {
                                Task { await store.purchase(product) }
                            }
                            .buttonStyle(.borderedProminent)
                        }
                    }
                }
            }
            .navigationTitle("Tunnels")
            .task { await refresh() }
            .refreshable { await refresh() }
            .onChange(of: newDomain) { _ in premium = nil }
        }
    }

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

    private func add() async {
        let name = newDomain.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
        guard !name.isEmpty else { return }
        do {
            try await api.addDomain(name)
            premium = nil
            newDomain = ""
            error = nil
        } catch let apiError as APIError where apiError.status == 402 {
            // Premium short name without an entitlement: offer the matching IAP.
            premium = Premium(product: apiError.product ?? "")
            if let storeKitID = StoreManager.storeKitProductID(forServerProduct: apiError.product ?? "") {
                store.focusProductID = storeKitID
            }
            error = nil
        } catch {
            self.error = (error as? APIError)?.message ?? error.localizedDescription
        }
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
