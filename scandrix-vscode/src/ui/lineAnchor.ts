import * as crypto from 'node:crypto';

export const LINE_DRIFT_WINDOW = 20;

export function hashLineRange(lines: string[], startZero: number, endZero: number): string {
  const slice = lines.slice(startZero, endZero + 1).join('\n').replace(/\r\n/g, '\n');
  return crypto.createHash('sha256').update(slice).digest('hex');
}

export function findMatchingLineWindow(
  lines: string[],
  expectedStartLine: number,
  expectedEndLine: number,
  expectedHash: string,
): { startZero: number; endZero: number } | null {
  if (lines.length === 0) {
    return null;
  }
  const baseStart = Math.max(0, Math.min(lines.length - 1, expectedStartLine - 1));
  const span = Math.max(0, expectedEndLine - expectedStartLine);

  const hashSpan = (startIdx: number): string =>
    hashLineRange(lines, startIdx, Math.min(lines.length - 1, startIdx + span));

  if (hashSpan(baseStart) === expectedHash) {
    return { startZero: baseStart, endZero: Math.min(lines.length - 1, baseStart + span) };
  }

  for (let delta = 1; delta <= LINE_DRIFT_WINDOW; delta++) {
    for (const candidateStart of [baseStart + delta, baseStart - delta]) {
      if (candidateStart >= 0 && candidateStart + span < lines.length) {
        if (hashSpan(candidateStart) === expectedHash) {
          return { startZero: candidateStart, endZero: candidateStart + span };
        }
      }
    }
  }
  return null;
}
