import * as fs from 'node:fs/promises';
import * as vscode from 'vscode';
import { getExtensionSettings } from '../config/settings';
import type { AgentType, IdeFinding } from '../types';
import {
  buildSafeTerminalInvocation,
  resolveCliBinary,
  type TerminalCliAgent,
  writeSecurePromptTempFile,
} from './safeTerminal';

const activeTerminalTempFiles = new Map<vscode.Terminal, string>();
let terminalCleanupRegistered = false;

function trackTerminalTempFile(terminal: vscode.Terminal, tempPath: string): void {
  activeTerminalTempFiles.set(terminal, tempPath);
  if (!terminalCleanupRegistered) {
    terminalCleanupRegistered = true;
    vscode.window.onDidCloseTerminal((closed) => {
      const file = activeTerminalTempFiles.get(closed);
      if (file) {
        activeTerminalTempFiles.delete(closed);
        void fs.rm(file, { force: true }).catch(() => undefined);
      }
    });
  }
}

const EXTENSION_AGENT_MAP: Record<string, { extId: string; command: string; label: string }> = {
  cline: { extId: 'saoudrizwan.claude-dev', command: 'cline.openInNewTab', label: 'Cline' },
  roo: { extId: 'rooveterinaryinc.roo-cline', command: 'roo-cline.openInNewTab', label: 'Roo Code' },
  'kilo-code': { extId: 'kilocode.Kilo-Code', command: 'kilo-code.openInNewTab', label: 'Kilo Code' },
  'augment-code': { extId: 'augment.vscode-augment', command: 'vscode-augment.openChat', label: 'Augment Code' },
};

export function formatSingleFindingPrompt(finding: IdeFinding): string {
  if (finding.fixPrompt.trim()) {
    return finding.fixPrompt;
  }
  return [
    `Fix the following ScanDrix review finding in \`${finding.filePath}\` (lines ${finding.startLine}-${finding.endLine}):`,
    '',
    `Severity: ${finding.severity} | Category: ${finding.category}`,
    `Title: ${finding.title}`,
    '',
    finding.bodyMarkdown,
  ].join('\n');
}

export function formatBulkFindingsPrompt(findings: IdeFinding[]): string {
  const header = `Please fix the following ${findings.length} ScanDrix code review finding(s) cleanly while preserving existing behavior and tests:\n`;
  const items = findings.map((f, idx) => {
    const tag = f.isNitpick ? 'NITPICK' : f.severity;
    return [
      `## ${idx + 1}. [${tag}] ${f.filePath}:${f.startLine}-${f.endLine} — ${f.title}`,
      f.bodyMarkdown,
    ].join('\n');
  });
  return `${header}\n${items.join('\n\n---\n\n')}`;
}

export async function handoffFindingsToAgent(findings: IdeFinding[]): Promise<void> {
  if (findings.length === 0) {
    vscode.window.showInformationMessage('No open findings selected to fix.');
    return;
  }

  const prompt =
    findings.length === 1 && findings[0]
      ? formatSingleFindingPrompt(findings[0])
      : formatBulkFindingsPrompt(findings);

  const settings = getExtensionSettings();

  if (!settings.isTrusted) {
    await vscode.env.clipboard.writeText(prompt);
    vscode.window.showWarningMessage(
      'Workspace is in Restricted Mode. Fix prompt copied to clipboard instead of invoking a coding agent.',
    );
    return;
  }

  await dispatchToAgent(prompt, settings.agentType, settings.autoStartTask);
}

async function dispatchToAgent(prompt: string, agentType: AgentType, autoStart: boolean): Promise<void> {
  if (agentType === 'clipboard') {
    await vscode.env.clipboard.writeText(prompt);
    vscode.window.showInformationMessage('ScanDrix fix prompt copied to clipboard.');
    return;
  }

  if (agentType === 'native') {
    const opened = await tryOpenNativeChat(prompt, autoStart);
    if (!opened) {
      await vscode.env.clipboard.writeText(prompt);
      vscode.window.showInformationMessage(
        'Native editor chat unavailable — fix prompt copied to clipboard.',
      );
    }
    return;
  }

  if (agentType in EXTENSION_AGENT_MAP) {
    const meta = EXTENSION_AGENT_MAP[agentType];
    if (meta) {
      const ext = vscode.extensions.getExtension(meta.extId);
      if (!ext) {
        await vscode.env.clipboard.writeText(prompt);
        const action = await vscode.window.showInformationMessage(
          `${meta.label} extension is not installed. Prompt copied to clipboard.`,
          'View in Marketplace',
        );
        if (action === 'View in Marketplace') {
          await vscode.commands.executeCommand('extension.open', meta.extId);
        }
        return;
      }
      try {
        if (!ext.isActive) {
          await ext.activate();
        }
        await vscode.env.clipboard.writeText(prompt);
        await vscode.commands.executeCommand(meta.command, prompt);
        return;
      } catch {
        await vscode.env.clipboard.writeText(prompt);
        vscode.window.showInformationMessage(`${meta.label} opened; fix prompt copied to clipboard.`);
        return;
      }
    }
  }

  // Terminal CLIs (claude-code / codex-cli / opencode)
  if (agentType === 'claude-code' || agentType === 'codex-cli' || agentType === 'opencode') {
    // Check if Claude Code VS Code extension is preferred & installed
    if (agentType === 'claude-code') {
      const claudeExt = vscode.extensions.getExtension('anthropic.claude-code');
      if (claudeExt) {
        try {
          if (!claudeExt.isActive) await claudeExt.activate();
          await vscode.env.clipboard.writeText(prompt);
          await vscode.commands.executeCommand('claude-vscode.editor.open');
          vscode.window.showInformationMessage('Claude Code opened — fix prompt copied to clipboard.');
          return;
        } catch {
          // Fall through to terminal CLI
        }
      }
    }

    const cliAgent: TerminalCliAgent = agentType;
    const cliBin = resolveCliBinary(cliAgent);
    const tempPath = await writeSecurePromptTempFile(prompt);
    const cmd = buildSafeTerminalInvocation(
      cliBin,
      tempPath,
      process.platform,
      Buffer.byteLength(prompt, 'utf8'),
    );

    const terminalOptions: vscode.TerminalOptions = {
      name: `ScanDrix Fix (${cliBin})`,
    };
    if (process.platform === 'win32') {
      terminalOptions.shellPath = 'powershell.exe';
      terminalOptions.shellArgs = ['-NoLogo', '-NoProfile'];
    }
    const term = vscode.window.createTerminal(terminalOptions);
    trackTerminalTempFile(term, tempPath);
    term.show(true);
    let shouldAutoExecute = false;
    if (autoStart) {
      const choice = await vscode.window.showWarningMessage(
        `Run ScanDrix fix prompt in ${cliBin}? Review the prompt before executing untrusted AI output.`,
        { modal: true },
        'Run Command',
      );
      shouldAutoExecute = choice === 'Run Command';
    }
    term.sendText(cmd, shouldAutoExecute);
    return;
  }

  await vscode.env.clipboard.writeText(prompt);
  vscode.window.showInformationMessage('Fix prompt copied to clipboard.');
}

async function tryOpenNativeChat(prompt: string, autoStart: boolean): Promise<boolean> {
  const candidates: Array<{ cmd: string; args: unknown[] }> = [
    {
      cmd: 'workbench.action.chat.open',
      args: [{ query: prompt, isPartialQuery: !autoStart }],
    },
  ];
  // Only invoke Cursor composer shortcut when autoStart is explicitly enabled,
  // since composer.startComposerPrompt submits immediately rather than prefilling.
  if (autoStart) {
    candidates.push({
      cmd: 'composer.startComposerPrompt',
      args: [prompt],
    });
  }

  for (const { cmd, args } of candidates) {
    try {
      await vscode.commands.executeCommand(cmd, ...args);
      return true;
    } catch {
      // Try next candidate
    }
  }
  return false;
}
