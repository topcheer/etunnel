import SwiftUI

struct HomeView: View {
    @EnvironmentObject private var api: APIClient
    var openStore: () -> Void
    var openAccount: () -> Void

    var body: some View {
        NavigationStack {
            List {
                Section {
                    if let me = api.me {
                        VStack(alignment: .leading, spacing: 6) {
                            Text(me.tierName)
                                .font(.largeTitle.bold())
                            Text(me.email)
                                .foregroundStyle(.secondary)
                            if let expiry = me.activeExpiry {
                                Text(planLine(me, expiry))
                                    .foregroundStyle(.secondary)
                            } else if me.tier == "free" {
                                Text("Free plan · 3-hour tunnels")
                                    .foregroundStyle(.secondary)
                            }
                        }
                        .padding(.vertical, 4)
                    } else if api.isSignedIn {
                        HStack { Spacer(); ProgressView(); Spacer() }
                    } else {
                        Button("Sign in with your API key", action: openAccount)
                            .buttonStyle(.borderedProminent)
                    }
                }
                if let me = api.me, let limits = me.limits {
                    Section("Limits") {
                        LabeledContent("Tunnels", value: "\(me.tunnels?.active ?? 0) of \(limits.maxTunnels) running")
                        LabeledContent("Tunnel lifetime", value: ttlText(limits.ttlSeconds))
                        LabeledContent("Bandwidth", value: "\(limits.bandwidthMbps) Mbps")
                        LabeledContent("Custom subdomains", value: "\(me.domains.count) of \(limits.customDomains)")
                    }
                }
                Section {
                    Button("Upgrade in the App Store", action: openStore)
                } footer: {
                    Text("Starter and Pro plans and short subdomains are sold as in-app purchases.")
                }
            }
            .navigationTitle("etunnel")
            .refreshable { try? await api.refreshMe() }
        }
    }

    private func planLine(_ me: Me, _ expiry: Date) -> String {
        if let sub = me.subscription, sub.source == "apple", sub.autoRenew {
            return "Renews \(expiry.formatted(date: .abbreviated, time: .shortened))"
        }
        return "Active until \(expiry.formatted(date: .abbreviated, time: .shortened))"
    }

    private func ttlText(_ seconds: Int) -> String {
        if seconds % 86400 == 0 { return "\(seconds / 86400) day\(seconds == 86400 ? "" : "s")" }
        if seconds % 3600 == 0 { return "\(seconds / 3600) hour\(seconds == 3600 ? "" : "s")" }
        return "\(seconds) s"
    }
}
