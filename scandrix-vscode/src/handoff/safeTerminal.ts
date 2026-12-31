import * as crypto from 'node:crypto';
import * as fs from 'node:fs/promises';
import * as os from 'node:os';
import * as path from 'node:path';

export type TerminalCliAgent = 'claude-code' | 'codex-cli' | 'opencode';

// Keep safely below Linux MAX_ARG_STRLEN (128 KB) per argument
export const MAX_POSIX_INLINE_PROMPT_BYTES = 64 * 1024;
const TEMP_FILE_PREFIX = 'scandrix-fix-';
const STALE_TEMP_MAX_AGE_MS = 60 * 60 * 1000;

export function stripTerminalControlChars(input: string): string {
  // Strip ANSI/OSC escape sequences and C0/C1 control chars (including \r) except \t and \n to avoid terminal injection.
  return input
    .replace(/\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)/g, '')
    .replace(/\x1b\[[0-9;?]*[ -/]*[@-~]/g, '')
    .replace(/[\x00-\x08\x0b\x0c\x0d\x0e-\x1f\x7f-\x9f]/g, '');
}

export function buildSafeTerminalInvocation(
  cliBin: string,
  tempFilePath: string,
  platform: NodeJS.Platform = process.platform,
  promptByteLength = 0,
): string {
  if (platform === 'win32') {
    const psSingleQuoted = tempFilePath.replace(/'/g, "''");
    return `& ${cliBin} -- (Get-Content -Raw -Encoding UTF8 -LiteralPath '${psSingleQuoted}'); Remove-Item -Force -LiteralPath '${psSingleQuoted}' -ErrorAction SilentlyContinue`;
  }

  const posixSingleQuoted = tempFilePath.replace(/'/g, "'\\''");
  if (promptByteLength > MAX_POSIX_INLINE_PROMPT_BYTES) {
    return `cat '${posixSingleQuoted}' | ${cliBin}; rm -f '${posixSingleQuoted}'`;
  }
  return `${cliBin} -- "$(cat '${posixSingleQuoted}')"; rm -f '${posixSingleQuoted}'`;
}

export function resolveCliBinary(agentType: TerminalCliAgent): string {
  switch (agentType) {
    case 'codex-cli':
      return 'codex';
    case 'opencode':
      return 'opencode';
    case 'claude-code':
    default:
      return 'claude';
  }
}

export async function writeSecurePromptTempFile(promptMarkdown: string): Promise<string> {
  await cleanupStalePromptTempFiles(STALE_TEMP_MAX_AGE_MS);
  const safePrompt = stripTerminalControlChars(promptMarkdown);
  const fileName = `${TEMP_FILE_PREFIX}${crypto.randomBytes(16).toString('hex')}.md`;
  const tempPath = path.join(os.tmpdir(), fileName);
  // Exclusive create (O_CREAT | O_EXCL) prevents symlink pre-planting attacks
  const handle = await fs.open(tempPath, 'wx', 0o600);
  try {
    await handle.writeFile(safePrompt, 'utf8');
  } finally {
    await handle.close();
  }
  return tempPath;
}

export async function cleanupStalePromptTempFiles(
  maxAgeMs = 24 * 60 * 60 * 1000,
  tempDir = os.tmpdir(),
  nowMs = Date.now(),
): Promise<number> {
  let removed = 0;
  try {
    const entries = await fs.readdir(tempDir);
    for (const entry of entries) {
      if (!/^scandrix-fix-[0-9a-f]{32}\.md$/.test(entry)) {
        continue;
      }
      const fullPath = path.join(tempDir, entry);
      try {
        const stat = await fs.lstat(fullPath);
        if (!stat.isFile() || nowMs - stat.mtimeMs < maxAgeMs) {
          continue;
        }
        await fs.rm(fullPath, { force: true });
        removed++;
      } catch {
        // Ignore racing deletions or permission errors on temp files
      }
    }
  } catch {
    // Ignore unreadable temp directory
  }
  return removed;
}
