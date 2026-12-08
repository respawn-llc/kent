import KentShared
import SwiftUI

@main
struct KentApp: App {
    private let host = IosApp(graph: IosGraphKt.createAppGraph(
        directory: URL.applicationSupportDirectory.path,
        debug: _isDebugAssertConfiguration()
    ))

    var body: some Scene {
        WindowGroup {
            AppRootView(host: host)
        }
    }
}

private struct AppRootView: View {
    let host: IosApp
    @State private var regions = IosWindowRegions()

    var body: some View {
        ComposeRoot(host: host, regions: regions)
            .background { ReservedRegionsReader(regions: regions) }
            .ignoresSafeArea()
    }
}

private struct ComposeRoot: UIViewControllerRepresentable {
    let host: IosApp
    let regions: IosWindowRegions

    func makeUIViewController(context: Context) -> UIViewController {
        host.viewController(regions: regions)
    }

    func updateUIViewController(_ controller: UIViewController, context: Context) {}
}

private struct ReservedRegionsReader: UIViewRepresentable {
    let regions: IosWindowRegions

    func makeUIView(context: Context) -> ReservedRegionsView {
        ReservedRegionsView(regions: regions)
    }

    func updateUIView(_ view: ReservedRegionsView, context: Context) {}
}

private final class ReservedRegionsView: UIView {
    private let regions: IosWindowRegions

    init(regions: IosWindowRegions) {
        self.regions = regions
        super.init(frame: .zero)
        isUserInteractionEnabled = false
    }

    required init?(coder: NSCoder) { fatalError() }

    override func didMoveToWindow() {
        super.didMoveToWindow()
        if window != nil { setNeedsUpdateConstraints() }
    }

    override func updateConstraints() {
        // UIKit tracks reserved-region reads in this pass and invalidates it when they change.
        if #available(iOS 27.1, *), window != nil {
            func rect(_ frame: CGRect) -> ShellRegion {
                ShellRegion(left: Float(frame.minX), top: Float(frame.minY), right: Float(frame.maxX), bottom: Float(frame.maxY))
            }
            let divisions = reservedRegions(kind: .division, options: .includeInactive)
            let division = divisions.first { $0.isActive && $0.frame.height > $0.frame.width }.map { rect($0.frame) }
            let occlusions = reservedRegions(kind: .occlusion).map { rect($0.frame) }
            regions.update(division: division, foldable: !divisions.isEmpty, occlusions: occlusions)
        }
        super.updateConstraints()
    }
}
