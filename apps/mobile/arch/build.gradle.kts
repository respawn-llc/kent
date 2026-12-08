plugins {
    id("mobile.kmp")
}

kotlin {
    sourceSets.commonMain.dependencies {
        api(libs.flowmvi)
        api(libs.flow.savedstate)
        implementation(libs.flow.debugger)
    }
}
