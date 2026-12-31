plugins {
    id("mobile.kmp")
}

kotlin {
    sourceSets.commonMain.dependencies {
        api(libs.flow.savedstate)
        implementation(libs.coroutines)
        implementation(libs.flow.debugger)
    }
}
