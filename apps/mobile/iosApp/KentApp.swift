import KentShared
import SwiftUI

@main
struct KentApp: App {
    private let host = IosApp()

    var body: some Scene {
        WindowGroup {
            ComposeRoot(host: host)
                .ignoresSafeArea()
        }
    }
}

private struct ComposeRoot: UIViewControllerRepresentable {
    let host: IosApp

    func makeUIViewController(context: Context) -> UIViewController {
        host.viewController()
    }

    func updateUIViewController(_ controller: UIViewController, context: Context) {}
}
