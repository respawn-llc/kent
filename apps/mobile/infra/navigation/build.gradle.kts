plugins {
    id("mobile.compose")
}

kotlin {
    sourceSets.commonMain.dependencies {
        api(libs.decompose)
        api(libs.navigation.compose)
        api(libs.flow.essenty)
        implementation(libs.compose.foundation)
        implementation(libs.compose.material3)
    }
}
