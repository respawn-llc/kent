package sh.kent.mobile.local

import okio.Path

internal const val AppearanceFileName = "appearance.json"

expect class AppStorage {
    internal val filesDirectory: Path
}

internal val AppStorage.appearanceFile: Path get() = filesDirectory / AppearanceFileName

fun AppStorage.databasePath(name: String): String = (filesDirectory / name).toString()
