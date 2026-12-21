package sh.kent.mobile.domain.validation

import pro.respawn.kmmutils.inputforms.Rule
import pro.respawn.kmmutils.inputforms.dsl.validate
import sh.kent.mobile.domain.AddressDraft

object Validations {
    fun serverAddress(draft: AddressDraft?) = draft?.text.validate(
        Rule { value ->
            if (draft?.endpoint == null) sequenceOf(ValidationErrors.InvalidServerAddress(value)) else emptySequence()
        },
    )
}
