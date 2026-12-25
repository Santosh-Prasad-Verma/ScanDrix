import * as path from 'node:path';
import * as vscode from 'vscode';
import { resolveSafeRepoPath } from '../git/safetyFilter';
import type { IdeFinding, PersistedReviewSession } from '../types';

export type FindingTreeNode =
  | { kind: 'file'; filePath: string; findings: IdeFinding[] }
  | { kind: 'finding'; finding: IdeFinding; repoRoot: string };

export class FindingsTreeProvider implements vscode.TreeDataProvider<FindingTreeNode> {
  private readonly onDidChangeEmitter = new vscode.EventEmitter<FindingTreeNode | undefined>();
  readonly onDidChangeTreeData = this.onDidChangeEmitter.event;

  private findings: IdeFinding[] = [];
  private repoRoot = '';

  constructor(private readonly nitpicksOnly: boolean) {}

  setFindings(findings: IdeFinding[], repoRoot: string): void {
    this.findings = findings.filter((f) => f.isNitpick === this.nitpicksOnly);
    this.repoRoot = repoRoot;
    this.onDidChangeEmitter.fire(undefined);
  }

  getFindings(): IdeFinding[] {
    return this.findings;
  }

  getOpenFindings(): IdeFinding[] {
    return this.findings.filter((f) => f.status === 'open');
  }

  getTreeItem(element: FindingTreeNode): vscode.TreeItem {
    if (element.kind === 'file') {
      const openCount = element.findings.filter((f) => f.status === 'open').length;
      const item = new vscode.TreeItem(
        path.basename(element.filePath),
        vscode.TreeItemCollapsibleState.Expanded,
      );
      item.description = `${path.dirname(element.filePath) === '.' ? '' : path.dirname(element.filePath) + ' · '}${openCount}/${element.findings.length}`;
      item.iconPath = vscode.ThemeIcon.File;
      const safeAbs = this.repoRoot ? resolveSafeRepoPath(this.repoRoot, element.filePath) : null;
      item.resourceUri = safeAbs ? vscode.Uri.file(safeAbs) : undefined;
      item.contextValue = 'findingFile';
      return item;
    }

    const f = element.finding;
    const labelText = `${f.title}`;
    const item = new vscode.TreeItem(labelText, vscode.TreeItemCollapsibleState.None);
    item.description = `L${f.startLine} · ${f.severity} · ${f.category}${f.status === 'ignored' ? ' (ignored)' : f.status === 'applied' ? ' (applied)' : ''}`;
    item.tooltip = new vscode.MarkdownString(`**${f.severity}** (${f.category})\n\n${f.bodyMarkdown}`);
    item.contextValue = f.status === 'ignored' ? 'findingIgnored' : 'findingOpen';
    item.iconPath = severityIcon(f);
    item.command = {
      command: 'scandrix.openInEditor',
      title: 'Open in Editor',
      arguments: [element],
    };
    return item;
  }

  getChildren(element?: FindingTreeNode): FindingTreeNode[] {
    if (!element) {
      const byFile = new Map<string, IdeFinding[]>();
      for (const f of this.findings) {
        const list = byFile.get(f.filePath) ?? [];
        list.push(f);
        byFile.set(f.filePath, list);
      }
      return Array.from(byFile.entries()).map(([filePath, list]) => ({
        kind: 'file',
        filePath,
        findings: list,
      }));
    }

    if (element.kind === 'file') {
      return element.findings.map((finding) => ({
        kind: 'finding',
        finding,
        repoRoot: this.repoRoot,
      }));
    }
    return [];
  }
}

export class HistoryTreeProvider implements vscode.TreeDataProvider<PersistedReviewSession> {
  private readonly onDidChangeEmitter = new vscode.EventEmitter<PersistedReviewSession | undefined>();
  readonly onDidChangeTreeData = this.onDidChangeEmitter.event;

  private sessions: PersistedReviewSession[] = [];

  setSessions(sessions: PersistedReviewSession[]): void {
    this.sessions = sessions;
    this.onDidChangeEmitter.fire(undefined);
  }

  getTreeItem(session: PersistedReviewSession): vscode.TreeItem {
    const timeLabel = new Date(session.createdAt).toLocaleTimeString([], {
      hour: '2-digit',
      minute: '2-digit',
    });
    const item = new vscode.TreeItem(
      `${session.branch || 'HEAD'} · ${session.scope}`,
      vscode.TreeItemCollapsibleState.None,
    );
    item.description = `${timeLabel} · ${session.findingsCount} issues, ${session.nitpicksCount} nitpicks (${session.status})`;
    item.iconPath = new vscode.ThemeIcon(
      session.status === 'COMPLETED'
        ? 'check'
        : session.status === 'CANCELLED'
          ? 'circle-slash'
          : 'warning',
    );
    item.contextValue =
      session.status === 'FAILED' || session.status === 'PARTIAL'
        ? 'historySessionRetryable'
        : session.status === 'PROCESSING'
          ? 'historySessionProcessing'
          : 'historySession';
    item.command = {
      command: 'scandrix.loadHistoryReview',
      title: 'Load Review',
      arguments: [session],
    };
    return item;
  }

  getChildren(element?: PersistedReviewSession): PersistedReviewSession[] {
    if (element) {
      return [];
    }
    return this.sessions;
  }
}

function severityIcon(f: IdeFinding): vscode.ThemeIcon {
  if (f.status === 'ignored') {
    return new vscode.ThemeIcon('eye-closed', new vscode.ThemeColor('disabledForeground'));
  }
  if (f.status === 'applied') {
    return new vscode.ThemeIcon('pass', new vscode.ThemeColor('testing.iconPassed'));
  }
  switch (f.severity) {
    case 'CRITICAL':
    case 'HIGH':
      return new vscode.ThemeIcon('error', new vscode.ThemeColor('errorForeground'));
    case 'MEDIUM':
      return new vscode.ThemeIcon('warning', new vscode.ThemeColor('editorWarning.foreground'));
    default:
      return new vscode.ThemeIcon('info', new vscode.ThemeColor('editorInfo.foreground'));
  }
}
