import AuthenticationServices
import CryptoKit
import Security
import SwiftUI

/// The app's only login: Sign in with Apple. The server maps the Apple
/// identity to the etunnel account and answers with its API key
/// (`APIClient.signInWithApple`); there is no key or email to type.
struct SignInView: View {
    @EnvironmentObject private var api: APIClient
    @EnvironmentObject private var store: StoreManager
    @Environment(\.colorScheme) private var colorScheme
    @State private var busy = false
    @State private var nonce = ""

    var body: some View {
        Form {
            Section {
                SignInWithAppleButton(.signIn) { request in
                    // The raw nonce is kept for the completion handler; Apple
                    // embeds its SHA-256 in the identity token, so the server
                    // can tell this request from a replayed token.
                    nonce = AppleSignInNonce.make()
                    request.nonce = AppleSignInNonce.sha256(nonce)
                    request.requestedScopes = [.fullName, .email]
                } onCompletion: { result in
                    Task { await handle(result) }
                }
                .signInWithAppleButtonStyle(colorScheme == .dark ? .white : .black)
                .frame(height: 44)
                .accessibilityIdentifier("account.signInWithApple")
                if busy { ProgressView() }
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

    private func handle(_ result: Result<ASAuthorization, Error>) async {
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
            await api.signInWithApple(identityToken: token, nonce: nonce, name: name)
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
