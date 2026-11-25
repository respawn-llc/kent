import KentShared
import SwiftUI

@main
struct KentApp: App {
    var body: some Scene {
        WindowGroup {
            KentRootView().ignoresSafeArea()
        }
    }
}

private struct KentRootView: UIViewControllerRepresentable {
    func makeUIViewController(context: Context) -> UIViewController {
        KentViewControllerKt.KentViewController()
    }

    func updateUIViewController(_ controller: UIViewController, context: Context) {}
}
