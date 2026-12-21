package sh.kent.mobile.ui

import androidx.compose.runtime.Composable
import org.jetbrains.compose.resources.StringResource
import pro.respawn.kmmutils.inputforms.Input
import pro.respawn.kmmutils.inputforms.ValidationError

@Composable
fun Input.validationMessage(resourceFor: (ValidationError) -> StringResource): String? = when (this) {
    is Input.Empty, is Input.Valid -> null
    is Input.Invalid -> {
        val messages = ArrayList<String>(errors.size)
        for (error in errors) messages += LocalizedError(resourceFor(error)).message()
        messages.joinToString("\n")
    }
}
