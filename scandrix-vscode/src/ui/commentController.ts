import * as fs from 'node:fs/promises';
import * as vscode from 'vscode';
import { isContainedInRoot, resolveSafeRepoPath } from '../git/safetyFilter';
import type { IdeFinding } from '../types';
import { findMatchingLineWindow } from './lineAnchor';

export interface CommentThreadBinding {
  finding: IdeFinding;
  repoRoot: string;
  thread: vscode.CommentThread;
}

export class InlineCommentManager implements vscode.Disposable {
  private readonly controller: vscode.CommentController;
  private readonly bindings = new Map<string, CommentThreadBinding>();

  constructor() {
    this.controller = vscode.comments.createCommentController('scandrix', 'ScanDrix AI Code Review');
    this.controller.options = {
      placeHolder: 'ScanDrix inline review findings are read-only.',
    };
  }

  dispose(): void {
    this.clearAll();
    this.controller.dispose();
  }

  clearAll(): void {
    for (const binding of this.bindings.values()) {
      binding.thread.dispose();
    }
    this.bindings.clear();
  }

  getBinding(findingId: string): CommentThreadBinding | undefined {
    return this.bindings.get(findingId);
  }

  findByThread(thread: vscode.CommentThread): CommentThreadBinding | undefined {
    for (const binding of this.bindings.values()) {
      if (binding.thread === thread) {
        return binding;
      }
    }
    return undefined;
  }

  upsertFindingThread(finding: IdeFinding, repoRoot: string, forceOpen = false): void {
    if (finding.isNitpick && !forceOpen) {
      return;
    }
    if (finding.status === 'ignored' || finding.status === 'applied') {
      this.removeFindingThread(finding.id);
      return;
    }

    const existing = this.bindings.get(finding.id);
    if (existing) {
      if (forceOpen) {
        existing.thread.collapsibleState = vscode.CommentThreadCollapsibleState.Expanded;
      }
      return;
    }

    const absPath = resolveSafeRepoPath(repoRoot, finding.filePath);
    if (!absPath) {
      return;
    }
    const uri = vscode.Uri.file(absPath);
    const startZero = Math.max(0, finding.startLine - 1);
    const endZero = Math.max(startZero, finding.endLine - 1);
    const range = new vscode.Range(startZero, 0, endZero, Number.MAX_SAFE_INTEGER);

    const md = new vscode.MarkdownString(buildCommentMarkdown(finding));
    md.isTrusted = false;

    const comment: vscode.Comment = {
      author: { name: `ScanDrix · ${finding.severity} · ${finding.category}` },
      body: md,
      mode: vscode.CommentMode.Preview,
    };

    const thread = this.controller.createCommentThread(uri, range, [comment]);
    thread.canReply = false;
    thread.label = `${finding.severity}: ${finding.title}`;
    thread.contextValue = finding.suggestion?.replacement ? 'hasSuggestion' : 'finding';
    thread.collapsibleState = forceOpen
      ? vscode.CommentThreadCollapsibleState.Expanded
      : vscode.CommentThreadCollapsibleState.Collapsed;

    this.bindings.set(finding.id, { finding, repoRoot, thread });
  }

  removeFindingThread(findingId: string): void {
    const existing = this.bindings.get(findingId);
    if (existing) {
      existing.thread.dispose();
      this.bindings.delete(findingId);
    }
  }

  collapseAll(): void {
    for (const binding of this.bindings.values()) {
      binding.thread.collapsibleState = vscode.CommentThreadCollapsibleState.Collapsed;
    }
  }

  expandAll(): void {
    for (const binding of this.bindings.values()) {
      binding.thread.collapsibleState = vscode.CommentThreadCollapsibleState.Expanded;
    }
  }

  async openInEditor(finding: IdeFinding, repoRoot: string): Promise<boolean> {
    const absPath = resolveSafeRepoPath(repoRoot, finding.filePath);
    if (!absPath || !(await isContainedInRoot(repoRoot, absPath))) {
      return false;
    }
    try {
      await fs.access(absPath);
    } catch {
      return false;
    }

    this.upsertFindingThread(finding, repoRoot, true);
    const uri = vscode.Uri.file(absPath);
    const doc = await vscode.workspace.openTextDocument(uri);
    const liveRange = this.bindings.get(finding.id)?.thread.range;
    const startZero = liveRange ? liveRange.start.line : Math.max(0, finding.startLine - 1);
    const endZero = liveRange ? liveRange.end.line : Math.max(startZero, finding.endLine - 1);
    await vscode.window.showTextDocument(doc, {
      selection: new vscode.Range(startZero, 0, endZero, 0),
      preserveFocus: false,
    });
    return true;
  }

  async resolveVerifiedRange(finding: IdeFinding, repoRoot: string): Promise<vscode.Range | null> {
    const absPath = resolveSafeRepoPath(repoRoot, finding.filePath);
    if (!absPath || !(await isContainedInRoot(repoRoot, absPath))) {
      return null;
    }
    try {
      await fs.access(absPath);
    } catch {
      return null;
    }

    const doc = await vscode.workspace.openTextDocument(vscode.Uri.file(absPath));
    const lines = Array.from({ length: doc.lineCount }, (_, idx) => doc.lineAt(idx).text);

    // Check live CommentThread range first (VS Code auto-tracks line shifts in open docs)
    const liveRange = this.bindings.get(finding.id)?.thread.range;
    const hintStart = liveRange ? liveRange.start.line + 1 : finding.startLine;
    const hintEnd = liveRange ? liveRange.end.line + 1 : finding.endLine;

    if (!finding.suggestion?.beforeHash) {
      const startZero = Math.max(0, Math.min(doc.lineCount - 1, hintStart - 1));
      const endZero = Math.max(startZero, Math.min(doc.lineCount - 1, hintEnd - 1));
      return new vscode.Range(startZero, 0, endZero, doc.lineAt(endZero).text.length);
    }

    const matched = findMatchingLineWindow(lines, hintStart, hintEnd, finding.suggestion.beforeHash);
    if (!matched) {
      return null;
    }
    return new vscode.Range(matched.startZero, 0, matched.endZero, doc.lineAt(matched.endZero).text.length);
  }

  async verifyLinesUnchanged(finding: IdeFinding, repoRoot: string): Promise<boolean> {
    const absPath = resolveSafeRepoPath(repoRoot, finding.filePath);
    if (!absPath || !(await isContainedInRoot(repoRoot, absPath))) {
      return false;
    }
    if (finding.suggestion?.beforeHash) {
      return (await this.resolveVerifiedRange(finding, repoRoot)) !== null;
    }
    // Without a content hash or snapshot snippet, we cannot prove the lines are unchanged.
    const expected = finding.afterText?.replace(/\r\n/g, '\n').trim();
    if (!expected) {
      return false;
    }
    try {
      const doc = await vscode.workspace.openTextDocument(vscode.Uri.file(absPath));
      const content = doc.getText().replace(/\r\n/g, '\n');
      return content.includes(expected);
    } catch {
      return false;
    }
  }

  async applySuggestionSafely(finding: IdeFinding, repoRoot: string): Promise<boolean> {
    if (!vscode.workspace.isTrusted) {
      vscode.window.showWarningMessage('Cannot apply code edits in an untrusted workspace.');
      return false;
    }
    if (!finding.suggestion?.replacement) {
      vscode.window.showInformationMessage('No direct replacement snippet available; use Fix with AI instead.');
      return false;
    }

    const range = await this.resolveVerifiedRange(finding, repoRoot);
    if (!range) {
      vscode.window.showWarningMessage(
        'Target lines are missing or changed since ScanDrix reviewed this file. Inspect "Open Reviewed Diff" or use "Fix with AI".',
      );
      return false;
    }

    const absPath = resolveSafeRepoPath(repoRoot, finding.filePath);
    if (!absPath || !(await isContainedInRoot(repoRoot, absPath))) {
      vscode.window.showWarningMessage('Refused to apply suggestion outside the repository root.');
      return false;
    }

    const uri = vscode.Uri.file(absPath);
    const edit = new vscode.WorkspaceEdit();
    edit.replace(uri, range, finding.suggestion.replacement);

    const applied = await vscode.workspace.applyEdit(edit);
    if (applied) {
      this.removeFindingThread(finding.id);
      vscode.window.showInformationMessage('Applied ScanDrix suggestion (single undoable edit).');
    }
    return applied;
  }
}

function buildCommentMarkdown(finding: IdeFinding): string {
  const parts = [finding.bodyMarkdown];
  if (finding.suggestion?.replacement) {
    parts.push('', '```', finding.suggestion.replacement, '```');
  }
  return parts.join('\n');
}
