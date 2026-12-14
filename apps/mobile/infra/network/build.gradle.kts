import com.android.build.api.dsl.KotlinMultiplatformAndroidLibraryTarget

plugins {
    id("mobile.compose")
    alias(libs.plugins.metro)
}

val protocolResources = layout.buildDirectory.dir("protocolResources")
val copyProtocolVersion by tasks.registering(Sync::class) {
    from(rootProject.layout.projectDirectory.file("../../shared/protocol/version.json")) {
        into("files")
    }
    into(protocolResources)
}

compose.resources {
    packageOfResClass = "sh.kent.mobile.network.resources"
    customDirectory("commonMain", copyProtocolVersion.map { protocolResources.get() })
}

kotlin {
    targets.withType<KotlinMultiplatformAndroidLibraryTarget>().configureEach {
        androidResources.enable = true
    }
    sourceSets.commonMain.dependencies {
        api(projects.domain)
        api(libs.ktor.client.core)
        implementation(libs.ktor.client.websockets)
        implementation(libs.wire.runtime)
        implementation(libs.serialization.json)
        implementation(libs.compose.resources)
        api(libs.apiresult)
    }
    sourceSets.androidMain.dependencies { implementation(libs.ktor.client.okhttp) }
    sourceSets.iosMain.dependencies { implementation(libs.ktor.client.darwin) }
}
