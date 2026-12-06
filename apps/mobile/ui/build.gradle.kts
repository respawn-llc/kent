plugins {
    id("mobile.compose")
}

kotlin {
    sourceSets.commonMain.dependencies {
        api(libs.compose.material3)
        implementation(libs.compose.resources)
        api(projects.domain)
    }
}

compose.resources {
    packageOfResClass = "sh.kent.mobile.ui.resources"
}
