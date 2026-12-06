plugins {
    id("mobile.kmp")
    alias(libs.plugins.serialization)
}

kotlin {
    sourceSets.commonMain.dependencies {
        implementation(libs.inputforms)
        api(libs.coroutines)
        implementation(libs.serialization.json)
    }
}
