plugins {
    id("mobile.kmp")
}

kotlin {
    sourceSets.commonMain.dependencies {
        implementation(libs.inputforms)
    }
}
