package sh.kent.mobile.local

import androidx.datastore.core.CorruptionException
import io.kotest.assertions.throwables.shouldThrow
import io.kotest.core.spec.style.FreeSpec
import io.kotest.matchers.shouldBe
import kotlinx.coroutines.CancellationException
import kotlinx.serialization.builtins.serializer
import okio.Buffer
import okio.EOFException
import okio.IOException
import okio.Sink
import okio.Source
import okio.Timeout
import okio.buffer

class JsonSettingsSerializerTest :
    FreeSpec({
        val serializer = JsonSettingsSerializer("default", String.serializer())

        "round-trips settings through the stream" {
            val buffer = Buffer()
            serializer.writeTo("saved", buffer)
            serializer.readFrom(buffer) shouldBe "saved"
        }

        "classifies malformed JSON as corruption" {
            shouldThrow<CorruptionException> { serializer.readFrom(Buffer().writeUtf8("\"unfinished")) }
        }

        "classifies EOF during decoding as corruption" {
            val failure = EOFException("truncated")
            shouldThrow<CorruptionException> { serializer.readFrom(failingSource(failure)) }.cause shouldBe failure
        }

        "preserves ordinary read I/O failures" {
            val failure = IOException("read failed")
            shouldThrow<IOException> { serializer.readFrom(failingSource(failure)) } shouldBe failure
        }

        "preserves unexpected decoder failures and cancellation" {
            val failure = IllegalStateException("invalid source")
            val cancellation = CancellationException()
            shouldThrow<IllegalStateException> { serializer.readFrom(failingSource(failure)) } shouldBe failure
            shouldThrow<CancellationException> { serializer.readFrom(failingSource(cancellation)) } shouldBe cancellation
        }

        "propagates a buffered write failure before the caller can commit" {
            val failure = IOException("write failed")
            val sink = object : Sink {
                override fun write(source: Buffer, byteCount: Long) = throw failure
                override fun flush() = Unit
                override fun timeout() = Timeout.NONE
                override fun close() = Unit
            }.buffer()

            shouldThrow<IOException> {
                sink.use { serializer.writeTo("updated", it) }
            } shouldBe failure
        }
    })

private fun failingSource(failure: Exception) = object : Source {
    override fun read(sink: Buffer, byteCount: Long): Long = throw failure
    override fun timeout() = Timeout.NONE
    override fun close() = Unit
}.buffer()
