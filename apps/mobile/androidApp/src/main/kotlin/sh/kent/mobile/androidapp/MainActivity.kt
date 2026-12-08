package sh.kent.mobile.androidapp

import android.os.Bundle
import androidx.activity.ComponentActivity
import androidx.activity.compose.setContent
import androidx.activity.enableEdgeToEdge
import androidx.core.splashscreen.SplashScreen.Companion.installSplashScreen
import sh.kent.mobile.App
import sh.kent.mobile.navigation.WindowFacts
import sh.kent.mobile.navigation.retainedNavigation

class MainActivity : ComponentActivity() {
    override fun onCreate(savedInstanceState: Bundle?) {
        installSplashScreen()
        super.onCreate(savedInstanceState)
        enableEdgeToEdge()
        val host = application
        check(host is KentApplication) { "MainActivity requires KentApplication" }
        val navigation = retainedNavigation(host.navigation)
        setContent { App(navigation = navigation, facts = WindowFacts()) }
    }
}
