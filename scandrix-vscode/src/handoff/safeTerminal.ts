import * as crypto from 'node:crypto';
import * as fs from 'node:fs/promises';
import * as os from 'node:os';
import * as path from 'node:path';

export type TerminalCliAgent = 'claude-code' | 'codex-cli' | 'opencode';

// Keep safely below Linux MAX_ARG_STRLEN (128 KB) per argument
export const MAX_POSIX_INLINE_PROMPT_BYTES = 64 * 1024;

export function buildSafeTerminalInvocation(
  cliBin: string,
  tempFilePath: string,
  platform: NodeJS.Platform = process.platform,
  promptByteLength = 0,
): string {
  if (platform === 'win32') {
    const psSingleQuoted = tempFilePath.replace(/'/g, "''");
    return `& ${cliBin} (Get-Content -Raw -LiteralPath '${psSingleQuoted}'); Remove-Item -Force -LiteralPath '${psSingleQuoted}' -ErrorAction SilentlyContinue`;
  }

  const posixSingleQuoted = tempFilePath.replace(/'/g, "'\\''");
  if (promptByteLength > MAX_POSIX_INLINE_PROMPT_BYTES) {
    return `cat '${posixSingleQuoted}' | ${cliBin} && rm -f '${posixSingleQuoted}'`;
  }
  return `${cliBin} "$(cat '${posixSingleQuoted}')" && rm -f '${posixSingleQuoted}'`;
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
  const fileName = `scandrix-fix-${crypto.randomBytes(16).toString('hex')}.md`;
  const tempPath = path.join(os.tmpdir(), fileName);
  // Exclusive create (O_CREAT | O_EXCL) prevents symlink pre-planting attacks
  const handle = await fs.open(tempPath, 'wx', 0o600);
  try {
    await handle.writeFile(promptMarkdown, 'utf8');
  } finally {
    await handle.close();
  }
  return tempPath;
}
