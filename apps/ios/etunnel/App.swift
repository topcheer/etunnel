import SwiftUI

@main
struct etunnelApp: App {
    // AppDelegate only relays the APNs device token (Push/PushRegistration.swift).
    @UIApplicationDelegateAdaptor(AppDelegate.self) private var appDelegate
    @StateObject private var api = APIClient.shared
    @StateObject private var store = StoreManager(api: APIClient.shared)

    var body: some Scene {
        WindowGroup {
            RootView()
                .environmentObject(api)
                .environmentObject(store)
        }
    }
}

struct RootView: View {
    @EnvironmentObject private var api: APIClient
    @EnvironmentObject private var store: StoreManager
    @State private var tab = 0

    var body: some View {
        TabView(selection: $tab) {
            HomeView(openStore: { tab = 2 }, openAccount: { tab = 3 })
                .tabItem { Label("Home", systemImage: "house") }
                .tag(0)
            TunnelsView(store: store, openStore: { tab = 2 })
                .tabItem { Label("Tunnels", systemImage: "point.3.connected.trianglepath.dotted") }
                .tag(1)
            StoreView(store: store, openAccount: { tab = 3 })
                .tabItem { Label("Store", systemImage: "bag") }
                .tag(2)
            AccountView()
                .tabItem { Label("Account", systemImage: "person.crop.circle") }
                .tag(3)
        }
        .task {
            // As a unit-test host the app stays idle: the tests drive their own
            // APIClient/StoreManager after creating the StoreKit test session.
            guard NSClassFromString("XCTestCase") == nil else { return }
            await api.bootstrap()
            await store.load()
            await store.syncEntitlements()
            PushRegistration.shared.start()
        }
    }
}
