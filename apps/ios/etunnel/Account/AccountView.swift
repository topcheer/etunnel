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

struct SignInView: View {
    @EnvironmentObject private var api: APIClient
    @EnvironmentObject private var store: StoreManager
    @State private var key = ""
    @State private var busy = false

    var body: some View {
        Form {
            Section {
                SecureField("API key", text: $key)
                    .textInputAutocapitalization(.never)
                    .autocorrectionDisabled()
                    .accessibilityIdentifier("account.apiKey")
                Button {
                    Task { await signIn() }
                } label: {
                    if busy { ProgressView() } else { Text("Sign in") }
                }
                .disabled(key.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty || busy)
                .accessibilityIdentifier("account.signIn")
            } header: {
                Text("API key")
            } footer: {
                Text("Paste the API key of your etunnel account. The web dashboard shows it after logging in.")
            }
            if let error = api.lastError {
                Section { Text(error).foregroundStyle(.red).font(.callout) }
            }
            Section {
                Link("Open t.etun.uk to get your key", destination: URL(string: "https://t.etun.uk/login")!)
            }
        }
    }

    private func signIn() async {
        busy = true
        defer { busy = false }
        await api.signIn(key)
        if api.isSignedIn {
            key = ""
            await store.syncEntitlements(force: true)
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
                    if let short = me.paidShort, GoDate.meaningful(short.expiresAt) != nil {
                        LabeledContent("Short subdomains", value: "up to \(short.len) character\(short.len == 1 ? "" : "s") until \(short.expiresAt?.formatted(date: .abbreviated, time: .omitted) ?? "")")
                    }
                }
                if let limits = me.limits {
                    Section("Limits") {
                        LabeledContent("Tunnels", value: "\(me.tunnels?.active ?? 0) of \(limits.maxTunnels) running")
                        LabeledContent("Tunnel lifetime", value: ttlText(limits.ttlSeconds))
                        LabeledContent("Bandwidth", value: "\(limits.bandwidthMbps) Mbps")
                        LabeledContent("Custom subdomains", value: "\(me.domains.count) of \(limits.customDomains)")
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
                    Text("Use this key with the etunnel CLI and SDKs.")
                }
            }
            Section {
                Button("Sign out", role: .destructive) { api.signOut() }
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
