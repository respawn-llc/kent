package sh.kent.mobile.domain.settings

import kotlinx.serialization.Serializable

/**
 * Keep fields small and bounded. Android's DataStore encryption processes the whole value
 * in memory, and iOS Keychain reads and writes one complete CFData item.
 */
@Serializable
data object PrivateSettings
