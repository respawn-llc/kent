package sh.kent.mobile.domain.validation

import pro.respawn.kmmutils.inputforms.Rule
import pro.respawn.kmmutils.inputforms.dsl.validate
import sh.kent.mobile.domain.Endpoint

object Validations {
    fun serverAddress(text: String, endpoint: Endpoint?) = text.validate(
        Rule { value ->
            if (endpoint == null) sequenceOf(ValidationErrors.InvalidServerAddress(value)) else emptySequence()
        },
    )
}
