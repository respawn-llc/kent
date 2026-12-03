package sh.kent.mobile.ui.icons.custom

import androidx.compose.ui.graphics.Color
import androidx.compose.ui.graphics.SolidColor
import androidx.compose.ui.graphics.vector.ImageVector
import androidx.compose.ui.graphics.vector.path
import androidx.compose.ui.unit.dp
import sh.kent.mobile.ui.icons.Icons

val Icons.Custom.Kent: ImageVector
    get() {
        if (_Kent != null) {
            return _Kent!!
        }
        _Kent = ImageVector.Builder(
            name = "Custom.Kent",
            defaultWidth = 24.dp,
            defaultHeight = 24.dp,
            viewportWidth = 512f,
            viewportHeight = 512f,
        ).apply {
            path(fill = SolidColor(Color(0xFFC6C6C6))) {
                moveTo(276.51f, 153.85f)
                lineToRelative(0f, -40f)
                lineToRelative(-80.97f, 0f)
                lineToRelative(0f, 88.65f)
                lineToRelative(-80.27f, -88.65f)
                lineToRelative(-89.69f, 0f)
                lineToRelative(97.72f, 107.49f)
                lineToRelative(-102.61f, 136.81f)
                lineToRelative(95.28f, 0f)
                lineToRelative(61.08f, -80.97f)
                lineToRelative(18.5f, 20.59f)
                lineToRelative(0f, 60.38f)
                lineToRelative(39.95f, 0f)
                lineToRelative(0f, -204.3f)
                lineToRelative(41.02f, 0f)
                close()
            }
            path(fill = SolidColor(Color(0xFF3185FC))) {
                moveTo(276.51f, 153.85f)
                lineToRelative(39.95f, -0f)
                lineToRelative(0f, 88.65f)
                lineToRelative(80.27f, -88.65f)
                lineToRelative(89.69f, 0f)
                lineToRelative(-97.72f, 107.49f)
                lineToRelative(102.61f, 136.81f)
                lineToRelative(-95.28f, 0f)
                lineToRelative(-61.08f, -80.97f)
                lineToRelative(-18.5f, 20.59f)
                lineToRelative(0f, 60.38f)
                lineToRelative(-80.97f, 0f)
                lineToRelative(0f, -40f)
                lineToRelative(41.02f, 0f)
                lineToRelative(0f, -204.3f)
                close()
            }
        }.build()

        return _Kent!!
    }

@Suppress("ObjectPropertyName")
private var _Kent: ImageVector? = null
