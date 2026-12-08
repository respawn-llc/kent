package sh.kent.mobile.settings

import kotlinx.serialization.Serializable
import pro.respawn.kmmutils.inputforms.Input
import pro.respawn.kmmutils.inputforms.Rule
import pro.respawn.kmmutils.inputforms.ValidationError
import pro.respawn.kmmutils.inputforms.dsl.empty
import pro.respawn.kmmutils.inputforms.dsl.validate
import sh.kent.mobile.domain.AddressDraft
import sh.kent.mobile.domain.Endpoint

sealed interface AddressEditor {
    val draft: AddressDraft?
    val input: Input

    data class Accepted(override val draft: AddressDraft? = null, override val input: Input = empty(draft?.text)) : AddressEditor {
        internal fun validate(): Accepted {
            val rules = Rule { value -> if (draft?.url == null) sequenceOf(InvalidServerAddress(value)) else emptySequence() }
            return copy(input = input.value.validate(rules))
        }
    }

    data class Rejected(override val draft: AddressDraft?) : AddressEditor {
        override val input: Input = empty(draft?.text).validate(Rule { value -> sequenceOf(RejectedServerAddress(value)) })
    }
}

internal class InvalidServerAddress(value: String) : ValidationError.Generic(value)
internal class RejectedServerAddress(value: String) : ValidationError.Generic(value)

@Serializable
data class SettingsCheckpoint(val address: String?, val validation: Validation) {
    @Serializable
    enum class Validation { Unvalidated, Validated, Rejected }

    internal fun restore(): SettingsState {
        val draft = address?.let(Endpoint::classifyDraft)
        val editor = if (address != null && draft == null) {
            AddressEditor.Rejected(null)
        } else {
            when (validation) {
                Validation.Unvalidated -> AddressEditor.Accepted(draft)
                Validation.Validated -> AddressEditor.Accepted(draft).validate()
                Validation.Rejected -> AddressEditor.Rejected(draft)
            }
        }
        return SettingsState.Content(address = editor)
    }
}

internal fun AddressEditor.checkpoint(): SettingsCheckpoint {
    val validation = when (this) {
        is AddressEditor.Accepted -> if (input is Input.Empty) SettingsCheckpoint.Validation.Unvalidated else SettingsCheckpoint.Validation.Validated
        is AddressEditor.Rejected -> SettingsCheckpoint.Validation.Rejected
    }
    return SettingsCheckpoint(draft?.text, validation)
}

internal val SettingsState.addressEditor: AddressEditor
    get() = when (this) {
        is SettingsState.Content -> address
        is SettingsState.Error -> form.address
    }
