import com.android.build.api.dsl.KotlinMultiplatformAndroidLibraryTarget

plugins {
    id("mobile.feature")
}

kotlin {
    targets.withType<KotlinMultiplatformAndroidLibraryTarget>().configureEach {
        androidResources.enable = true
    }
    sourceSets.commonMain.dependencies {
        api(projects.domain)
        api(projects.arch)
        implementation(projects.ui)
        implementation(libs.compose.resources)
        implementation(libs.flow.essenty)
    }
}

compose.resources {
    packageOfResClass = "sh.kent.mobile.settings.resources"
}
