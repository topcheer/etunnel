import AuthenticationServices
import CryptoKit
import Security
import SwiftUI

/// The app's only login: Sign in with Apple. The server maps the Apple
/// identity to the etunnel account and answers with its API key
/// (`APIClient.signInWithApple`); there is no key or email to type.
struct SignInView: View {
    @EnvironmentObject private var api: APIClient

    var body: some View {
        Form {
            Section {
                AppleSignInButton()
            } header: {
                Text("Sign in with Apple")
            } footer: {
                Text("Your Apple ID is your etunnel account. Plans, purchases and subdomains stay with it on every device.")
            }
            if let error = api.lastError {
                Section { Text(error).foregroundStyle(.red).font(.callout) }
            }
        }
    }
}

/// The Sign in with Apple button with its nonce bookkeeping and the
/// post-sign-in hooks (entitlement sync, push). Shared by the Account tab
/// and the logged-out home.
struct AppleSignInButton: View {
    @EnvironmentObject private var api: APIClient
    @EnvironmentObject private var store: StoreManager
    @Environment(\.colorScheme) private var colorScheme
    @State private var busy = false
    @State private var session = AppleSignInSession()
    var height: CGFloat = 44

    var body: some View {
        SignInWithAppleButton(.signIn) { request in
            // Apple embeds the request nonce's SHA-256 in the
            // identity token, so the server can tell this request
            // from a replayed token. Overlapping requests share one
            // raw nonce (AppleSignInSession): the completion is not
            // told which request it answers.
            request.nonce = AppleSignInNonce.sha256(session.start())
            request.requestedScopes = [.fullName, .email]
        } onCompletion: { result in
            Task { await handle(result) }
        }
        .signInWithAppleButtonStyle(colorScheme == .dark ? .white : .black)
        .frame(height: height)
        .overlay {
            if busy { ProgressView() }
        }
        .accessibilityIdentifier("account.signInWithApple")
    }

    private func handle(_ result: Result<ASAuthorization, Error>) async {
        session.end()
        switch result {
        case .failure(let error as ASAuthorizationError) where error.code == .canceled:
            return // the user dismissed the sheet - not an error
        case .failure(let error):
            api.lastError = error.localizedDescription
        case .success(let authorization):
            guard let credential = authorization.credential as? ASAuthorizationAppleIDCredential,
                  let data = credential.identityToken,
                  let token = String(data: data, encoding: .utf8) else {
                api.lastError = "Apple did not return an identity token. Please try again."
                return
            }
            busy = true
            defer { busy = false }
            let name = [credential.fullName?.givenName, credential.fullName?.familyName]
                .compactMap { $0 }.joined(separator: " ")
            await api.signInWithApple(identityToken: token, nonce: session.raw, name: name)
            if api.isSignedIn {
                await store.syncEntitlements(force: true)
                PushRegistration.shared.enable()
            }
        }
    }
}

enum AppleSignInNonce {
    /// 32 random bytes, base64 - unguessable per authorization request.
    static func make() -> String {
        var bytes = [UInt8](repeating: 0, count: 32)
        _ = SecRandomCopyBytes(kSecRandomDefault, bytes.count, &bytes)
        return Data(bytes).base64EncodedString()
    }

    /// Hex SHA-256, the form Apple puts in the identity token's `nonce` claim.
    static func sha256(_ raw: String) -> String {
        SHA256.hash(data: Data(raw.utf8)).map { String(format: "%02x", $0) }.joined()
    }
}

/// Nonce bookkeeping for the sign-in button. The button starts a new
/// authorization request on every tap and a tap while the system sheet is
/// still opening starts a second one - AuthKit fails that with -7071, but
/// only after the app minted its nonce. The completion does not say which
/// request it answers, so one raw nonce "for the next completion" handed
/// the server the second request's nonce for the first request's token
/// ("nonce mismatch", seen on a real Apple account in the simulator).
/// Overlapping requests share a nonce instead; a fresh one is minted only
/// once none is in flight.
struct AppleSignInSession {
    /// The raw nonce every request in flight hashed into `request.nonce`.
    private(set) var raw = ""
    /// Requests started and not yet answered (success, failure, cancel).
    private(set) var pending = 0

    mutating func start() -> String {
        if pending == 0 {
            raw = AppleSignInNonce.make()
        }
        pending += 1
        return raw
    }

    mutating func end() {
        pending = max(0, pending - 1)
    }
}
