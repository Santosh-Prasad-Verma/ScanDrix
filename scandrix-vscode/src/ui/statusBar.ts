import * as vscode from 'vscode';
import type { ReviewPanelState } from '../types';

export class ScanDrixStatusBar implements vscode.Disposable {
  private readonly item: vscode.StatusBarItem;

  constructor() {
    this.item = vscode.window.createStatusBarItem(vscode.StatusBarAlignment.Left, 100);
    this.item.command = 'scandrix.focusView';
    this.item.show();
  }

  dispose(): void {
    this.item.dispose();
  }

  update(state: Pick<ReviewPanelState, 'signedIn' | 'reviewRunning' | 'progressMessage' | 'progressPercent' | 'findingsCount' | 'nitpicksCount' | 'activeSessionStatus'>): void {
    if (!state.signedIn) {
      this.item.text = '$(shield) ScanDrix: Sign In';
      this.item.tooltip = 'Click to open ScanDrix and sign in';
      this.item.backgroundColor = undefined;
      return;
    }

    if (state.reviewRunning) {
      const pct = Math.max(0, Math.min(100, Math.round(state.progressPercent)));
      this.item.text = `$(sync~spin) ScanDrix ${pct}%`;
      this.item.tooltip = state.progressMessage || 'ScanDrix review in progress...';
      this.item.backgroundColor = undefined;
      return;
    }

    if (state.activeSessionStatus === 'FAILED') {
      this.item.text = '$(warning) ScanDrix: Failed';
      this.item.tooltip = 'Last ScanDrix review failed — click to open and retry';
      this.item.backgroundColor = new vscode.ThemeColor('statusBarItem.errorBackground');
      return;
    }

    if (state.findingsCount > 0) {
      this.item.text = `$(shield) ScanDrix: ${state.findingsCount} issue${state.findingsCount === 1 ? '' : 's'}`;
      this.item.tooltip = `${state.findingsCount} open issue(s), ${state.nitpicksCount} open nitpick(s) — click to view`;
      this.item.backgroundColor = new vscode.ThemeColor('statusBarItem.warningBackground');
      return;
    }

    if (state.nitpicksCount > 0) {
      this.item.text = `$(info) ScanDrix: ${state.nitpicksCount} nitpick${state.nitpicksCount === 1 ? '' : 's'}`;
      this.item.tooltip = `${state.nitpicksCount} open nitpick(s) — click to view`;
      this.item.backgroundColor = undefined;
      return;
    }

    this.item.text = '$(check) ScanDrix';
    this.item.tooltip = 'ScanDrix AI Code Review — click to open';
    this.item.backgroundColor = undefined;
  }
}
