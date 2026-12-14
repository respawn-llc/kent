plugins {
    id("mobile.compose")
}

kotlin {
    sourceSets.androidMain.dependencies {
        implementation(libs.activity.core)
    }

    sourceSets.commonMain.dependencies {
        api(libs.decompose)
        api(libs.navigation.compose)
        api(libs.flow.essenty)
        api(libs.flow.savedstate)
        implementation(libs.coroutines)
        implementation(libs.compose.foundation)
        implementation(libs.compose.material3)
        implementation(libs.compose.material3.adaptive.layout)
    }
}
