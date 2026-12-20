package sh.kent.mobile.buildlogic

import kotlinx.serialization.json.Json
import kotlinx.serialization.json.JsonObject
import kotlinx.serialization.json.JsonPrimitive
import org.gradle.api.DefaultTask
import org.gradle.api.file.DirectoryProperty
import org.gradle.api.file.RegularFileProperty
import org.gradle.api.tasks.CacheableTask
import org.gradle.api.tasks.InputFile
import org.gradle.api.tasks.OutputDirectory
import org.gradle.api.tasks.PathSensitive
import org.gradle.api.tasks.PathSensitivity
import org.gradle.api.tasks.TaskAction

private const val HexRadix = 16
private const val UnicodeEscapeWidth = 4

@CacheableTask
abstract class GenerateProtocolVersion : DefaultTask() {
    @get:InputFile
    @get:PathSensitive(PathSensitivity.NONE)
    abstract val definition: RegularFileProperty

    @get:OutputDirectory
    abstract val sources: DirectoryProperty

    @TaskAction
    fun generate() {
        val input = definition.get().asFile
        val document = Json.parseToJsonElement(input.readText())
        val field = if (document is JsonObject) document["version"] else null
        val version = if (field is JsonPrimitive && field.isString) field.content else null
        require(!version.isNullOrBlank()) { "$input must define a non-blank protocol version string." }

        val literal = version.trim().map { char ->
            when (char) {
                '"', '\\', '$' -> "\\$char"
                in ' '..'~' -> char.toString()
                else -> "\\u${char.code.toString(HexRadix).padStart(UnicodeEscapeWidth, '0')}"
            }
        }.joinToString("")
        val output = sources.file("sh/kent/mobile/network/ProtocolVersion.kt").get().asFile
        output.parentFile.mkdirs()
        output.writeText(
            """
            package sh.kent.mobile.network

            internal const val ProtocolVersion = "$literal"
            """.trimIndent() + '\n',
        )
    }
}
