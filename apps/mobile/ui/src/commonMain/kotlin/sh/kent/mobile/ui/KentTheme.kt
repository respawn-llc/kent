package sh.kent.mobile.ui

import androidx.compose.material3.ColorScheme
import androidx.compose.material3.ExperimentalMaterial3ExpressiveApi
import androidx.compose.material3.MaterialExpressiveTheme
import androidx.compose.material3.Typography
import androidx.compose.material3.darkColorScheme
import androidx.compose.material3.lightColorScheme
import androidx.compose.runtime.Composable
import androidx.compose.runtime.staticCompositionLocalOf
import androidx.compose.ui.text.font.FontFamily
import org.jetbrains.compose.resources.Font
import sh.kent.mobile.ui.resources.Res
import sh.kent.mobile.ui.resources.monaspace_neon
import sh.kent.mobile.ui.resources.montserrat_alternates
import sh.kent.mobile.ui.resources.nunito

val LocalCodeFont = staticCompositionLocalOf<FontFamily> { FontFamily.Monospace }

@OptIn(ExperimentalMaterial3ExpressiveApi::class)
@Composable
fun KentTheme(dark: Boolean, deviceColors: ColorScheme?, content: @Composable () -> Unit) {
    val heading = FontFamily(Font(Res.font.montserrat_alternates))
    val text = FontFamily(Font(Res.font.nunito))
    val mono = FontFamily(Font(Res.font.monaspace_neon))
    val base = Typography()
    val type = Typography(
        displayLarge = base.displayLarge.copy(fontFamily = heading),
        displayMedium = base.displayMedium.copy(fontFamily = heading),
        displaySmall = base.displaySmall.copy(fontFamily = text),
        headlineLarge = base.headlineLarge.copy(fontFamily = text),
        headlineMedium = base.headlineMedium.copy(fontFamily = text),
        headlineSmall = base.headlineSmall.copy(fontFamily = text),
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
    androidx.compose.runtime.CompositionLocalProvider(LocalCodeFont provides mono) {
        MaterialExpressiveTheme(
            colorScheme = deviceColors ?: if (dark) darkColorScheme() else lightColorScheme(),
            typography = type,
            content = content,
        )
    }
}
