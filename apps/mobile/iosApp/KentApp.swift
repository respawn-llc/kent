import KentShared
import SwiftUI

@main
struct KentApp: App {
    private let graph = AppGraphKt.createAppGraph(directory: URL.applicationSupportDirectory.path, debug: _isDebugAssertConfiguration())
    var body: some Scene {
        WindowGroup {
            AppRootView(graph: graph).ignoresSafeArea()
        }
    }
}

private struct AppRootView: UIViewControllerRepresentable {
    let graph: AppGraph
    func makeUIViewController(context: Context) -> UIViewController {
        AppViewControllerKt.AppViewController(graph: graph) {
            KotlinBoolean(value: [.zeroToTwentyThree, .oneToTwentyFour].contains(Locale.autoupdatingCurrent.hourCycle))
        }
    }

    func updateUIViewController(_ controller: UIViewController, context: Context) {}
}
