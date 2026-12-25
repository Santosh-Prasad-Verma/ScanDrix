import type { FindingSeverity } from '../types';

export function mapSeverityToDiagnosticCode(
  severity: FindingSeverity,
  isNitpick: boolean,
): 'error' | 'warning' | 'info' | 'hint' {
  if (isNitpick) {
    return 'hint';
  }
  switch (severity) {
    case 'CRITICAL':
    case 'HIGH':
      return 'error';
    case 'MEDIUM':
      return 'warning';
    case 'LOW':
      return 'info';
    case 'INFO':
    default:
      return 'hint';
  }
}
