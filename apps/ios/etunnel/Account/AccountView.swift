import SwiftUI
import UIKit

struct AccountView: View {
    @EnvironmentObject private var api: APIClient

    var body: some View {
        NavigationStack {
            Group {
                if api.isSignedIn {
                    SignedInView()
                } else {
                    SignInView()
                }
            }
            .navigationTitle("Account")
        }
    }
}

struct SignedInView: View {
    @EnvironmentObject private var api: APIClient
    @State private var copied = false

    var body: some View {
        Form {
            if let me = api.me {
                Section("Account") {
                    LabeledContent("Email", value: me.email)
                    LabeledContent("Plan", value: me.tierName)
                    if let expiry = me.activeExpiry {
                        LabeledContent(subscriptionLabel(me), value: expiry.formatted(date: .abbreviated, time: .shortened))
                    }
                    if let sub = me.subscription, sub.source == "apple", sub.environment == "Sandbox" {
                        LabeledContent("Environment", value: "Sandbox")
                    }
                    if let short = me.activePaidShort {
                        // One purchase is one name: show it once it is picked.
                        let until = short.expiresAt?.formatted(date: .abbreviated, time: .omitted) ?? ""
                        LabeledContent("Short subdomain", value: short.registeredName.map { "\($0) · until \(until)" } ?? "1 name of \(short.lengthText) · until \(until)")
                    }
                }
                if let limits = me.limits {
                    Section("Limits") {
                        LabeledContent("Tunnels", value: "\(me.tunnels?.active ?? 0) of \(limits.maxTunnels) running")
                        LabeledContent("Tunnel lifetime", value: ttlText(limits.ttlSeconds))
                        LabeledContent("Bandwidth", value: "\(limits.bandwidthMbps) Mbps")
                        // The short-subdomain purchase sits outside the plan quota.
                        LabeledContent("Custom subdomains", value: "\(me.planDomains.count) of \(limits.customDomains)")
                    }
                }
            } else {
                Section { ProgressView() }
            }
            if let error = api.lastError {
                Section { Text(error).foregroundStyle(.red).font(.callout) }
            }
            if let key = api.apiKey {
                Section {
                    HStack {
                        Text(masked(key)).font(.system(.body, design: .monospaced))
                        Spacer()
                        Button(copied ? "Copied" : "Copy") {
                            UIPasteboard.general.string = key
                            copied = true
                        }
                    }
                } header: {
                    Text("API key")
                } footer: {
                    Text("For the etunnel CLI and SDKs. Sign in with Apple on another device and the same account, plans and keys come with it.")
                }
            }
            Section {
                Button("Sign out", role: .destructive) {
                    Task {
                        await PushRegistration.shared.signOut()
                        api.signOut()
                    }
                }
            }
        }
        .task {
            if api.me == nil { try? await api.refreshMe() }
        }
        .refreshable { try? await api.refreshMe() }
    }

    private func subscriptionLabel(_ me: Me) -> String {
        if let sub = me.subscription, sub.source == "apple", sub.autoRenew { return "Renews" }
        return "Active until"
    }

    private func ttlText(_ seconds: Int) -> String {
        if seconds % 86400 == 0 { return "\(seconds / 86400) day\(seconds == 86400 ? "" : "s")" }
        if seconds % 3600 == 0 { return "\(seconds / 3600) hour\(seconds == 3600 ? "" : "s")" }
        return "\(seconds) s"
    }

    private func masked(_ key: String) -> String {
        key.count > 12 ? key.prefix(6) + "…" + key.suffix(4) : "••••••••"
    }
}
