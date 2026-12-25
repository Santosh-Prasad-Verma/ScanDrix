import * as vscode from 'vscode';
import { resolveSafeRepoPath } from '../git/safetyFilter';
import type { IdeFinding } from '../types';
import { mapSeverityToDiagnosticCode } from './severityMap';

export class DiagnosticManager implements vscode.Disposable {
  private readonly collection: vscode.DiagnosticCollection;
  private findings: IdeFinding[] = [];
  private repoRoot = '';

  constructor() {
    this.collection = vscode.languages.createDiagnosticCollection('scandrix');
  }

  dispose(): void {
    this.collection.dispose();
  }

  clear(): void {
    this.findings = [];
    this.repoRoot = '';
    this.collection.clear();
  }

  syncFindings(findings: IdeFinding[], repoRoot: string): void {
    this.findings = findings;
    this.repoRoot = repoRoot;
    this.collection.clear();
    if (!repoRoot) {
      return;
    }

    const byUri = new Map<string, { uri: vscode.Uri; items: vscode.Diagnostic[] }>();
    for (const f of findings) {
      if (f.status !== 'open') {
        continue;
      }
      const absPath = resolveSafeRepoPath(repoRoot, f.filePath);
      if (!absPath) {
        continue;
      }
      const uri = vscode.Uri.file(absPath);
      const startZero = Math.max(0, f.startLine - 1);
      const endZero = Math.max(startZero, f.endLine - 1);
      const range = new vscode.Range(startZero, 0, endZero, Number.MAX_SAFE_INTEGER);

      const level = mapSeverityToDiagnosticCode(f.severity, f.isNitpick);
      const diagSeverity =
        level === 'error'
          ? vscode.DiagnosticSeverity.Error
          : level === 'warning'
            ? vscode.DiagnosticSeverity.Warning
            : level === 'info'
              ? vscode.DiagnosticSeverity.Information
              : vscode.DiagnosticSeverity.Hint;

      const label = f.isNitpick ? `NITPICK · ${f.category}` : `${f.severity} · ${f.category}`;
      const diag = new vscode.Diagnostic(range, `[${label}] ${f.title}`, diagSeverity);
      diag.source = 'ScanDrix';
      diag.code = f.category;

      const key = uri.toString();
      const bucket = byUri.get(key) ?? { uri, items: [] };
      bucket.items.push(diag);
      byUri.set(key, bucket);
    }

    for (const { uri, items } of byUri.values()) {
      this.collection.set(uri, items);
    }
  }

  getFindingsAtRange(uri: vscode.Uri, range: vscode.Range): IdeFinding[] {
    if (!this.repoRoot) {
      return [];
    }
    const target = uri.fsPath;
    return this.findings.filter((f) => {
      if (f.status !== 'open') {
        return false;
      }
      const absPath = resolveSafeRepoPath(this.repoRoot, f.filePath);
      if (!absPath || absPath !== target) {
        return false;
      }
      const startZero = Math.max(0, f.startLine - 1);
      const endZero = Math.max(startZero, f.endLine - 1);
      return range.start.line <= endZero && range.end.line >= startZero;
    });
  }
}
