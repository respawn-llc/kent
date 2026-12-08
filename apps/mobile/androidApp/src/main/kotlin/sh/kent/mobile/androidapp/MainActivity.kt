package sh.kent.mobile.androidapp

import android.os.Bundle
import androidx.activity.ComponentActivity
import androidx.activity.compose.setContent
import androidx.activity.enableEdgeToEdge
import androidx.core.splashscreen.SplashScreen.Companion.installSplashScreen
import sh.kent.mobile.App
import sh.kent.mobile.AppNavigation
import sh.kent.mobile.navigation.WindowFacts
import sh.kent.mobile.navigation.retainedNavigation

class MainActivity : ComponentActivity() {
    override fun onCreate(savedInstanceState: Bundle?) {
        installSplashScreen()
        super.onCreate(savedInstanceState)
        enableEdgeToEdge()
        val graph = (application as KentApplication).graph
        val navigation = retainedNavigation { AppNavigation(it, graph) }
        setContent { App(graph, navigation, WindowFacts()) }
    }
}
