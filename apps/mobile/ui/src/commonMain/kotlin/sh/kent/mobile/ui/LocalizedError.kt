package sh.kent.mobile.ui

import androidx.compose.runtime.Composable
import org.jetbrains.compose.resources.StringResource
import org.jetbrains.compose.resources.stringResource

data class LocalizedError(val resource: StringResource, val argument: String? = null) {
    @Composable
    fun message(): String = if (argument == null) stringResource(resource) else stringResource(resource, argument)
}
