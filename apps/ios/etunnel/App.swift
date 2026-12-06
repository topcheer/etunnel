import SwiftUI

@main
struct etunnelApp: App {
    var body: some Scene {
        WindowGroup {
            RootView()
        }
    }
}

struct RootView: View {
    var body: some View {
        TabView {
            PlaceholderView(title: "Home", systemImage: "house")
            PlaceholderView(title: "Tunnels", systemImage: "point.3.connected.trianglepath.dotted")
            PlaceholderView(title: "Store", systemImage: "bag")
            PlaceholderView(title: "Account", systemImage: "person.crop.circle")
        }
    }
}

struct PlaceholderView: View {
    let title: String
    let systemImage: String
    var body: some View {
        NavigationStack {
            VStack(spacing: 12) {
                Image(systemName: systemImage).font(.system(size: 40)).foregroundStyle(.secondary)
                Text(title).font(.title2.bold())
                Text("etunnel companion").foregroundStyle(.secondary)
            }
            .frame(maxWidth: .infinity, maxHeight: .infinity)
            .navigationTitle(title)
        }
    }
}
