plugins {
    id("mobile.kmp")
    alias(libs.plugins.metro)
}

kotlin {
    sourceSets.commonMain.dependencies {
        api(libs.flowmvi)
        implementation(libs.coroutines)
        implementation(libs.flow.debugger)
    }
}
