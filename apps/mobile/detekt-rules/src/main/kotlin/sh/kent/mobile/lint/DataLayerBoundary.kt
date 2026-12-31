package sh.kent.mobile.lint

import com.intellij.psi.PsiElement
import dev.detekt.api.Config
import dev.detekt.api.RequiresAnalysisApi
import dev.detekt.api.Rule
import org.jetbrains.kotlin.analysis.api.KaSession
import org.jetbrains.kotlin.analysis.api.analyze
import org.jetbrains.kotlin.analysis.api.symbols.KaCallableSymbol
import org.jetbrains.kotlin.analysis.api.symbols.KaClassKind
import org.jetbrains.kotlin.analysis.api.symbols.KaClassSymbol
import org.jetbrains.kotlin.analysis.api.symbols.KaTypeAliasSymbol
import org.jetbrains.kotlin.idea.references.mainReference
import org.jetbrains.kotlin.name.FqName
import org.jetbrains.kotlin.psi.KtClassOrObject
import org.jetbrains.kotlin.psi.KtFile
import org.jetbrains.kotlin.psi.KtImportDirective
import org.jetbrains.kotlin.psi.KtNameReferenceExpression
import org.jetbrains.kotlin.psi.KtSimpleNameExpression
import org.jetbrains.kotlin.psi.KtUserType

internal class DataLayerBoundary(config: Config) : QualifiedApiRule(config, dependencyMessage) {
    private lateinit var names: SourceApiNames
    private var inData = false
    private var platformFree = false
    private var inDataSource = false

    override fun preVisit(root: KtFile) {
        names = SourceApiNames(root)
        inData = root.inDataLayer()
        platformFree = inData || root.inDomainLayer()
        inDataSource = root.inDataSourceModule()
    }

    override fun expandPath(element: PsiElement, spelling: List<String>): List<String> = names.expand(element, spelling)

    override fun violation(path: List<String>, call: Boolean): String? = when {
        !inDataSource && path.isDataAccessApi() -> dependencyMessage
        platformFree && path.isInfrastructurePackage() -> dependencyMessage
        platformFree && platformApis.any { path.isIn(it) } -> platformMessage
        else -> null
    }

    override fun visitClassOrObject(classOrObject: KtClassOrObject) {
        super.visitClassOrObject(classOrObject)
        if (!inData && classOrObject.declaresRepository(names)) {
            reportAt(classOrObject, repositoryMessage)
        }
    }
}

// Native runs the source rule. On Android, resolve types that source spellings cannot identify.
internal class DataLayerTypes(config: Config) : Rule(config, dependencyMessage), RequiresAnalysisApi {
    private lateinit var names: SourceApiNames
    private var inData = false
    private var inDataSource = false

    override fun preVisit(root: KtFile) {
        names = SourceApiNames(root)
        inData = root.inDataLayer()
        inDataSource = root.inDataSourceModule()
    }

    override fun visitClassOrObject(classOrObject: KtClassOrObject) {
        super.visitClassOrObject(classOrObject)
        if (inData || classOrObject.declaresRepository(names)) return
        analyze(classOrObject) {
            val symbol = classOrObject.classSymbol ?: return
            if (symbol.classKind != KaClassKind.INTERFACE && hasContract(symbol) { it.isRepositoryContract() }) {
                reportAt(classOrObject, repositoryMessage)
            }
        }
    }

    override fun visitImportDirective(importDirective: KtImportDirective) = Unit

    override fun visitSimpleNameExpression(expression: KtSimpleNameExpression) {
        super.visitSimpleNameExpression(expression)
        if (inDataSource || expression !is KtNameReferenceExpression) return
        analyze(expression) {
            val symbol = expression.mainReference.resolveToSymbol()
            val dependency = when (symbol) {
                is KaClassSymbol -> symbol.takeIf { inData }
                is KaTypeAliasSymbol -> symbol.expandedType.expandedSymbol
                is KaCallableSymbol -> symbol.returnType.expandedSymbol
                else -> null
            } ?: return
            if (symbol !is KaClassSymbol && dependency.classId?.asSingleFqName()?.segments()?.isDataAccessApi() == true) {
                val spelling = names.expand(expression, listOf(expression.getReferencedName()))
                if (!spelling.isDataAccessApi()) reportAt(expression, dependencyMessage)
            } else if (inData && dependency.classKind != KaClassKind.INTERFACE && hasContract(dependency) { it.isDataSourceContract() }) {
                reportAt(expression, concreteDataSourceMessage)
            }
        }
    }
}

private const val dependencyMessage = "Use data source contracts for database, storage, and network access."
private const val platformMessage = "Keep platform APIs out of data and domain modules."
private const val repositoryMessage = "Implement or extend domain repositories in a data module."
private const val concreteDataSourceMessage = "Depend on the data source interface instead of its implementation."

private val mobilePackage = listOf("sh", "kent", "mobile")
private val dataPackage = mobilePackage + "data"
private val domainPackage = mobilePackage + "domain"
private val mobileDirectory = listOf("apps", "mobile")
private val dataSourceModules = setOf("database", "local", "network")
private val platformApis = listOf("android", "androidx", "kotlinx.cinterop", "platform").map { it.split('.') }
private val dataAccessApis = listOf(
    "android.content.ContentProvider",
    "android.content.ContentProviderClient",
    "android.content.ContentResolver",
    "android.content.ContentValues",
    "android.content.SharedPreferences",
    "android.database",
    "android.net.http",
    "android.provider",
    "androidx.datastore",
    "androidx.room",
    "androidx.sqlite",
    "app.cash.sqldelight",
    "com.eygraber.sqldelight",
    "com.google.crypto.tink",
    "com.squareup.wire",
    "io.ktor",
    "java.io",
    "java.net",
    "java.nio.file",
    "java.sql",
    "javax.crypto",
    "kotlinx.serialization.json.okio",
    "okhttp3",
    "okio",
    "platform.Foundation.NSFileHandle",
    "platform.Foundation.NSFileManager",
    "platform.Foundation.NSInputStream",
    "platform.Foundation.NSOutputStream",
    "platform.Foundation.NSURLCache",
    "platform.Foundation.NSURLConnection",
    "platform.Foundation.NSURLSession",
    "platform.Foundation.NSURLSessionConfiguration",
    "platform.Foundation.NSURLSessionDataTask",
    "platform.Foundation.NSURLSessionDownloadTask",
    "platform.Foundation.NSURLSessionTask",
    "platform.Foundation.NSURLSessionUploadTask",
    "platform.Foundation.NSURLSessionWebSocketTask",
    "platform.Foundation.NSUserDefaults",
    "platform.Network",
    "platform.Security",
).map { it.split('.') }

private fun FqName.segments() = pathSegments().map { it.asString() }

private fun KtFile.inDataLayer() =
    packageFqName.segments().isIn(dataPackage) || mobileModulePath()?.firstOrNull() == "data"

private fun KtFile.inDomainLayer() =
    packageFqName.segments().isIn(domainPackage) || mobileModulePath()?.firstOrNull() == "domain"

private fun KtFile.inDataSourceModule() = mobileModulePath()?.let {
    it.firstOrNull() == "infra" && it.getOrNull(1) in dataSourceModules
} ?: packageFqName.segments().isInfrastructurePackage()

private fun KtFile.mobileModulePath(): List<String>? {
    val path = virtualFile?.path?.split('/') ?: return null
    val root = path.windowed(mobileDirectory.size).withIndex().firstOrNull { it.value == mobileDirectory } ?: return null
    return path.drop(root.index + mobileDirectory.size)
}

private fun List<String>.isInfrastructurePackage() =
    isIn(mobilePackage) && getOrNull(mobilePackage.size) in dataSourceModules

private fun List<String>.isDataAccessApi() = dataAccessApis.any { isIn(it) }

private fun List<String>.isRepositoryContract() = isIn(domainPackage + "repo")

private fun List<String>.isDataSourceContract() =
    isIn(dataPackage) && getOrNull(dataPackage.size + 1) == "datasource"

private fun KtClassOrObject.declaresRepository(names: SourceApiNames): Boolean =
    superTypeListEntries.any { child ->
        val type = child.typeReference?.typeElement as? KtUserType ?: return@any false
        val spelling = type.qualifiedName()
        spelling.isNotEmpty() && names.expand(type, spelling).isRepositoryContract()
    }

private fun KaSession.hasContract(symbol: KaClassSymbol, matches: (List<String>) -> Boolean): Boolean =
    symbol.superTypes.mapNotNull { it.expandedSymbol }.any { supertype ->
        val path = supertype.classId?.asSingleFqName()?.segments().orEmpty()
        supertype.classKind == KaClassKind.INTERFACE && matches(path) || hasContract(supertype, matches)
    }
