import * as path from 'node:path';
import * as vscode from 'vscode';
import type { IdeFinding } from '../types';

export const REVIEWED_DIFF_SCHEME = 'scandrix-diff';

export class ReviewedDiffProvider implements vscode.TextDocumentContentProvider {
  private readonly snapshots = new Map<string, string>();
  private readonly onDidChangeEmitter = new vscode.EventEmitter<vscode.Uri>();

  readonly onDidChange = this.onDidChangeEmitter.event;

  registerSnapshot(finding: IdeFinding): { beforeUri: vscode.Uri; afterUri: vscode.Uri } {
    const safeFile = path.posix
      .normalize(String(finding.filePath ?? '').replace(/\\/g, '/'))
      .replace(/^(\.\.\/)+/, '')
      .replace(/^\/+/, '') || 'file';
    const beforeKey = `/before/${finding.reviewId}/${finding.id}/${safeFile}`;
    const afterKey = `/after/${finding.reviewId}/${finding.id}/${safeFile}`;

    this.snapshots.set(beforeKey, finding.beforeText ?? '');
    this.snapshots.set(afterKey, finding.afterText ?? '');

    const beforeUri = vscode.Uri.from({ scheme: REVIEWED_DIFF_SCHEME, path: beforeKey });
    const afterUri = vscode.Uri.from({ scheme: REVIEWED_DIFF_SCHEME, path: afterKey });

    this.onDidChangeEmitter.fire(beforeUri);
    this.onDidChangeEmitter.fire(afterUri);
    return { beforeUri, afterUri };
  }

  provideTextDocumentContent(uri: vscode.Uri): string {
    return this.snapshots.get(uri.path) ?? '';
  }

  async openReviewedDiff(finding: IdeFinding): Promise<void> {
    if (finding.beforeText === undefined && finding.afterText === undefined) {
      vscode.window.showInformationMessage(
        'Exact snapshot diff is unavailable for this finding; opening the file in editor.',
      );
      return;
    }
    const { beforeUri, afterUri } = this.registerSnapshot(finding);
    const title = `${path.basename(finding.filePath)} (ScanDrix Reviewed Diff)`;
    await vscode.commands.executeCommand('vscode.diff', beforeUri, afterUri, title, {
      preview: true,
    });
  }
}
