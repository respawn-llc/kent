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
import org.jetbrains.kotlin.analysis.api.KaSession
import org.jetbrains.kotlin.analysis.api.analyze
import org.jetbrains.kotlin.analysis.api.symbols.KaCallableSymbol
import org.jetbrains.kotlin.analysis.api.symbols.KaClassKind
import org.jetbrains.kotlin.analysis.api.symbols.KaClassLikeSymbol
import org.jetbrains.kotlin.analysis.api.symbols.KaNamedClassSymbol
import org.jetbrains.kotlin.analysis.api.symbols.KaSymbolModality
import org.jetbrains.kotlin.analysis.api.symbols.KaTypeAliasSymbol
import org.jetbrains.kotlin.idea.references.mainReference
import org.jetbrains.kotlin.lexer.KtTokens
import org.jetbrains.kotlin.psi.KtBinaryExpression
import org.jetbrains.kotlin.psi.KtBinaryExpressionWithTypeRHS
import org.jetbrains.kotlin.psi.KtBlockExpression
import org.jetbrains.kotlin.psi.KtCallExpression
import org.jetbrains.kotlin.psi.KtCallableReferenceExpression
import org.jetbrains.kotlin.psi.KtCatchClause
import org.jetbrains.kotlin.psi.KtDeclaration
import org.jetbrains.kotlin.psi.KtDeclarationContainer
import org.jetbrains.kotlin.psi.KtDeclarationWithBody
import org.jetbrains.kotlin.psi.KtDotQualifiedExpression
import org.jetbrains.kotlin.psi.KtExpression
import org.jetbrains.kotlin.psi.KtFile
import org.jetbrains.kotlin.psi.KtIfExpression
import org.jetbrains.kotlin.psi.KtImportDirective
import org.jetbrains.kotlin.psi.KtLabeledExpression
import org.jetbrains.kotlin.psi.KtLoopExpression
import org.jetbrains.kotlin.psi.KtNameReferenceExpression
import org.jetbrains.kotlin.psi.KtNamedDeclaration
import org.jetbrains.kotlin.psi.KtNamedFunction
import org.jetbrains.kotlin.psi.KtPropertyAccessor
import org.jetbrains.kotlin.psi.KtPsiUtil
import org.jetbrains.kotlin.psi.KtQualifiedExpression
import org.jetbrains.kotlin.psi.KtReturnExpression
import org.jetbrains.kotlin.psi.KtSafeQualifiedExpression
import org.jetbrains.kotlin.psi.KtSimpleNameExpression
import org.jetbrains.kotlin.psi.KtTryExpression
import org.jetbrains.kotlin.psi.KtTypeParameterListOwner
import org.jetbrains.kotlin.psi.KtUserType
import org.jetbrains.kotlin.psi.KtWhenConditionWithExpression
import org.jetbrains.kotlin.psi.KtWhenExpression
import org.jetbrains.kotlin.psi.psiUtil.anyDescendantOfType
import org.jetbrains.kotlin.psi.psiUtil.parents

class MobileRuleSet : RuleSetProvider {
    override val ruleSetId = RuleSetId("kent-mobile")

    override fun instance() = RuleSet(
        ruleSetId,
        listOf(
            ::ForbiddenMobileSyntax,
            ::ForbiddenMobileApiReference,
            ::ForbiddenMobileApiUsage,
            ::DecomposeBoundary,
            ::DataLayerBoundary,
            ::DataLayerTypes,
            ::ImplicitUnitExpressionBody,
            ::SealedWhenTypeBranch,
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
    private lateinit var names: SourceApiNames

    override fun preVisit(root: KtFile) {
        names = SourceApiNames(root)
    }

    override fun expandPath(element: PsiElement, spelling: List<String>): List<String> =
        names.expand(element, spelling)

    override fun visitQualifiedExpression(expression: KtQualifiedExpression) {
        super.visitQualifiedExpression(expression)
        val selector = expression.selectorExpression
        if (selector is KtNameReferenceExpression && names.isJavaClassProperty(selector.getReferencedName())) {
            forbiddenApi(javaClassProperty)?.let { reportAt(selector, it) }
        }
    }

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

internal abstract class QualifiedApiRule(config: Config, description: String) : Rule(config, description) {
    protected abstract fun violation(path: List<String>, call: Boolean): String?

    protected open fun expandPath(element: PsiElement, spelling: List<String>): List<String> = spelling

    override fun visitImportDirective(importDirective: KtImportDirective) {
        val path = importDirective.importedFqName?.pathSegments()?.map { it.asString() }.orEmpty()
        violation(path, call = false)?.let { reportAt(importDirective, it) }
    }

    override fun visitDotQualifiedExpression(expression: KtDotQualifiedExpression) {
        super.visitDotQualifiedExpression(expression)
        val path = expression.referencePath(expression.qualifiedName())
        val call = expression.selectorExpression is KtCallExpression
        val receiver = expression.receiverExpression
        if (receiver is KtDotQualifiedExpression && violation(receiver.referencePath(receiver.qualifiedName()), call = false) != null) {
            return
        }
        violation(path, call)?.let { reportAt(expression, it) }
    }

    override fun visitCallExpression(expression: KtCallExpression) {
        super.visitCallExpression(expression)
        val owner = expression.parent
        if (owner is KtDotQualifiedExpression && owner.selectorExpression == expression) return
        if (owner is KtSafeQualifiedExpression && owner.selectorExpression == expression) return
        val path = expression.referencePath(expression.calleeExpression.qualifiedName())
        violation(path, call = true)?.let { reportAt(expression, it) }
    }

    override fun visitCallableReferenceExpression(expression: KtCallableReferenceExpression) {
        super.visitCallableReferenceExpression(expression)
        val path = expression.receiverExpression?.let { receiver ->
            val qualifier = receiver.qualifiedName()
            if (qualifier.isEmpty()) return
            qualifier + expression.callableReference.getReferencedName()
        } ?: expression.callableReference.qualifiedName()
        violation(expression.referencePath(path), call = true)?.let { reportAt(expression, it) }
    }

    override fun visitUserType(type: KtUserType) {
        super.visitUserType(type)
        if (violation(type.referencePath(type.qualifier.qualifiedName()), call = false) == null) {
            violation(type.referencePath(type.qualifiedName()), call = false)?.let { reportAt(type, it) }
        }
    }

    private fun PsiElement.referencePath(spelling: List<String>) =
        if (spelling.isEmpty()) spelling else expandPath(this, spelling)
}

// Source-only analysis can match explicit imports/aliases and known default imports.
// Symbol analysis is needed for declarations in other files, inferred types, and ambiguous star imports.
internal class SourceApiNames(private val file: KtFile) {
    private val explicitImports = file.importDirectives.filterNot { it.isAllUnder }
        .mapNotNull { directive ->
            val path = directive.importedFqName?.pathSegments()?.map { it.asString() } ?: return@mapNotNull null
            (directive.aliasName ?: path.last()) to path
        }.toMap()
    private val starImports = file.importDirectives.filter { it.isAllUnder }
        .mapNotNull { it.importedFqName?.pathSegments()?.map { name -> name.asString() } }.toSet()

    // Receiver types are unavailable here; let the typed rule disambiguate same-file member names.
    fun isJavaClassProperty(name: String): Boolean {
        val imported = explicitImports[name]
        if (imported != null) return imported == javaClassProperty
        return name == javaClassProperty.last() && !file.anyDescendantOfType<KtNamedDeclaration> { it.name == name }
    }

    fun expand(element: PsiElement, spelling: List<String>): List<String> {
        val name = spelling.first()
        if (element.hasVisibleDeclaration(name)) return emptyList()
        explicitImports[name]?.let { return it + spelling.drop(1) }
        val candidates = sourceApiNames[name].orEmpty().filter { it.dropLast(1) in starImports || it in defaultKotlinNames }
        return candidates.singleOrNull()?.let { it + spelling.drop(1) } ?: spelling
    }
}

private fun PsiElement.hasVisibleDeclaration(name: String): Boolean {
    var child = this
    for (owner in parents) {
        val declarations = when (owner) {
            is KtBlockExpression -> owner.statements.asSequence().takeWhile { it != child }.plus(
                owner.statements.asSequence().filterIsInstance<KtNamedFunction>(),
            )
            is KtDeclarationContainer -> owner.declarations.asSequence()
            else -> emptySequence()
        }
        if (declarations.filterIsInstance<KtNamedDeclaration>().any { it.name == name }) return true
        if (owner is KtDeclarationWithBody && owner.valueParameters.any { it.name == name }) return true
        if (owner is KtTypeParameterListOwner && owner.typeParameters.any { it.name == name }) return true
        child = owner
    }
    return false
}

private class ImplicitUnitExpressionBody(config: Config) :
    Rule(config, "Use an expression body for a function whose only statement is a Unit expression."),
    RequiresAnalysisApi {
    override fun visitNamedFunction(function: KtNamedFunction) {
        super.visitNamedFunction(function)
        val statement = function.bodyBlockExpression?.statements?.singleOrNull() ?: return
        val expression = KtPsiUtil.safeDeparenthesize(statement)
        when (expression) {
            is KtDeclaration, is KtLoopExpression, is KtReturnExpression -> return
            is KtBinaryExpression -> if (KtTokens.ALL_ASSIGNMENTS.contains(expression.operationToken)) return
        }
        analyze(statement) {
            val type = statement.expressionType ?: return
            if (type.hasFlexibleNullability || !type.semanticallyEquals(builtinTypes.unit)) return
            if (!canUseAsValue(expression)) return
            if (statement.anyDescendantOfType<KtReturnExpression> { it.returnsFrom(function) }) return
            reportAt(statement, description)
        }
    }

    // Only these result positions inherit the enclosing expression's exhaustiveness requirements.
    private fun KaSession.canUseAsValue(expression: KtExpression): Boolean = when (val value = KtPsiUtil.safeDeparenthesize(expression)) {
        is KtIfExpression -> value.then?.let { canUseAsValue(it) } == true && value.`else`?.let { canUseAsValue(it) } == true
        is KtWhenExpression -> (value.elseExpression != null || requiresExhaustiveWhen(value)) &&
            value.entries.all { it.expression?.let { branch -> canUseAsValue(branch) } == true }
        is KtBlockExpression -> value.statements.lastOrNull()?.let { canUseAsValue(it) } ?: true
        is KtTryExpression -> canUseAsValue(value.tryBlock) && value.catchClauses.all { it.catchBody?.let { canUseAsValue(it) } == true }
        is KtLabeledExpression -> value.baseExpression?.let { canUseAsValue(it) } == true
        else -> true
    }

    private fun KaSession.requiresExhaustiveWhen(expression: KtWhenExpression): Boolean {
        val subject = expression.subjectExpression?.expressionType ?: return false
        val subjectClass = subject.expandedSymbol
        return subject.isBooleanType || subjectClass?.classKind == KaClassKind.ENUM_CLASS || subjectClass?.modality == KaSymbolModality.SEALED
    }

    private fun KtReturnExpression.returnsFrom(function: KtNamedFunction) =
        getLabelName() == null && parents.firstOrNull { it is KtNamedFunction || it is KtPropertyAccessor } == function
}

private class SealedWhenTypeBranch(config: Config) :
    Rule(config, "Use an is check for a singleton alternative in a sealed when expression."),
    RequiresAnalysisApi {
    override fun visitWhenExpression(expression: KtWhenExpression) {
        super.visitWhenExpression(expression)
        val subject = expression.subjectExpression ?: return
        analyze(expression) {
            val sealedType = subject.expressionType?.expandedSymbol ?: return
            if (sealedType.modality != KaSymbolModality.SEALED) return
            expression.entries.flatMap { it.conditions.filterIsInstance<KtWhenConditionWithExpression>() }.forEach { condition ->
                val value = condition.expression ?: return@forEach
                val branch = KtPsiUtil.safeDeparenthesize(value)
                val reference = (if (branch is KtQualifiedExpression) branch.selectorExpression else branch)
                    as? KtNameReferenceExpression ?: return@forEach
                if (reference.mainReference.resolveToSymbol() !is KaClassLikeSymbol) return@forEach
                val branchType = branch.expressionType ?: return@forEach
                if (branchType.expandedSymbol?.classKind?.isObject == true && branchType.isSubtypeOf(sealedType)) {
                    reportAt(condition, description)
                }
            }
        }
    }
}

private val decompose = listOf("com", "arkivanov", "decompose")
private val coroutineScope = listOf("kotlinx", "coroutines", "CoroutineScope")
private val mainScope = listOf("kotlinx", "coroutines", "MainScope")
private val kotlinResult = listOf("kotlin", "Result")
private val runCatching = listOf("kotlin", "runCatching")
private val javaClassProperty = listOf("kotlin", "jvm", "javaClass")
private val javaClassLoader = listOf("java", "lang", "ClassLoader")
private val defaultKotlinNames = setOf(kotlinResult, runCatching, javaClassLoader)
private val sourceApiNames = (defaultKotlinNames + setOf(coroutineScope, mainScope)).groupBy { it.last() }

private fun forbiddenApi(path: List<String>): String? = when {
    path.isIn(kotlinResult) || path == runCatching ->
        "Use ApiResult instead of kotlin.Result."

    path == coroutineScope || path == mainScope ->
        "Use a lifecycle-owned coroutine scope."

    path.isIn(listOf("kotlin", "reflect")) || path.isIn(listOf("java", "lang", "reflect")) ||
        path.isIn(listOf("java", "lang", "invoke")) ||
        path.isIn(listOf("java", "lang", "Class")) && path.size > 3 ||
        path.isIn(javaClassLoader) || path == javaClassProperty ->
        "Use typed access instead of reflection."

    path.isIn(listOf("android", "util", "Log")) -> "Use Kermit for logging."
    else -> null
}

internal fun List<String>.isIn(packagePath: List<String>) = take(packagePath.size) == packagePath

private fun KtExpression?.qualifiedName(): List<String> = when (this) {
    is KtNameReferenceExpression -> listOf(getReferencedName())
    is KtDotQualifiedExpression -> {
        val receiver = receiverExpression.qualifiedName()
        val selector = selectorExpression.let { if (it is KtCallExpression) it.calleeExpression else it }.qualifiedName()
        if (receiver.isEmpty() || selector.isEmpty()) emptyList() else receiver + selector
    }
    else -> emptyList()
}

internal fun KtUserType?.qualifiedName(): List<String> =
    this?.referencedName?.let { qualifier.qualifiedName() + it }.orEmpty()

internal fun Rule.reportAt(element: PsiElement, message: String) = report(Finding(Entity.from(element), message))
