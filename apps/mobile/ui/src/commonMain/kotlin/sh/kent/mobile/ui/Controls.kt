package sh.kent.mobile.ui

import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.shape.CircleShape
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.foundation.text.KeyboardOptions
import androidx.compose.material3.Button
import androidx.compose.material3.CircularProgressIndicator
import androidx.compose.material3.FilterChip
import androidx.compose.material3.FilterChipDefaults
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.OutlinedTextField
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.alpha
import androidx.compose.ui.unit.dp

@Composable
fun FormField(
    label: String,
    value: String,
    enabled: Boolean,
    error: String?,
    keyboardOptions: KeyboardOptions = KeyboardOptions.Default,
    change: (String) -> Unit,
) = OutlinedTextField(
    value = value,
    onValueChange = change,
    enabled = enabled,
    singleLine = true,
    label = { Text(text = label) },
    isError = error != null,
    shape = RoundedCornerShape(12.dp),
    supportingText = error?.let { { Text(text = it) } },
    modifier = Modifier.fillMaxWidth(),
    keyboardOptions = keyboardOptions,
)

@Composable
fun KentButton(label: String, enabled: Boolean, loading: Boolean, onClick: () -> Unit) =
    Button(onClick = onClick, enabled = enabled && !loading, shape = RoundedCornerShape(12.dp)) {
        Box(contentAlignment = Alignment.Center) {
            Text(text = label, modifier = Modifier.alpha(if (loading) 0f else 1f))
            if (loading) CircularProgressIndicator(modifier = Modifier.size(20.dp), strokeWidth = 2.dp)
        }
    }

@Composable
fun KentSelector(label: String, selected: Boolean, enabled: Boolean = true, select: () -> Unit) = FilterChip(
    selected = selected,
    onClick = select,
    label = { Text(text = label) },
    enabled = enabled,
    colors = FilterChipDefaults.filterChipColors(
        selectedContainerColor = MaterialTheme.colorScheme.primary,
        selectedLabelColor = MaterialTheme.colorScheme.onPrimary,
    ),
)

@Composable
fun SectionHeading(label: String) = Text(text = label, style = MaterialTheme.typography.headlineSmall, color = MaterialTheme.colorScheme.secondary)

@Composable
fun KentTextButton(label: String, onClick: () -> Unit) = TextButton(onClick = onClick, shape = CircleShape) { Text(text = label) }

@Composable
fun DestinationProgress() = Box(modifier = Modifier.fillMaxSize(), contentAlignment = Alignment.Center) { CircularProgressIndicator() }

@Composable
fun DestinationError(message: String, action: (@Composable () -> Unit)? = null) =
    Column(modifier = Modifier.fillMaxSize(), verticalArrangement = Arrangement.Center, horizontalAlignment = Alignment.CenterHorizontally) {
        Text(text = message, style = MaterialTheme.typography.titleLarge)
        action?.invoke()
    }
