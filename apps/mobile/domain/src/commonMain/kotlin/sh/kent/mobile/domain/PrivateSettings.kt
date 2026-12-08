package sh.kent.mobile.domain

import kotlinx.serialization.Serializable

/**
 * Persisted as one whole value. Keep fields small and bounded: Android's DataStore encryption
 * and Apple's Keychain each handle the entire payload in memory.
 */
@Serializable
data object PrivateSettings
