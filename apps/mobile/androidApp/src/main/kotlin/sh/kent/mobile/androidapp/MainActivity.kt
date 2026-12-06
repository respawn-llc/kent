package sh.kent.mobile.androidapp

import android.Manifest
import android.os.Build
import android.os.Bundle
import androidx.activity.ComponentActivity
import androidx.activity.compose.setContent
import androidx.activity.enableEdgeToEdge
import androidx.activity.result.contract.ActivityResultContracts
import androidx.compose.foundation.layout.WindowInsets
import androidx.compose.foundation.layout.safeDrawing
import androidx.compose.runtime.collectAsState
import androidx.compose.runtime.getValue
import androidx.compose.runtime.rememberCoroutineScope
import androidx.compose.ui.MotionDurationScale
import androidx.compose.ui.platform.LocalDensity
import androidx.compose.ui.platform.LocalLayoutDirection
import androidx.core.splashscreen.SplashScreen.Companion.installSplashScreen
import androidx.lifecycle.ViewModelProvider
import androidx.lifecycle.lifecycleScope
import androidx.lifecycle.viewmodel.initializer
import androidx.lifecycle.viewmodel.viewModelFactory
import androidx.window.layout.FoldingFeature
import androidx.window.layout.WindowInfoTracker
import com.arkivanov.decompose.defaultComponentContext
import kotlinx.coroutines.launch
import sh.kent.mobile.App
import sh.kent.mobile.AppNavigation
import sh.kent.mobile.navigation.ShellRegion
import sh.kent.mobile.navigation.WindowFacts

class MainActivity : ComponentActivity() {
    override fun onCreate(savedInstanceState: Bundle?) {
        installSplashScreen()
        super.onCreate(savedInstanceState)
        enableEdgeToEdge()
        val graph = (application as KentApplication).graph
        val root = defaultComponentContext()
        val probe = ViewModelProvider.create(
            this,
            viewModelFactory {
                initializer { LanProbe(applicationContext, graph.client) }
            },
        )[LanProbe::class]
        val launcher = registerForActivityResult(ActivityResultContracts.RequestPermission(), probe::onResult)
        if (Build.VERSION.SDK_INT >= LanPermissionApi) {
            lifecycleScope.launch { probe.requests.collect { launcher.launch(Manifest.permission.ACCESS_LOCAL_NETWORK) } }
        }
        val navigation = AppNavigation(root, graph, probe)
        val layouts = WindowInfoTracker.getOrCreate(this).windowLayoutInfo(this)
        setContent {
            val layout by layouts.collectAsState(null)
            val feature = layout?.displayFeatures?.filterIsInstance<FoldingFeature>()?.firstOrNull {
                it.isSeparating && it.orientation == FoldingFeature.Orientation.VERTICAL
            }
            val density = LocalDensity.current
            val direction = LocalLayoutDirection.current
            val insets = WindowInsets.safeDrawing
            val scale = rememberCoroutineScope().coroutineContext[MotionDurationScale]
            with(density) {
                val division = feature?.bounds?.let {
                    ShellRegion(it.left.toDp().value, it.top.toDp().value, it.right.toDp().value, it.bottom.toDp().value)
                }
                App(
                    graph,
                    navigation,
                    WindowFacts(
                        left = insets.getLeft(this, direction).toDp().value,
                        top = insets.getTop(this).toDp().value,
                        right = insets.getRight(this, direction).toDp().value,
                        bottom = insets.getBottom(this).toDp().value,
                        division = division,
                        foldable = layout?.displayFeatures?.any { it is FoldingFeature } == true,
                        reducedMotion = powerSaving() || scale?.scaleFactor == 0f,
                    ),
                )
            }
        }
    }
}
