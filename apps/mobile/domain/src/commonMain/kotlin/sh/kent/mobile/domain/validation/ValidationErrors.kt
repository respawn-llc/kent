package sh.kent.mobile.domain.validation

import pro.respawn.kmmutils.inputforms.ValidationError

object ValidationErrors {
    class InvalidServerAddress(value: String) : ValidationError.Generic(value)
}
