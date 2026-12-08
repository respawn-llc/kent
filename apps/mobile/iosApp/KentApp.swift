import KentShared
import SwiftUI

@main
struct KentApp: App {
    private let graph = IosGraphKt.createAppGraph(directory: URL.applicationSupportDirectory.path, debug: _isDebugAssertConfiguration())
    var body: some Scene {
        WindowGroup {
            AppRootView(graph: graph).ignoresSafeArea()
        }
    }
}

private struct AppRootView: UIViewControllerRepresentable {
    let graph: AppGraph
    func makeUIViewController(context: Context) -> WindowController {
        WindowController(window: AppWindow(graph: graph) {
            KotlinBoolean(value: [.zeroToTwentyThree, .oneToTwentyFour].contains(Locale.autoupdatingCurrent.hourCycle))
        })
    }

    func updateUIViewController(_ controller: WindowController, context: Context) {}
    static func dismantleUIViewController(_ controller: WindowController, coordinator: ()) {
        controller.window.close()
    }
}

private final class WindowView: UIView {
    var updateRegions: (() -> Void)?
    override func updateConstraints() {
        updateRegions?()
        super.updateConstraints()
    }
}

private final class WindowController: UIViewController {
    let window: AppWindow
    init(window: AppWindow) {
        self.window = window
        super.init(nibName: nil, bundle: nil)
    }
    required init?(coder: NSCoder) { fatalError() }

    override func loadView() {
        let root = WindowView()
        root.updateRegions = { [weak self] in self?.refresh() }
        view = root
    }

    override func viewDidLoad() {
        super.viewDidLoad()
        let child = window.controller
        addChild(child)
        child.view.frame = view.bounds
        child.view.autoresizingMask = [.flexibleWidth, .flexibleHeight]
        view.addSubview(child.view)
        child.didMove(toParent: self)
        NotificationCenter.default.addObserver(self, selector: #selector(refresh), name: UIAccessibility.reduceMotionStatusDidChangeNotification, object: nil)
        NotificationCenter.default.addObserver(self, selector: #selector(refresh), name: .NSProcessInfoPowerStateDidChange, object: nil)
    }
    override func viewDidAppear(_ animated: Bool) { super.viewDidAppear(animated); window.activate() }
    override func viewDidDisappear(_ animated: Bool) { super.viewDidDisappear(animated); window.deactivate() }
    override func viewDidLayoutSubviews() { super.viewDidLayoutSubviews(); refresh() }
    override func viewSafeAreaInsetsDidChange() { super.viewSafeAreaInsetsDidChange(); refresh() }

    @objc private func refresh() {
        let insets = view.safeAreaInsets
        var division: ShellRegion?
        var foldable = false
        var occlusions: [ShellRegion] = []
        if #available(iOS 27.1, *) {
            func rect(_ frame: CGRect) -> ShellRegion {
                ShellRegion(left: Float(frame.minX), top: Float(frame.minY), right: Float(frame.maxX), bottom: Float(frame.maxY))
            }
            let divisions = view.reservedRegions(kind: .division, options: .includeInactive)
            foldable = !divisions.isEmpty
            division = divisions.first { $0.isActive && $0.frame.height > $0.frame.width }.map { rect($0.frame) }
            occlusions = view.reservedRegions(kind: .occlusion).map { rect($0.frame) }
        }
        window.facts = WindowFacts(left: Float(insets.left), top: Float(insets.top), right: Float(insets.right),
                                   bottom: Float(insets.bottom), division: division, foldable: foldable, occlusions: occlusions,
                                   reducedMotion: UIAccessibility.isReduceMotionEnabled || ProcessInfo.processInfo.isLowPowerModeEnabled)
    }
}
