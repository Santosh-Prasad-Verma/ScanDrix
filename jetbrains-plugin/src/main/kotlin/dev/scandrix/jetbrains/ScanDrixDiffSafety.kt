package dev.scandrix.jetbrains

import java.nio.charset.StandardCharsets
import java.security.MessageDigest

object ScanDrixDiffSafety {
    const val MAX_FILE_BYTES = 2 * 1024 * 1024
    const val MAX_TOTAL_PAYLOAD_BYTES = 3_500_000
    private const val MAX_SNIPPET_CHARS = 64 * 1024

    private val shaderExtensions = setOf(
        ".glsl", ".wgsl", ".hlsl", ".vert", ".frag", ".comp",
        ".geom", ".tesc", ".tese", ".metal", ".shader"
    )

    private val skippedExactFilenames = setOf(
        "package-lock.json", "yarn.lock", "pnpm-lock.yaml", "bun.lockb",
        "go.sum", "cargo.lock", "poetry.lock", "gemfile.lock",
        "composer.lock", ".ds_store"
    )

    private val skippedBinaryExtensions = setOf(
        ".png", ".jpg", ".jpeg", ".gif", ".webp", ".ico", ".pdf",
        ".zip", ".tar", ".gz", ".7z", ".woff", ".woff2", ".ttf", ".otf", ".eot",
        ".exe", ".dll", ".so", ".dylib", ".wasm", ".mp4", ".mov", ".mp3",
        ".sqlite", ".db", ".pyc"
    )

    private val secretFilePatterns = listOf(
        Regex("""(^|/)\.env(\.(?!example$|template$|sample$).+)?$""", RegexOption.IGNORE_CASE),
        Regex("""(^|/)[^/]+\.env$""", RegexOption.IGNORE_CASE),
        Regex("""\.(pem|key|p8|p12|pfx|jks|keystore|kdbx|gpg|ovpn|tfstate(?:\.backup)?|tfvars)$""", RegexOption.IGNORE_CASE),
        Regex("""(^|/)id_(rsa|dsa|ed25519|ecdsa)$""", RegexOption.IGNORE_CASE),
        Regex("""(^|/)\.aws/credentials$""", RegexOption.IGNORE_CASE),
        Regex("""(^|/)\.docker/config\.json$""", RegexOption.IGNORE_CASE),
        Regex("""(^|/)\.git-credentials$""", RegexOption.IGNORE_CASE),
        Regex("""(^|/)\.pgpass$""", RegexOption.IGNORE_CASE),
        Regex("""(^|/)\.npmrc$""", RegexOption.IGNORE_CASE),
        Regex("""(^|/)\.pypirc$""", RegexOption.IGNORE_CASE),
        Regex("""(^|/)\.netrc$""", RegexOption.IGNORE_CASE),
        Regex("""(^|/)kubeconfig$""", RegexOption.IGNORE_CASE),
        Regex("""(^|/)(?:credentials\.json|service[-_]?account[^/]*\.json|secrets?\.(?:ya?ml|json))$""", RegexOption.IGNORE_CASE)
    )

    private val secretValuePatterns: List<Pair<String, Regex>> = listOf(
        "private_key" to Regex("""-----BEGIN (?:RSA |EC |OPENSSH |DSA |ENCRYPTED |PGP )?PRIVATE KEY(?: BLOCK)?-----[\s\S]*?(?:-----END (?:RSA |EC |OPENSSH |DSA |ENCRYPTED |PGP )?PRIVATE KEY(?: BLOCK)?-----|$)"""),
        "aws_access_key" to Regex("""\bAKIA[0-9A-Z]{16}\b"""),
        "google_api_key" to Regex("""\bAIza[0-9A-Za-z_-]{35}\b"""),
        "github_token" to Regex("""\b(?:ghp|gho|ghu|ghs|ghr)_[A-Za-z0-9]{20,}\b"""),
        "github_pat" to Regex("""\bgithub_pat_[A-Za-z0-9_]{22,}\b"""),
        "gitlab_pat" to Regex("""\bglpat-[A-Za-z0-9_-]{20,}\b"""),
        "stripe_secret" to Regex("""\b(?:sk|rk)_(?:live|test)_[A-Za-z0-9]{16,}\b"""),
        "anthropic_key" to Regex("""\bsk-ant-[A-Za-z0-9_-]{20,}\b"""),
        "openai_key" to Regex("""\bsk-(?:proj-)?[A-Za-z0-9_-]{24,}\b"""),
        "sendgrid_key" to Regex("""\bSG\.[A-Za-z0-9._-]{20,}\b"""),
        "hf_token" to Regex("""\bhf_[A-Za-z0-9]{20,}\b"""),
        "resend_key" to Regex("""\bre_[A-Za-z0-9_]{20,}\b"""),
        "groq_key" to Regex("""\bgsk_[A-Za-z0-9]{20,}\b"""),
        "slack_token" to Regex("""\bxox[baprs]-[0-9A-Za-z-]{10,}\b"""),
        "slack_webhook" to Regex("""https://hooks\.slack\.com/services/[A-Za-z0-9/_-]+"""),
        "razorpay_key" to Regex("""\brzp_(?:live|test)_[A-Za-z0-9]{14,}\b"""),
        "posthog_key" to Regex("""\bph[cx]_[A-Za-z0-9]{20,}\b"""),
        "doppler_token" to Regex("""\bdp\.st\.[A-Za-z0-9._-]{20,}\b"""),
        "cloudflare_token" to Regex("""\bcfut_[A-Za-z0-9_-]{20,}\b"""),
        "twilio_key" to Regex("""\b(?:AC|SK)[0-9a-f]{32}\b"""),
        "jwt_token" to Regex("""\beyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\b"""),
        "db_connection_uri" to Regex("""\b(?:postgres(?:ql)?|mysql|redis|rediss|amqps?|mongodb(?:\+srv)?):\/\/[^:\s/'"]+:[^@\s'"]+@[^\s'"]+""", RegexOption.IGNORE_CASE)
    )

    private val gcpPrivateKeyIdPattern = Regex("""("private_key_id"\s*:\s*")([a-f0-9]{20,})(")""", RegexOption.IGNORE_CASE)
    private val awsSecretKeyPattern = Regex("""(AWS_SECRET_ACCESS_KEY\s*[:=]\s*['"]?)([A-Za-z0-9/+=]{32,})(['"]?)""", RegexOption.IGNORE_CASE)
    private val bearerTokenPattern = Regex("""(Authorization\s*:\s*Bearer\s+)([A-Za-z0-9._~+/=-]{12,})""", RegexOption.IGNORE_CASE)
    private val genericSecretAssignPattern = Regex("""((?:api[_-]?key|secret[_-]?key|password|passwd|auth[_-]?token|access[_-]?token|refresh[_-]?token|client[_-]?secret)\s*[:=]\s*['"]?)([^\s'",;\n}]{6,})(['"]?)""", RegexOption.IGNORE_CASE)

    fun shouldSkipCandidatePath(relPath: String): Pair<Boolean, String?> {
        val normalized = relPath.replace('\\', '/').trim()
        if (
            normalized.isEmpty() ||
            normalized.startsWith("/") ||
            normalized.contains('\u0000') ||
            Regex("""^[A-Za-z]:""").containsMatchIn(normalized) ||
            normalized.split('/').any { it == ".." }
        ) {
            return true to "invalid_path"
        }
        for (pat in secretFilePatterns) {
            if (pat.containsMatchIn(normalized)) {
                return true to "sensitive_credential_file"
            }
        }
        val base = normalized.substringAfterLast('/').lowercase()
        if (base in skippedExactFilenames) {
            return true to "lockfile"
        }
        val dotIdx = base.lastIndexOf('.')
        val ext = if (dotIdx >= 0) base.substring(dotIdx) else ""
        if (ext in shaderExtensions) {
            return false to null
        }
        if (base.endsWith(".min.css") || base.endsWith(".min.js") || base.endsWith(".bundle.js")) {
            return true to "minified_asset"
        }
        if (ext in skippedBinaryExtensions) {
            return true to "binary_extension"
        }
        return false to null
    }

    fun looksBinaryContent(bytes: ByteArray): Boolean {
        val limit = minOf(bytes.size, 4096)
        for (i in 0 until limit) {
            if (bytes[i].toInt() == 0) return true
        }
        return false
    }

    fun scrubSecretsFromText(input: String): Pair<String, Int> {
        var out = input
        var count = 0
        for ((name, regex) in secretValuePatterns) {
            out = regex.replace(out) {
                count++
                "[REDACTED_${name.uppercase()}_BY_SCANDRIX]"
            }
        }
        out = gcpPrivateKeyIdPattern.replace(out) { mr ->
            count++
            "${mr.groupValues[1]}[REDACTED_BY_SCANDRIX_LOCAL_GUARD]${mr.groupValues[3]}"
        }
        out = awsSecretKeyPattern.replace(out) { mr ->
            count++
            "${mr.groupValues[1]}[REDACTED_BY_SCANDRIX_LOCAL_GUARD]${mr.groupValues[3]}"
        }
        out = bearerTokenPattern.replace(out) { mr ->
            count++
            "${mr.groupValues[1]}[REDACTED_BY_SCANDRIX_LOCAL_GUARD]"
        }
        out = genericSecretAssignPattern.replace(out) { mr ->
            count++
            "${mr.groupValues[1]}[REDACTED_BY_SCANDRIX_LOCAL_GUARD]${mr.groupValues[3]}"
        }
        return out to count
    }

    fun sha256Hex(content: String): String {
        val digest = MessageDigest.getInstance("SHA-256").digest(content.toByteArray(StandardCharsets.UTF_8))
        return digest.joinToString("") { "%02x".format(it) }
    }

    fun buildUnifiedDiff(relPath: String, status: String, beforeText: String, afterText: String): String {
        val cleanPath = relPath.replace('\\', '/').trimStart('/')
        val beforeLines = splitLines(beforeText)
        val afterLines = splitLines(afterText)

        if (status == "A" || status == "U") {
            val body = afterLines.joinToString("\n") { "+$it" }
            return "diff --git a/$cleanPath b/$cleanPath\nnew file mode 100644\n--- /dev/null\n+++ b/$cleanPath\n@@ -0,0 +1,${afterLines.size} @@\n$body\n"
        }
        if (status == "D") {
            val body = beforeLines.joinToString("\n") { "-$it" }
            return "diff --git a/$cleanPath b/$cleanPath\ndeleted file mode 100644\n--- a/$cleanPath\n+++ /dev/null\n@@ -1,${beforeLines.size} +0,0 @@\n$body\n"
        }

        // Trim unchanged prefix/suffix to emit a compact unified diff hunk with 3 context lines.
        var prefix = 0
        val minLen = minOf(beforeLines.size, afterLines.size)
        while (prefix < minLen && beforeLines[prefix] == afterLines[prefix]) {
            prefix++
        }
        var suffix = 0
        while (
            suffix < (beforeLines.size - prefix) &&
            suffix < (afterLines.size - prefix) &&
            beforeLines[beforeLines.size - 1 - suffix] == afterLines[afterLines.size - 1 - suffix]
        ) {
            suffix++
        }
        if (prefix + suffix == beforeLines.size && beforeLines.size == afterLines.size) {
            return ""
        }

        val ctxBefore = maxOf(0, prefix - 3)
        val ctxAfterBeforeEnd = minOf(beforeLines.size, beforeLines.size - suffix + 3)
        val ctxAfterNewEnd = minOf(afterLines.size, afterLines.size - suffix + 3)

        val oldStart = ctxBefore + 1
        val oldCount = ctxAfterBeforeEnd - ctxBefore
        val newStart = ctxBefore + 1
        val newCount = ctxAfterNewEnd - ctxBefore

        val sb = StringBuilder()
        sb.append("diff --git a/").append(cleanPath).append(" b/").append(cleanPath).append('\n')
        sb.append("--- a/").append(cleanPath).append('\n')
        sb.append("+++ b/").append(cleanPath).append('\n')
        sb.append("@@ -").append(oldStart).append(',').append(oldCount)
            .append(" +").append(newStart).append(',').append(newCount).append(" @@\n")

        for (i in ctxBefore until prefix) {
            sb.append(' ').append(beforeLines[i]).append('\n')
        }
        for (i in prefix until (beforeLines.size - suffix)) {
            sb.append('-').append(beforeLines[i]).append('\n')
        }
        for (i in prefix until (afterLines.size - suffix)) {
            sb.append('+').append(afterLines[i]).append('\n')
        }
        val tailStart = beforeLines.size - suffix
        for (i in tailStart until ctxAfterBeforeEnd) {
            sb.append(' ').append(beforeLines[i]).append('\n')
        }
        return sb.toString()
    }

    fun prepareChangedFilePayload(
        relPath: String,
        status: String,
        beforeText: String,
        afterText: String,
        untracked: Boolean
    ): ChangedFilePayload? {
        val (skip, _) = shouldSkipCandidatePath(relPath)
        if (skip) return null

        val (scrubbedBefore, _) = scrubSecretsFromText(beforeText)
        val (scrubbedAfter, _) = scrubSecretsFromText(afterText)
        val diff = buildUnifiedDiff(relPath, status, scrubbedBefore, scrubbedAfter)
        if (diff.isBlank()) return null

        val hashInput = if (status == "D") scrubbedBefore else scrubbedAfter
        return ChangedFilePayload(
            path = relPath.replace('\\', '/').trim(),
            status = status,
            sha256 = sha256Hex(hashInput),
            diff = diff,
            untracked = untracked,
            beforeSnippet = scrubbedBefore.take(MAX_SNIPPET_CHARS),
            afterSnippet = scrubbedAfter.take(MAX_SNIPPET_CHARS)
        )
    }

    private fun splitLines(text: String): List<String> {
        if (text.isEmpty()) return emptyList()
        val normalized = text.replace("\r\n", "\n").removeSuffix("\n")
        return if (normalized.isEmpty()) listOf("") else normalized.split('\n')
    }
}
