import * as fs from 'node:fs/promises';
import * as path from 'node:path';

export const MAX_FILE_BYTES = 2 * 1024 * 1024; // 2 MB per file
export const MAX_TOTAL_PAYLOAD_BYTES = 3.5 * 1024 * 1024; // Leave headroom under 4 MiB server limit

const SHADER_EXTENSIONS = new Set([
  '.glsl',
  '.wgsl',
  '.hlsl',
  '.vert',
  '.frag',
  '.comp',
  '.geom',
  '.tesc',
  '.tese',
  '.metal',
  '.shader',
]);

const SKIPPED_EXACT_FILENAMES = new Set([
  'package-lock.json',
  'yarn.lock',
  'pnpm-lock.yaml',
  'bun.lockb',
  'go.sum',
  'cargo.lock',
  'poetry.lock',
  'gemfile.lock',
  'composer.lock',
  '.ds_store',
]);

const SKIPPED_BINARY_EXTENSIONS = new Set([
  '.png',
  '.jpg',
  '.jpeg',
  '.gif',
  '.webp',
  '.ico',
  '.pdf',
  '.zip',
  '.tar',
  '.gz',
  '.7z',
  '.woff',
  '.woff2',
  '.ttf',
  '.otf',
  '.eot',
  '.exe',
  '.dll',
  '.so',
  '.dylib',
  '.wasm',
  '.mp4',
  '.mov',
  '.mp3',
  '.sqlite',
  '.db',
  '.pyc',
]);

const SECRET_FILE_PATTERNS = [
  /(^|\/)\.env(\..+)?$/i,
  /\.(pem|key|p12|pfx|jks|keystore)$/i,
  /(^|\/)id_(rsa|ed25519|ecdsa)$/i,
  /(^|\/)\.npmrc$/i,
  /(^|\/)\.pypirc$/i,
];

const SECRET_VALUE_PATTERNS: Array<{ name: string; regex: RegExp }> = [
  { name: 'private_key', regex: /-----BEGIN (?:RSA |EC |OPENSSH |DSA )?PRIVATE KEY-----[\s\S]*?-----END (?:RSA |EC |OPENSSH |DSA )?PRIVATE KEY-----/g },
  { name: 'aws_access_key', regex: /\bAKIA[0-9A-Z]{16}\b/g },
  { name: 'github_token', regex: /\b(?:ghp|gho|ghu|ghs|ghr)_[A-Za-z0-9]{20,}\b/g },
  { name: 'github_pat', regex: /\bgithub_pat_[A-Za-z0-9_]{22,}\b/g },
  { name: 'gitlab_pat', regex: /\bglpat-[A-Za-z0-9_-]{20,}\b/g },
  { name: 'stripe_secret', regex: /\b(?:sk|rk)_(?:live|test)_[A-Za-z0-9]{16,}\b/g },
  { name: 'anthropic_key', regex: /\bsk-ant-[A-Za-z0-9_-]{20,}\b/g },
  { name: 'openai_key', regex: /\bsk-(?:proj-)?[A-Za-z0-9_-]{24,}\b/g },
  { name: 'slack_token', regex: /\bxox[baprs]-[0-9A-Za-z-]{10,}\b/g },
  { name: 'jwt_token', regex: /\beyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\b/g },
  { name: 'db_connection_uri', regex: /\b(?:postgres(?:ql)?|mysql|redis|rediss|amqps?|mongodb(?:\+srv)?):\/\/[^:\s/'"]+:[^@\s'"]+@[^\s'"]+/gi },
  { name: 'gcp_private_key_id', regex: /("private_key_id"\s*:\s*")([a-f0-9]{20,})(")/gi },
  { name: 'generic_secret_assign', regex: /((?:api[_-]?key|secret[_-]?key|password|passwd|auth[_-]?token|client[_-]?secret)\s*[:=]\s*['"])([^'"\n]{12,})(['"])/gi },
];

export function shouldSkipCandidatePath(relPosixPath: string): { skip: boolean; reason?: string } {
  const normalized = relPosixPath.replace(/\\/g, '/').trim();
  if (!normalized || normalized.startsWith('/') || normalized.includes('..')) {
    return { skip: true, reason: 'invalid_path' };
  }

  for (const pat of SECRET_FILE_PATTERNS) {
    if (pat.test(normalized)) {
      return { skip: true, reason: 'sensitive_credential_file' };
    }
  }

  const base = path.posix.basename(normalized).toLowerCase();
  if (SKIPPED_EXACT_FILENAMES.has(base)) {
    return { skip: true, reason: 'lockfile' };
  }

  const ext = path.posix.extname(base);
  if (SHADER_EXTENSIONS.has(ext)) {
    return { skip: false };
  }

  if (base.endsWith('.min.css') || base.endsWith('.min.js') || base.endsWith('.bundle.js')) {
    return { skip: true, reason: 'minified_asset' };
  }

  if (SKIPPED_BINARY_EXTENSIONS.has(ext)) {
    return { skip: true, reason: 'binary_extension' };
  }

  return { skip: false };
}

export function looksBinaryContent(buf: Uint8Array): boolean {
  const sampleLen = Math.min(buf.length, 4096);
  for (let i = 0; i < sampleLen; i++) {
    if (buf[i] === 0) {
      return true;
    }
  }
  return false;
}

export function scrubSecretsFromText(input: string): { scrubbed: string; redactedCount: number } {
  let out = input;
  let redactedCount = 0;

  for (const { name, regex } of SECRET_VALUE_PATTERNS) {
    regex.lastIndex = 0;
    if (name === 'generic_secret_assign' || name === 'gcp_private_key_id') {
      out = out.replace(regex, (_full, prefix: string, _secret: string, suffix: string) => {
        redactedCount++;
        return `${prefix}[REDACTED_BY_SCANDRIX_LOCAL_GUARD]${suffix}`;
      });
    } else {
      out = out.replace(regex, () => {
        redactedCount++;
        return `[REDACTED_${name.toUpperCase()}_BY_SCANDRIX]`;
      });
    }
  }

  return { scrubbed: out, redactedCount };
}

export function resolveSafeRepoPath(repoRoot: string, relPath: string): string | null {
  const root = path.resolve(repoRoot);
  const raw = String(relPath ?? '').replace(/\\/g, '/').trim();
  if (!root || !raw || raw.includes('\0') || raw.startsWith('/') || /^[a-zA-Z]:/.test(raw)) {
    return null;
  }
  const normalized = path.posix.normalize(raw);
  if (normalized === '.' || normalized === '..' || normalized.startsWith('../') || normalized.includes('/../')) {
    return null;
  }
  const candidate = path.resolve(root, ...normalized.split('/'));
  const rel = path.relative(root, candidate);
  if (!rel || rel.startsWith('..') || path.isAbsolute(rel)) {
    return null;
  }
  return candidate;
}

export async function isContainedInRoot(repoRoot: string, candidateAbsPath: string): Promise<boolean> {
  try {
    const [realRoot, realTarget] = await Promise.all([
      fs.realpath(repoRoot),
      fs.realpath(candidateAbsPath),
    ]);
    const rootWithSep = realRoot.endsWith(path.sep) ? realRoot : realRoot + path.sep;
    return realTarget === realRoot || realTarget.startsWith(rootWithSep);
  } catch {
    return false;
  }
}

export function extractTicketRefs(messages: string[]): string[] {
  const refs = new Set<string>();
  const re = /\b([A-Z]{2,10}-\d{1,6})\b/g;
  for (const msg of messages) {
    let m: RegExpExecArray | null;
    while ((m = re.exec(msg)) !== null) {
      if (m[1]) {
        refs.add(m[1]);
      }
    }
  }
  return Array.from(refs).slice(0, 10);
}
