package sh.kent.mobile.lint

import com.intellij.psi.PsiElement
import dev.detekt.api.Config
import dev.detekt.api.Entity
import dev.detekt.api.Finding
import dev.detekt.api.RequiresAnalysisApi
import dev.detekt.api.Rule
import dev.detekt.api.RuleSet
import dev.detekt.api.RuleSetId
import dev.detekt.api.RuleSetProvider
import org.jetbrains.kotlin.analysis.api.analyze
import org.jetbrains.kotlin.analysis.api.symbols.KaCallableSymbol
import org.jetbrains.kotlin.analysis.api.symbols.KaNamedClassSymbol
import org.jetbrains.kotlin.analysis.api.symbols.KaTypeAliasSymbol
import org.jetbrains.kotlin.idea.references.mainReference
import org.jetbrains.kotlin.psi.KtBinaryExpressionWithTypeRHS
import org.jetbrains.kotlin.psi.KtCallExpression
import org.jetbrains.kotlin.psi.KtCatchClause
import org.jetbrains.kotlin.psi.KtDotQualifiedExpression
import org.jetbrains.kotlin.psi.KtExpression
import org.jetbrains.kotlin.psi.KtImportDirective
import org.jetbrains.kotlin.psi.KtNameReferenceExpression
import org.jetbrains.kotlin.psi.KtNamedFunction
import org.jetbrains.kotlin.psi.KtReturnExpression
import org.jetbrains.kotlin.psi.KtSafeQualifiedExpression
import org.jetbrains.kotlin.psi.KtSimpleNameExpression
import org.jetbrains.kotlin.psi.KtUserType
import org.jetbrains.kotlin.psi.psiUtil.anyDescendantOfType

class MobileRuleSet : RuleSetProvider {
    override val ruleSetId = RuleSetId("kent-mobile")

    override fun instance() = RuleSet(
        ruleSetId,
        listOf(
            ::ForbiddenMobileSyntax,
            ::ForbiddenMobileApiReference,
            ::ForbiddenMobileApiUsage,
            ::DecomposeBoundary,
            ::ImplicitUnitExpressionBody,
        ),
    )
}

private class ForbiddenMobileSyntax(config: Config) : Rule(config, "Use typed APIs and ApiResult for error handling.") {
    override fun visitBinaryWithTypeRHSExpression(expression: KtBinaryExpressionWithTypeRHS) {
        super.visitBinaryWithTypeRHSExpression(expression)
        reportAt(expression.operationReference, "Use smart casts or a typed API instead of an explicit cast.")
    }

    override fun visitCatchSection(catchClause: KtCatchClause) {
        super.visitCatchSection(catchClause)
        reportAt(catchClause, "Use ApiResult for error handling.")
    }
}

private class ForbiddenMobileApiReference(config: Config) : QualifiedApiRule(config, "Use the approved mobile APIs.") {
    override fun violation(path: List<String>, call: Boolean): String? =
        if (path == coroutineScope && !call) null else forbiddenApi(path)
}

private class ForbiddenMobileApiUsage(config: Config) : Rule(config, "Use the approved mobile APIs."), RequiresAnalysisApi {
    override fun visitImportDirective(importDirective: KtImportDirective) = Unit

    override fun visitSimpleNameExpression(expression: KtSimpleNameExpression) {
        super.visitSimpleNameExpression(expression)
        if (expression !is KtNameReferenceExpression) return
        analyze(expression) {
            val symbol = expression.mainReference.resolveToSymbol()
            val path = when (symbol) {
                is KaCallableSymbol -> symbol.callableId?.asSingleFqName()
                is KaNamedClassSymbol -> symbol.classId?.asSingleFqName()
                is KaTypeAliasSymbol -> symbol.expandedType.expandedSymbol?.classId?.asSingleFqName()
                else -> null
            }?.pathSegments()?.map { it.asString() } ?: return
            if (path == coroutineScope && symbol !is KaCallableSymbol) return
            forbiddenApi(path)?.let { reportAt(expression, it) }
        }
    }
}

private class DecomposeBoundary(config: Config) : QualifiedApiRule(config, "Use Decompose inside the navigation module.") {
    override fun violation(path: List<String>, call: Boolean): String? = description.takeIf { path.isIn(decompose) }
}

private abstract class QualifiedApiRule(config: Config, description: String) : Rule(config, description) {
    protected abstract fun violation(path: List<String>, call: Boolean): String?

    override fun visitImportDirective(importDirective: KtImportDirective) {
        val path = importDirective.importedFqName?.pathSegments()?.map { it.asString() }.orEmpty()
        violation(path, call = false)?.let { reportAt(importDirective, it) }
    }

    override fun visitDotQualifiedExpression(expression: KtDotQualifiedExpression) {
        super.visitDotQualifiedExpression(expression)
        if (violation(expression.receiverExpression.qualifiedName(), call = false) == null) {
            val call = expression.selectorExpression is KtCallExpression
            violation(expression.qualifiedName(), call)?.let { reportAt(expression, it) }
        }
    }

    override fun visitUserType(type: KtUserType) {
        super.visitUserType(type)
        if (violation(type.qualifier.qualifiedName(), call = false) == null) {
            violation(type.qualifiedName(), call = false)?.let { reportAt(type, it) }
        }
    }
}

private class ImplicitUnitExpressionBody(config: Config) :
    Rule(config, "Use an expression body for a function whose only statement is a Unit call."),
    RequiresAnalysisApi {
    override fun visitNamedFunction(function: KtNamedFunction) {
        super.visitNamedFunction(function)
        val statement = function.bodyBlockExpression?.statements?.singleOrNull() ?: return
        when (statement) {
            is KtCallExpression -> Unit
            is KtDotQualifiedExpression -> if (statement.selectorExpression !is KtCallExpression) return
            is KtSafeQualifiedExpression -> if (statement.selectorExpression !is KtCallExpression) return
            else -> return
        }
        if (statement.anyDescendantOfType<KtReturnExpression> { it.getLabelName() == null }) return
        analyze(statement) {
            if (statement.expressionType?.isUnitType == true) {
                reportAt(statement, description)
            }
        }
    }
}

private val decompose = listOf("com", "arkivanov", "decompose")
private val coroutineScope = listOf("kotlinx", "coroutines", "CoroutineScope")

private fun forbiddenApi(path: List<String>): String? = when {
    path.isIn(listOf("kotlin", "Result")) || path == listOf("kotlin", "runCatching") ->
        "Use ApiResult instead of kotlin.Result."

    path == coroutineScope || path == listOf("kotlinx", "coroutines", "MainScope") ->
        "Use a lifecycle-owned coroutine scope."

    path.isIn(listOf("kotlin", "reflect")) || path.isIn(listOf("java", "lang", "reflect")) ||
        path.isIn(listOf("java", "lang", "Class")) && path.size > 3 ||
        path == listOf("kotlin", "jvm", "javaClass") ->
        "Use typed access instead of reflection."

    path.isIn(listOf("android", "util", "Log")) -> "Use Kermit for logging."
    else -> null
}

private fun List<String>.isIn(packagePath: List<String>) = take(packagePath.size) == packagePath

private fun KtExpression?.qualifiedName(): List<String> = when (this) {
    is KtNameReferenceExpression -> listOf(getReferencedName())
    is KtDotQualifiedExpression -> {
        val receiver = receiverExpression.qualifiedName()
        val selector = selectorExpression.let { if (it is KtCallExpression) it.calleeExpression else it }.qualifiedName()
        if (receiver.isEmpty() || selector.isEmpty()) emptyList() else receiver + selector
    }
    else -> emptyList()
}

private fun KtUserType?.qualifiedName(): List<String> =
    this?.referencedName?.let { qualifier.qualifiedName() + it }.orEmpty()

private fun Rule.reportAt(element: PsiElement, message: String) = report(Finding(Entity.from(element), message))
