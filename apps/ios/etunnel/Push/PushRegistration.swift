import UIKit
import UserNotifications

/// Brings the APNs device token into `PushRegistration`.
final class AppDelegate: NSObject, UIApplicationDelegate {
    func application(_ application: UIApplication, didRegisterForRemoteNotificationsWithDeviceToken deviceToken: Data) {
        NotificationCenter.default.post(
            name: PushRegistration.tokenNotification,
            object: deviceToken.map { String(format: "%02x", $0) }.joined())
    }

    func application(_ application: UIApplication, didFailToRegisterForRemoteNotificationsWithError error: Error) {
        // Expected on the simulator and on devices without push; nothing to register.
    }
}

/// Registers this device for the account's tunnel notifications
/// (`POST /api/me/devices`, server/notify.go). Tokens are re-delivered on
/// every launch, so nothing is persisted here.
@MainActor
final class PushRegistration {
    static let shared = PushRegistration()
    static let tokenNotification = Notification.Name("dev.ggcode.etunnel.apnsToken")

    private let api: APIClient
    private var token: String?
    private var observer: NSObjectProtocol?
    private var requesting = false

    private init() {
        api = APIClient.shared
    }

    /// Hooks the token callback and registers when already signed in.
    func start() {
        guard observer == nil else { return }
        observer = NotificationCenter.default.addObserver(forName: Self.tokenNotification, object: nil, queue: .main) { note in
            guard let token = note.object as? String else { return }
            Task { @MainActor in await PushRegistration.shared.received(token) }
        }
        enable()
    }

    /// Asks for a device token whenever an account is signed in. Alert
    /// delivery is provisional: pushes land in Notification Center quietly and
    /// the user promotes them to banners in Settings - no prompt at launch.
    func enable() {
        guard api.isSignedIn, NSClassFromString("XCTestCase") == nil else { return }
        UIApplication.shared.registerForRemoteNotifications()
        guard !requesting else { return }
        requesting = true
        UNUserNotificationCenter.current().requestAuthorization(options: [.alert, .sound, .badge, .provisional]) { _, _ in
            DispatchQueue.main.async {
                PushRegistration.shared.requesting = false
                UIApplication.shared.registerForRemoteNotifications()
            }
        }
    }

    /// Drops this device from the account before the API key goes away.
    func signOut() async {
        guard let token, api.isSignedIn else { return }
        try? await api.removeDevice(token: token)
    }

    private func received(_ token: String) async {
        self.token = token
        guard api.isSignedIn else { return }
        do {
            try await api.registerDevice(token: token)
        } catch {
            // Transient (offline, server restart): the next launch registers again.
        }
    }
}
