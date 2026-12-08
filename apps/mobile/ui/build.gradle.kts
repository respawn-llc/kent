import com.android.build.api.dsl.KotlinMultiplatformAndroidLibraryTarget

plugins {
    id("mobile.compose")
}

kotlin {
    targets.withType<KotlinMultiplatformAndroidLibraryTarget>().configureEach {
        androidResources.enable = true
    }
    sourceSets.commonMain.dependencies {
        api(libs.compose.material3)
        api(libs.compose.resources)
        api(libs.inputforms)
        api(projects.domain)
    }
}

compose.resources {
    packageOfResClass = "sh.kent.mobile.ui.resources"
}
