package sh.kent.mobile.ui

import pro.respawn.kmmutils.inputforms.Input
import pro.respawn.kmmutils.inputforms.ValidationError

fun Input.validationMessage(messageFor: (ValidationError) -> String): String? = when (this) {
    is Input.Empty, is Input.Valid -> null
    is Input.Invalid -> errors.joinToString("\n") { messageFor(it) }
}
