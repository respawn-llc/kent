package sh.kent.mobile.androidapp

import android.os.Bundle
import androidx.activity.ComponentActivity
import androidx.activity.compose.setContent
import androidx.activity.enableEdgeToEdge
import androidx.core.splashscreen.SplashScreen.Companion.installSplashScreen
import sh.kent.mobile.navigation.retainedNavigation

class MainActivity : ComponentActivity() {
    override fun onCreate(savedInstanceState: Bundle?) {
        installSplashScreen()
        super.onCreate(savedInstanceState)
        enableEdgeToEdge()
        val host = application
        check(host is KentApplication) { "MainActivity requires KentApplication" }
        val navigation = retainedNavigation(host.app.createNavigation)
        setContent { host.app.Content(navigation = navigation) }
    }
}
