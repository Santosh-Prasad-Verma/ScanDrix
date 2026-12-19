import * as vscode from 'vscode';

export type AuthCallbackListener = (params: { code: string; state: string }) => void;

export class ScanDrixUriHandler implements vscode.UriHandler {
  private listeners = new Set<AuthCallbackListener>();

  onAuthCallback(listener: AuthCallbackListener): vscode.Disposable {
    this.listeners.add(listener);
    return new vscode.Disposable(() => {
      this.listeners.delete(listener);
    });
  }

  handleUri(uri: vscode.Uri): void {
    if (uri.path !== '/auth') {
      return;
    }
    const query = new URLSearchParams(uri.query);
    const code = query.get('code')?.trim() ?? '';
    const state = query.get('state')?.trim() ?? '';
    if (!code || !state) {
      return;
    }
    for (const listener of this.listeners) {
      listener({ code, state });
    }
  }
}
