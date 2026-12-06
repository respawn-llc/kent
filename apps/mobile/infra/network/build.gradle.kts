plugins {
    id("mobile.kmp")
    alias(libs.plugins.wire)
}

val repo = rootProject.layout.projectDirectory.dir("../..")
val schema = repo.dir("api/proto")
val bufInputs = files(schema, repo.file("buf.yaml"), repo.file("buf.lock"), repo.file("tools.mod"), repo.file("tools.sum"))
val goBindings = repo.dir("shared/protoapi/gen")
val generateDescriptor = tasks.register<Exec>("generateKentDescriptor") {
    inputs.files(bufInputs, repo.file("buf.gen.go.yaml"), repo.file("justfile"))
    outputs.dir(goBindings)
    workingDir(repo)
    commandLine("just", "_gen-go")
}
val exported = layout.buildDirectory.dir("kent-schema")
val exportSchema = tasks.register<Exec>("exportKentSchema") {
    inputs.files(bufInputs)
    outputs.dir(exported)
    workingDir(repo)
    commandLine("go", "tool", "-modfile=tools.mod", "buf", "export", "--output", exported.get().asFile)
}
val bindings = layout.buildDirectory.dir("generated/operation")
val generateBinding = tasks.register<Exec>("generateHandshakeOperation") {
    dependsOn(generateDescriptor)
    inputs.files(goBindings, repo.dir("shared/protocol"), repo.dir("shared/protoapi"), layout.projectDirectory.dir("codegen"))
    outputs.dir(bindings)
    workingDir(repo)
    commandLine("go", "run", "./apps/mobile/infra/network/codegen")
    val target = bindings.get().file("HandshakeOperation.kt").asFile
    doFirst {
        target.parentFile.mkdirs()
        standardOutput = target.outputStream()
    }
    doLast { standardOutput.close() }
}

wire {
    sourcePath { srcDir(exported) }
    root("kent.api.shared.Envelope")
    root("kent.api.connection.HandshakeRequest")
    root("kent.api.connection.HandshakeResult")
    kotlin {
        emitAppliedOptions = false
        emitDeclaredOptions = false
    }
}

tasks.matching { it.name.startsWith("generate") && it.name.endsWith("Protos") }.configureEach { dependsOn(exportSchema) }

kotlin {
    sourceSets.commonMain {
        kotlin.srcDir(generateBinding)
        dependencies {
            api(projects.domain)
            api(libs.ktor.client.core)
            implementation(libs.ktor.client.websockets)
            implementation(libs.wire.runtime)
            api(libs.apiresult)
        }
    }
    sourceSets.androidMain.dependencies { implementation(libs.ktor.client.okhttp) }
    sourceSets.iosMain.dependencies { implementation(libs.ktor.client.darwin) }
}
