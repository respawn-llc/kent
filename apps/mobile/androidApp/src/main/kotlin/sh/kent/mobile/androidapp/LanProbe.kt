package sh.kent.mobile.androidapp

import android.Manifest
import android.content.pm.PackageManager
import android.net.ConnectivityManager
import android.net.NetworkCapabilities
import android.os.Build
import androidx.activity.ComponentActivity
import androidx.activity.result.ActivityResultLauncher
import androidx.activity.result.contract.ActivityResultContracts
import kotlinx.coroutines.CoroutineDispatcher
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.currentCoroutineContext
import kotlinx.coroutines.ensureActive
import kotlinx.coroutines.suspendCancellableCoroutine
import kotlinx.coroutines.withContext
import pro.respawn.apiresult.ApiResult
import sh.kent.mobile.domain.ConnectionProbe
import sh.kent.mobile.domain.Endpoint
import sh.kent.mobile.domain.PeerIdentity
import sh.kent.mobile.domain.ProbeFailure
import java.net.UnknownHostException
import kotlin.coroutines.resume
import kotlin.uuid.Uuid

private const val LanPermissionApi = 37

internal class LanProbe(
    private val activity: ComponentActivity,
    private val client: ConnectionProbe,
    private val io: CoroutineDispatcher = Dispatchers.IO,
    private val main: CoroutineDispatcher = Dispatchers.Main.immediate,
) : ConnectionProbe {
    override suspend fun test(endpoint: Endpoint): ApiResult<PeerIdentity> {
        if (Build.VERSION.SDK_INT >= LanPermissionApi && activity.checkSelfPermission(
                Manifest.permission.ACCESS_LOCAL_NETWORK,
            ) != PackageManager.PERMISSION_GRANTED
        ) {
            val local = try {
                withContext(io) { needsPermission(endpoint.host) }
            } catch (e: UnknownHostException) {
                return ApiResult.Error(ProbeFailure.Unreachable(e))
            }
            if (local && !requestAccess()) return ApiResult.Error(ProbeFailure.LocalAccessDenied())
        }
        currentCoroutineContext().ensureActive()
        return client.test(endpoint)
    }

    private fun needsPermission(host: String): Boolean {
        if (host.removeSuffix(".").substringAfterLast('.').equals("local", ignoreCase = true)) return true
        val manager = activity.getSystemService(ConnectivityManager::class.java)
        val network = manager.activeNetwork ?: return false
        val capabilities = manager.getNetworkCapabilities(network) ?: return false
        if (capabilities.hasTransport(NetworkCapabilities.TRANSPORT_CELLULAR) || capabilities.hasTransport(NetworkCapabilities.TRANSPORT_VPN)) return false
        val routes = manager.getLinkProperties(network)?.routes.orEmpty()
        return network.getAllByName(host).any { address ->
            !address.isLoopbackAddress && (
                address.isLinkLocalAddress || address.isSiteLocalAddress ||
                    address.isMulticastAddress || routes.any { route -> !route.isDefaultRoute && route.matches(address) }
                )
        }
    }

    private suspend fun requestAccess(): Boolean = withContext(main) {
        var launcher: ActivityResultLauncher<String>? = null
        try {
            suspendCancellableCoroutine { continuation ->
                launcher = activity.activityResultRegistry.register(Uuid.random().toString(), ActivityResultContracts.RequestPermission()) {
                    continuation.resume(it)
                }.apply { launch(Manifest.permission.ACCESS_LOCAL_NETWORK) }
            }
        } finally {
            launcher?.unregister()
        }
    }
}
