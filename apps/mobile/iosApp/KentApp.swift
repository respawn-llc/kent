import KentShared
import SwiftUI

@main
struct KentApp: App {
    var body: some Scene {
        WindowGroup {
            AppRootView().ignoresSafeArea()
        }
    }
}

private struct AppRootView: UIViewControllerRepresentable {
    func makeUIViewController(context: Context) -> UIViewController {
        AppViewControllerKt.AppViewController()
    }

    func updateUIViewController(_ controller: UIViewController, context: Context) {}
}
