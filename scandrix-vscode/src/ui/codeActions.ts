import * as vscode from 'vscode';
import type { DiagnosticManager } from './diagnostics';

export class ScanDrixCodeActionProvider implements vscode.CodeActionProvider {
  static readonly providedCodeActionKinds = [vscode.CodeActionKind.QuickFix];

  constructor(private readonly diagnostics: DiagnosticManager) {}

  provideCodeActions(
    document: vscode.TextDocument,
    range: vscode.Range,
  ): vscode.CodeAction[] {
    const matches = this.diagnostics.getFindingsAtRange(document.uri, range);
    if (matches.length === 0) {
      return [];
    }

    const actions: vscode.CodeAction[] = [];
    for (const finding of matches) {
      if (finding.suggestion?.replacement && vscode.workspace.isTrusted) {
        const apply = new vscode.CodeAction(
          `ScanDrix: Apply Suggestion (${finding.title})`,
          vscode.CodeActionKind.QuickFix,
        );
        apply.isPreferred = !finding.isNitpick;
        apply.command = {
          command: 'scandrix.applySuggestion',
          title: 'Apply Suggestion',
          arguments: [finding],
        };
        actions.push(apply);
      }

      const fix = new vscode.CodeAction(
        `ScanDrix: Fix with AI (${finding.title})`,
        vscode.CodeActionKind.QuickFix,
      );
      fix.command = {
        command: 'scandrix.fixWithAI',
        title: 'Fix with AI',
        arguments: [finding],
      };
      actions.push(fix);

      const ignore = new vscode.CodeAction(
        `ScanDrix: Ignore Finding (${finding.title})`,
        vscode.CodeActionKind.QuickFix,
      );
      ignore.command = {
        command: 'scandrix.ignoreFinding',
        title: 'Ignore Finding',
        arguments: [finding],
      };
      actions.push(ignore);
    }

    return actions;
  }
}
