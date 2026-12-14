package sh.kent.mobile.ui

import androidx.compose.runtime.Composable
import org.jetbrains.compose.resources.StringResource
import org.jetbrains.compose.resources.stringResource
import pro.respawn.kmmutils.inputforms.Input
import pro.respawn.kmmutils.inputforms.ValidationError

@Composable
fun Input.validationMessage(resourceFor: (ValidationError) -> StringResource): String? = when (this) {
    is Input.Empty, is Input.Valid -> null
    is Input.Invalid -> errors.firstOrNull()?.let { stringResource(resource = resourceFor(it)) }
}
