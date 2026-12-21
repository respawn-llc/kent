package sh.kent.mobile.ui

import androidx.compose.animation.core.Animatable
import androidx.compose.foundation.layout.Box
import androidx.compose.material3.ColorScheme
import androidx.compose.material3.ExperimentalMaterial3ExpressiveApi
import androidx.compose.material3.MaterialExpressiveTheme
import androidx.compose.material3.Typography
import androidx.compose.runtime.Composable
import androidx.compose.runtime.CompositionLocalProvider
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.setValue
import androidx.compose.runtime.staticCompositionLocalOf
import androidx.compose.ui.Modifier
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.graphics.graphicsLayer
import androidx.compose.ui.text.font.FontFamily
import org.jetbrains.compose.resources.Font
import sh.kent.mobile.ui.resources.Res
import sh.kent.mobile.ui.resources.montserrat_alternates
import sh.kent.mobile.ui.resources.nunito

private val successLight = Color(0xFF1B6B39)
private val successDark = Color(0xFF82D994)

private val LocalSuccessColor = staticCompositionLocalOf<Color> { error("Missing Kent success color") }

val ColorScheme.success: Color
    @Composable get() = LocalSuccessColor.current

@OptIn(ExperimentalMaterial3ExpressiveApi::class)
@Composable
fun KentTheme(dark: Boolean, deviceColors: ColorScheme?, content: @Composable () -> Unit) {
    val heading = FontFamily(Font(Res.font.montserrat_alternates))
    val text = FontFamily(Font(Res.font.nunito))
    val base = Typography()
    val type = Typography(
        displayLarge = base.displayLarge.copy(fontFamily = heading),
        displayMedium = base.displayMedium.copy(fontFamily = heading),
        displaySmall = base.displaySmall.copy(fontFamily = text),
        headlineLarge = base.headlineLarge.copy(fontFamily = text),
        headlineMedium = base.headlineMedium.copy(fontFamily = text),
        headlineSmall = base.headlineSmall.copy(fontFamily = heading),
        titleLarge = base.titleLarge.copy(fontFamily = text),
        titleMedium = base.titleMedium.copy(fontFamily = text),
        titleSmall = base.titleSmall.copy(fontFamily = text),
        bodyLarge = base.bodyLarge.copy(fontFamily = text),
        bodyMedium = base.bodyMedium.copy(fontFamily = text),
        bodySmall = base.bodySmall.copy(fontFamily = text),
        labelLarge = base.labelLarge.copy(fontFamily = text),
        labelMedium = base.labelMedium.copy(fontFamily = text),
        labelSmall = base.labelSmall.copy(fontFamily = text),
    )
    val scheme = deviceColors ?: if (dark) brandDark else brandLight
    val opacity = remember { Animatable(1f) }
    var previous by remember { mutableStateOf(scheme) }
    LaunchedEffect(key1 = scheme) {
        if (scheme !== previous) {
            previous = scheme
            opacity.snapTo(0f)
            opacity.animateTo(1f)
        }
    }
    CompositionLocalProvider(LocalSuccessColor provides if (dark) successDark else successLight) {
        Box(modifier = Modifier.graphicsLayer { alpha = opacity.value }) {
            MaterialExpressiveTheme(colorScheme = scheme, typography = type, content = content)
        }
    }
}
