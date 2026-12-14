plugins {
    id("mobile.kmp")
    alias(libs.plugins.metro)
}

kotlin {
    sourceSets.commonMain.dependencies {
        api(libs.flowmvi)
        api(libs.flow.savedstate)
        implementation(libs.coroutines)
        implementation(libs.flow.debugger)
    }
}
