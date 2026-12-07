import SwiftUI

struct HomeView: View {
    @EnvironmentObject private var api: APIClient
    var openStore: () -> Void
    var openAccount: () -> Void

    var body: some View {
        NavigationStack {
            Group {
                if api.isSignedIn {
                    planList
                } else {
                    WelcomeView()
                }
            }
            .navigationTitle(api.isSignedIn ? "etunnel" : "")
            .navigationBarTitleDisplayMode(.inline)
        }
    }

    // MARK: Signed in

    private var planList: some View {
        List {
            Section {
                if let me = api.me {
                    VStack(alignment: .leading, spacing: 6) {
                        HStack(alignment: .firstTextBaseline) {
                            Text(me.tierName)
                                .font(.largeTitle.bold())
                            Spacer()
                            if me.activeExpiry != nil {
                                Text("Active")
                                    .font(.caption.weight(.semibold))
                                    .foregroundStyle(.green)
                            }
                        }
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
                } else {
                    HStack { Spacer(); ProgressView(); Spacer() }
                }
            }
            if let me = api.me, let limits = me.limits {
                Section("Limits") {
                    LabeledContent("Tunnels", value: "\(me.tunnels?.active ?? 0) of \(limits.maxTunnels) running")
                    LabeledContent("Tunnel lifetime", value: ttlText(limits.ttlSeconds))
                    LabeledContent("Bandwidth", value: "\(limits.bandwidthMbps) Mbps")
                    // The short-subdomain purchase sits outside the plan quota.
                    LabeledContent("Custom subdomains", value: "\(me.planDomains.count) of \(limits.customDomains)")
                    if let short = me.activePaidShort {
                        // One purchase is one name: show it once it is picked.
                        LabeledContent("Short subdomain", value: shortValue(short))
                    }
                }
            }
            Section {
                Button("Upgrade in the App Store", action: openStore)
            } footer: {
                Text("Starter and Pro plans and short subdomains are sold as in-app purchases.")
            }
            if let error = api.lastError {
                Section { Text(error).font(.callout).foregroundStyle(.red) }
            }
        }
        .refreshable { try? await api.refreshMe() }
    }

    private func planLine(_ me: Me, _ expiry: Date) -> String {
        if let sub = me.subscription, sub.source == "apple", sub.autoRenew {
            return "Renews \(expiry.formatted(date: .abbreviated, time: .shortened))"
        }
        return "Active until \(expiry.formatted(date: .abbreviated, time: .shortened))"
    }

    private func shortValue(_ short: Me.PaidShort) -> String {
        if let name = short.registeredName { return "\(name) · until \(shortDate(short))" }
        return "\(short.lengthText) · until \(shortDate(short))"
    }

    private func shortDate(_ short: Me.PaidShort) -> String {
        (GoDate.meaningful(short.expiresAt) ?? Date()).formatted(date: .abbreviated, time: .omitted)
    }

    private func ttlText(_ seconds: Int) -> String {
        if seconds % 86400 == 0 { return "\(seconds / 86400) day\(seconds == 86400 ? "" : "s")" }
        if seconds % 3600 == 0 { return "\(seconds / 3600) hour\(seconds == 3600 ? "" : "s")" }
        return "\(seconds) s"
    }
}

/// The logged-out home: what the app does, what the free plan gives, and
/// the one action that starts it. Nothing here needs an account.
struct WelcomeView: View {
    @EnvironmentObject private var api: APIClient
    @Environment(\.colorScheme) private var colorScheme

    var body: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: 24) {
                hero
                commandCard
                features
                freePlan
            }
            .padding(.horizontal, 20)
            .padding(.top, 20)
            .padding(.bottom, 16)
        }
        .background(Color(.systemGroupedBackground))
        // The one action of this screen stays visible without scrolling.
        .safeAreaInset(edge: .bottom, spacing: 0) { signInBar }
        .toolbar(.hidden, for: .navigationBar)
    }

    // MARK: Pieces

    private var hero: some View {
        VStack(alignment: .leading, spacing: 12) {
            AppMark()
            Text("etunnel")
                .font(.system(size: 40, weight: .bold, design: .rounded))
                .foregroundStyle(.primary)
            Text("Your localhost, on the internet.")
                .font(.title3.weight(.semibold))
            Text("Give any local port a public HTTPS URL with one command. No domains, no certificates, no server setup.")
                .font(.body)
                .foregroundStyle(.secondary)
                .fixedSize(horizontal: false, vertical: true)
        }
        .frame(maxWidth: .infinity, alignment: .leading)
    }

    private var commandCard: some View {
        VStack(alignment: .leading, spacing: 10) {
            HStack(spacing: 6) {
                Circle().fill(Color.red.opacity(0.8)).frame(width: 10, height: 10)
                Circle().fill(Color.yellow.opacity(0.8)).frame(width: 10, height: 10)
                Circle().fill(Color.green.opacity(0.8)).frame(width: 10, height: 10)
                Spacer()
                Text("Terminal")
                    .font(.caption2)
                    .foregroundStyle(.white.opacity(0.5))
            }
            Text("$ etunnel 3000")
                .font(.system(.callout, design: .monospaced))
                .foregroundStyle(.white)
            Text("TUNNEL_URL: https://quiet-otter-k7d2x9.t.etun.uk")
                .font(.system(.callout, design: .monospaced))
                .foregroundStyle(.green.opacity(0.9))
            Text("Live for as long as the command runs. No account needed.")
                .font(.caption)
                .foregroundStyle(.white.opacity(0.6))
        }
        .padding(16)
        .frame(maxWidth: .infinity, alignment: .leading)
        .background(
            RoundedRectangle(cornerRadius: 16, style: .continuous)
                .fill(Color(red: 0.09, green: 0.10, blue: 0.13))
        )
    }

    private var features: some View {
        VStack(alignment: .leading, spacing: 18) {
            FeatureRow(icon: "bolt.fill", tint: .blue,
                       title: "Live in seconds",
                       text: "One CLI command or SDK call exposes a local service with TLS handled for you.")
            FeatureRow(icon: "tag.fill", tint: .purple,
                       title: "Custom subdomains",
                       text: "Keep a name like api.t.etun.uk for your account, or buy a short one in the app.")
            FeatureRow(icon: "bell.badge.fill", tint: .orange,
                       title: "Push alerts",
                       text: "Know when a tunnel goes up or down, right on this device.")
        }
    }

    private var freePlan: some View {
        VStack(alignment: .leading, spacing: 8) {
            Text("Free plan")
                .font(.headline)
            Text("3-hour tunnels · 2 concurrent tunnels · 1 Mbps. No credit card.")
                .font(.subheadline)
                .foregroundStyle(.secondary)
            Text("Starter and Pro extend lifetime, bandwidth and subdomains as in-app purchases.")
                .font(.footnote)
                .foregroundStyle(.secondary)
        }
        .padding(16)
        .frame(maxWidth: .infinity, alignment: .leading)
        .background(RoundedRectangle(cornerRadius: 16, style: .continuous).fill(Color(.secondarySystemGroupedBackground)))
    }

    /// Pinned under the scrolling content: visible on the first screen of
    /// every iPhone size, which a button at the end of a long page is not.
    private var signInBar: some View {
        VStack(spacing: 10) {
            AppleSignInButton(height: 50)
            Text("Sign in with Apple is the only login. Plans, purchases and subdomains stay with your Apple ID on every device.")
                .font(.footnote)
                .foregroundStyle(.secondary)
                .multilineTextAlignment(.center)
            if let error = api.lastError {
                Text(error)
                    .font(.callout)
                    .foregroundStyle(.red)
                    .multilineTextAlignment(.center)
            }
        }
        .padding(.horizontal, 20)
        .padding(.top, 12)
        .padding(.bottom, 8)
        .frame(maxWidth: .infinity)
        .background(.bar)
    }
}

/// The app's mark: the tunnel glyph on a rounded gradient tile.
struct AppMark: View {
    var size: CGFloat = 76

    var body: some View {
        ZStack {
            RoundedRectangle(cornerRadius: size * 0.26, style: .continuous)
                .fill(LinearGradient(colors: [.blue, .indigo],
                                     startPoint: .topLeading, endPoint: .bottomTrailing))
                .frame(width: size, height: size)
            Image(systemName: "point.3.connected.trianglepath.dotted")
                .font(.system(size: size * 0.46, weight: .semibold))
                .foregroundStyle(.white)
        }
        .accessibilityHidden(true)
    }
}

struct FeatureRow: View {
    let icon: String
    let tint: Color
    let title: String
    let text: String

    var body: some View {
        HStack(alignment: .top, spacing: 14) {
            Image(systemName: icon)
                .font(.title3.weight(.semibold))
                .foregroundStyle(tint)
                .frame(width: 40, height: 40)
                .background(tint.opacity(0.14), in: RoundedRectangle(cornerRadius: 10, style: .continuous))
            VStack(alignment: .leading, spacing: 3) {
                Text(title)
                    .font(.headline)
                Text(text)
                    .font(.subheadline)
                    .foregroundStyle(.secondary)
                    .fixedSize(horizontal: false, vertical: true)
            }
        }
        .accessibilityElement(children: .combine)
    }
}
