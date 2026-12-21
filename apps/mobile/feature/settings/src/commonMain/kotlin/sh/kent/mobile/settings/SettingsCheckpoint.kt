package sh.kent.mobile.settings

import kotlinx.serialization.Serializable
import pro.respawn.kmmutils.inputforms.Input
import pro.respawn.kmmutils.inputforms.dsl.empty
import sh.kent.mobile.domain.AddressDraft
import sh.kent.mobile.domain.Endpoint
import sh.kent.mobile.domain.validation.Validations

sealed interface AddressEditor {
    val draft: AddressDraft?
    val text: String get() = draft?.text.orEmpty()

    data class Accepted(override val draft: AddressDraft? = null, val input: Input = empty(draft?.text)) : AddressEditor {
        internal fun validate(): Accepted = copy(input = Validations.serverAddress(draft))
    }

    data class Rejected(override val draft: AddressDraft?) : AddressEditor
}

@Serializable
data class SettingsCheckpoint(val address: String?, val validation: Validation) {
    @Serializable
    enum class Validation { Unvalidated, Validated, Rejected }

    internal fun restore(): AddressEditor {
        val draft = address?.let(Endpoint::classifyDraft)
        return if (address != null && draft == null) {
            AddressEditor.Rejected(null)
        } else {
            when (validation) {
                Validation.Unvalidated -> AddressEditor.Accepted(draft)
                Validation.Validated -> AddressEditor.Accepted(draft).validate()
                Validation.Rejected -> AddressEditor.Rejected(draft)
            }
        }
    }
}

internal fun AddressEditor.checkpoint(): SettingsCheckpoint {
    val validation = when (this) {
        is AddressEditor.Accepted -> if (input is Input.Empty) SettingsCheckpoint.Validation.Unvalidated else SettingsCheckpoint.Validation.Validated
        is AddressEditor.Rejected -> SettingsCheckpoint.Validation.Rejected
    }
    return SettingsCheckpoint(draft?.text, validation)
}
