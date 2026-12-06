plugins {
    id("mobile.compose")
}

kotlin {
    sourceSets.commonMain.dependencies {
        api(libs.decompose)
        api(libs.flow.essenty)
    }
}
