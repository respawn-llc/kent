package sh.kent.mobile.settings

import kotlinx.serialization.KSerializer
import kotlinx.serialization.descriptors.PrimitiveKind
import kotlinx.serialization.descriptors.PrimitiveSerialDescriptor
import kotlinx.serialization.encoding.Decoder
import kotlinx.serialization.encoding.Encoder
import pro.respawn.kmmutils.inputforms.Input
import pro.respawn.kmmutils.inputforms.dsl.emptyInput

internal object InputSerializer : KSerializer<Input> {
    override val descriptor = PrimitiveSerialDescriptor("Input", PrimitiveKind.STRING)

    override fun deserialize(decoder: Decoder): Input = decoder.decodeString().emptyInput()

    override fun serialize(encoder: Encoder, value: Input) = encoder.encodeString(value.value)
}
