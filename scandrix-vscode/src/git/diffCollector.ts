import * as crypto from 'node:crypto';
import * as fs from 'node:fs/promises';
import * as path from 'node:path';
import * as vscode from 'vscode';
import type { DiffCandidate, RepoRuleFile, ReviewScope } from '../types';
import type { GitBridge, GitRepository } from './gitBridge';
import {
  MAX_FILE_BYTES,
  MAX_TOTAL_PAYLOAD_BYTES,
  isContainedInRoot,
  looksBinaryContent,
  scrubSecretsFromText,
  shouldSkipCandidatePath,
} from './safetyFilter';

const WELL_KNOWN_RULE_FILES = [
  '.scandrix/rules.yaml',
  '.scandrix/rules.yml',
  '.scandrix/rules.json',
  '.drixy/rules.yaml',
  '.drixy/rules.yml',
  '.drixy/rules.json',
  'AGENTS.md',
  'CLAUDE.md',
  '.cursorrules',
  '.windsurfrules',
  '.github/copilot-instructions.md',
];

const DIFF_COLLECT_CONCURRENCY = 6;

export interface CollectedReviewBundle {
  candidates: DiffCandidate[];
  baseSha: string;
  headSha: string;
  recentMessages: string[];
  ruleFiles: RepoRuleFile[];
  skippedWarnings: string[];
  redactedSecretsCount: number;
}

interface CandidateMeta {
  path: string;
  oldPath?: string;
  status: DiffCandidate['status'];
  untracked: boolean;
}

function toPosixRel(rootPath: string, filePath: string): string {
  return path.relative(rootPath, filePath).split(path.sep).join('/');
}

function sha256(content: string): string {
  return crypto.createHash('sha256').update(content).digest('hex');
}

function buildUntrackedUnifiedDiff(relPath: string, content: string): string {
  const lines = content.replace(/\r\n/g, '\n').split('\n');
  const body = lines.map((line) => `+${line}`).join('\n');
  return `--- /dev/null\n+++ b/${relPath}\n@@ -0,0 +1,${lines.length} @@\n${body}\n`;
}

async function runWithConcurrency<T>(
  items: T[],
  concurrency: number,
  worker: (item: T) => Promise<void>,
): Promise<void> {
  let nextIdx = 0;
  const workers = Array.from({ length: Math.min(concurrency, items.length) }, async () => {
    while (nextIdx < items.length) {
      const idx = nextIdx++;
      const item = items[idx];
      if (item !== undefined) {
        await worker(item);
      }
    }
  });
  await Promise.all(workers);
}

export async function collectDiffBundle(
  git: GitBridge,
  repo: GitRepository,
  scope: ReviewScope,
  baseRef: string,
  respectGitIgnore: boolean,
): Promise<CollectedReviewBundle> {
  const rootPath = repo.rootUri.fsPath;
  const headSha = repo.state.HEAD?.commit ?? '';
  let baseSha = '';
  if (headSha) {
    if (scope === 'all' && baseRef) {
      baseSha = await git.resolveMergeBase(rootPath, baseRef);
    } else if (scope === 'committed' && baseRef) {
      baseSha = (await git.runGit(rootPath, ['rev-parse', baseRef])).trim();
    }
  }

  const candidateMap = new Map<string, CandidateMeta>();

  // 1. Committed changes (for 'all' and 'committed' scopes)
  if ((scope === 'all' || scope === 'committed') && baseSha && headSha && baseSha !== headSha) {
    const nameStatus = await git.runGit(rootPath, ['diff', '--name-status', '-M', baseSha, headSha]);
    for (const line of nameStatus.split(/\r?\n/)) {
      if (!line.trim()) continue;
      const parts = line.split('\t');
      const statusCol = parts[0] ?? 'M';
      const rawStatus = statusCol[0] ?? 'M';
      if (rawStatus === 'R' && parts.length >= 3) {
        const oldRel = parts[1]?.trim() ?? '';
        const newRel = parts[2]?.trim() ?? '';
        if (newRel) {
          candidateMap.set(newRel, { path: newRel, oldPath: oldRel || undefined, status: 'R', untracked: false });
        }
        continue;
      }
      const rel = parts[parts.length - 1]?.trim() ?? '';
      if (!rel) continue;
      candidateMap.set(rel, { path: rel, status: mapGitLetter(rawStatus), untracked: false });
    }
  }

  // 2. Uncommitted changes (for 'all' and 'uncommitted' scopes), including unborn repos and staged deletions recreated on disk
  if (scope === 'all' || scope === 'uncommitted') {
    const stagedDeleted = new Set<string>();
    for (const chg of repo.state.indexChanges) {
      const rel = toPosixRel(rootPath, chg.uri.fsPath);
      const status = !headSha ? 'A' : mapVscodeGitStatus(chg.status);
      const oldRel = chg.originalUri ? toPosixRel(rootPath, chg.originalUri.fsPath) : undefined;
      if (status === 'D') {
        stagedDeleted.add(rel);
      }
      candidateMap.set(rel, {
        path: rel,
        oldPath: oldRel && oldRel !== rel ? oldRel : candidateMap.get(rel)?.oldPath,
        status,
        untracked: !headSha,
      });
    }
    for (const chg of repo.state.workingTreeChanges) {
      const rel = toPosixRel(rootPath, chg.uri.fsPath);
      const status = !headSha ? 'U' : mapVscodeGitStatus(chg.status);
      const oldRel = chg.originalUri ? toPosixRel(rootPath, chg.originalUri.fsPath) : undefined;
      if (stagedDeleted.has(rel)) {
        candidateMap.set(rel, { path: rel, status: 'A', untracked: true });
      } else {
        candidateMap.set(rel, {
          path: rel,
          oldPath: oldRel && oldRel !== rel ? oldRel : candidateMap.get(rel)?.oldPath,
          status,
          untracked: !headSha || status === 'U',
        });
      }
    }
    for (const chg of repo.state.untrackedChanges ?? []) {
      const rel = toPosixRel(rootPath, chg.uri.fsPath);
      candidateMap.set(rel, { path: rel, status: stagedDeleted.has(rel) ? 'A' : 'U', untracked: true });
    }

    if (vscode.workspace.isTrusted) {
      const args = ['ls-files', '--others'];
      if (respectGitIgnore) {
        args.push('--exclude-standard');
      }
      const untrackedOut = await git.runGit(rootPath, args);
      for (const rel of untrackedOut.split(/\r?\n/)) {
        const clean = rel.trim();
        if (!clean) continue;
        if (!candidateMap.has(clean) || stagedDeleted.has(clean)) {
          candidateMap.set(clean, { path: clean, status: stagedDeleted.has(clean) ? 'A' : 'U', untracked: true });
        }
      }
    }
  }

  const skippedWarnings: string[] = [];
  let redactedSecretsCount = 0;
  let cumulativeBytes = 0;
  let budgetExceeded = false;
  const candidates: DiffCandidate[] = [];

  const entries = Array.from(candidateMap.values()).sort((a, b) => a.path.localeCompare(b.path));

  await runWithConcurrency(entries, DIFF_COLLECT_CONCURRENCY, async (meta) => {
    if (budgetExceeded) {
      skippedWarnings.push(`Skipped ${meta.path} (3.5 MiB batch budget reached)`);
      return;
    }

    const rel = meta.path;
    const skipCheck = shouldSkipCandidatePath(rel);
    if (skipCheck.skip) {
      skippedWarnings.push(`Skipped ${rel} (${skipCheck.reason})`);
      return;
    }

    const absPath = path.join(rootPath, rel);
    let afterText = '';
    let beforeText = '';

    if (meta.status !== 'D') {
      const contained = await isContainedInRoot(rootPath, absPath);
      if (!contained) {
        skippedWarnings.push(`Skipped ${rel} (symlink escapes repository root)`);
        return;
      }
      try {
        const stat = await fs.stat(absPath);
        if (!stat.isFile()) {
          return;
        }
        if (stat.size > MAX_FILE_BYTES) {
          skippedWarnings.push(`Skipped ${rel} (exceeds 2 MB cap)`);
          return;
        }
        const buf = await fs.readFile(absPath);
        if (looksBinaryContent(buf)) {
          skippedWarnings.push(`Skipped ${rel} (binary content)`);
          return;
        }
        afterText = buf.toString('utf8');
      } catch {
        return;
      }
    }

    const oldLookupPath = meta.oldPath || rel;
    let rawDiff = '';
    if (meta.untracked || !headSha) {
      rawDiff = buildUntrackedUnifiedDiff(rel, afterText);
    } else if (scope === 'committed' && baseSha && headSha) {
      rawDiff = await git.runGit(rootPath, ['diff', '-M', baseSha, headSha, '--', oldLookupPath, ...(oldLookupPath !== rel ? [rel] : [])]);
      if (!rawDiff.trim()) {
        try {
          rawDiff = await repo.diffBetween(baseSha, headSha, absPath);
        } catch {
          rawDiff = '';
        }
      }
      beforeText = await git.runGit(rootPath, ['show', `${baseSha}:${oldLookupPath}`]);
      if (meta.status !== 'D') {
        afterText = await git.runGit(rootPath, ['show', `${headSha}:${rel}`]);
      }
    } else if (scope === 'all' && baseSha) {
      rawDiff = await git.runGit(rootPath, ['diff', '-M', baseSha, '--', oldLookupPath, ...(oldLookupPath !== rel ? [rel] : [])]);
      if (!rawDiff.trim()) {
        try {
          rawDiff = await repo.diffWithHEAD(absPath);
        } catch {
          rawDiff = '';
        }
      }
      beforeText = await git.runGit(rootPath, ['show', `${baseSha}:${oldLookupPath}`]);
    } else {
      let stagedDiff = '';
      let wtDiff = '';
      try {
        stagedDiff = await repo.diffIndexWithHEAD(absPath);
      } catch {
        stagedDiff = '';
      }
      try {
        wtDiff = await repo.diffWithHEAD(absPath);
      } catch {
        wtDiff = '';
      }
      rawDiff = wtDiff || stagedDiff;
      beforeText = headSha ? await git.runGit(rootPath, ['show', `${headSha}:${oldLookupPath}`]) : '';
    }

    if (!rawDiff.trim()) {
      return;
    }

    const scrubbedDiff = scrubSecretsFromText(rawDiff);
    const scrubbedBefore = scrubSecretsFromText(beforeText);
    const scrubbedAfter = scrubSecretsFromText(afterText);
    redactedSecretsCount += scrubbedDiff.redactedCount;

    const diffByteSize = Buffer.byteLength(scrubbedDiff.scrubbed, 'utf8');
    if (cumulativeBytes + diffByteSize > MAX_TOTAL_PAYLOAD_BYTES) {
      budgetExceeded = true;
      skippedWarnings.push(`Skipped ${rel} (exceeds 3.5 MiB payload budget)`);
      return;
    }
    cumulativeBytes += diffByteSize;

    const digest = sha256(`${meta.status}:${scrubbedDiff.scrubbed}:${scrubbedAfter.scrubbed}`);
    candidates.push({
      path: rel,
      status: meta.status,
      sha256: digest,
      diff: scrubbedDiff.scrubbed,
      untracked: meta.untracked,
      selected: true,
      byteSize: diffByteSize,
      beforeSnippet: scrubbedBefore.scrubbed.slice(0, 64 * 1024),
      afterSnippet: scrubbedAfter.scrubbed.slice(0, 64 * 1024),
    });
  });

  candidates.sort((a, b) => a.path.localeCompare(b.path));
  const recentMessages = headSha ? await git.getRecentCommitMessages(rootPath, baseRef, 5) : [];
  const ruleFiles = await collectRuleFiles(rootPath);

  return {
    candidates,
    baseSha,
    headSha,
    recentMessages,
    ruleFiles,
    skippedWarnings,
    redactedSecretsCount,
  };
}

async function collectRuleFiles(rootPath: string): Promise<RepoRuleFile[]> {
  const out: RepoRuleFile[] = [];
  for (const rel of WELL_KNOWN_RULE_FILES) {
    const abs = path.join(rootPath, rel);
    if (!(await isContainedInRoot(rootPath, abs))) {
      continue;
    }
    try {
      const stat = await fs.stat(abs);
      if (!stat.isFile() || stat.size > 32 * 1024) {
        continue;
      }
      const raw = await fs.readFile(abs, 'utf8');
      const { scrubbed } = scrubSecretsFromText(raw);
      out.push({ path: rel, content: scrubbed });
    } catch {
      // File not present
    }
  }
  return out;
}

function mapGitLetter(letter: string): DiffCandidate['status'] {
  switch (letter) {
    case 'A':
      return 'A';
    case 'D':
      return 'D';
    case 'R':
      return 'R';
    case 'U':
      return 'U';
    default:
      return 'M';
  }
}

function mapVscodeGitStatus(code: number): DiffCandidate['status'] {
  switch (code) {
    case 1:
      return 'A';
    case 2:
    case 6:
      return 'D';
    case 3:
      return 'R';
    case 7:
      return 'U';
    default:
      return 'M';
  }
}
