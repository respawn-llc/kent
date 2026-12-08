package sh.kent.mobile.local

import okio.Path

internal const val AppearanceFileName = "appearance.json"

expect class AppStorage {
    internal val appearanceFile: Path
}
