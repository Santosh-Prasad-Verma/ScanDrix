// Copyright (c) ScanDrix Authors. All rights reserved.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).

package diff

import "strings"

// simpleGitEscapes maps Git C-quoted single-letter escapes to their raw byte values.
// Non-zero entries decode directly without branching.
var simpleGitEscapes = [256]byte{
	'a':  '\a',
	'b':  '\b',
	'f':  '\f',
	'n':  '\n',
	'r':  '\r',
	't':  '\t',
	'v':  '\v',
	'"':  '"',
	'\\': '\\',
}

// decodeGitCPath parses a single C-style double-quoted path token produced by Git
// for paths containing control bytes, quotes, backslashes, or escaped octal UTF-8 sequences.
func decodeGitCPath(raw string) (decoded, trailing string, ok bool) {
	if len(raw) == 0 || raw[0] != '"' {
		return "", raw, false
	}
	var out strings.Builder
	out.Grow(len(raw))

	for idx := 1; idx < len(raw); idx++ {
		ch := raw[idx]
		if ch == '"' {
			return out.String(), raw[idx+1:], true
		}
		if ch != '\\' {
			out.WriteByte(ch)
			continue
		}
		idx++
		if idx >= len(raw) {
			return "", raw, false
		}
		esc := raw[idx]
		if mapped := simpleGitEscapes[esc]; mapped != 0 {
			out.WriteByte(mapped)
			continue
		}
		if esc >= '0' && esc <= '7' {
			if idx+2 >= len(raw) {
				return "", raw, false
			}
			val := 0
			for k := 0; k < 3; k++ {
				d := raw[idx+k]
				if d < '0' || d > '7' {
					return "", raw, false
				}
				val = (val << 3) | int(d-'0')
			}
			if val > 0xff {
				return "", raw, false
			}
			idx += 2
			out.WriteByte(byte(val))
			continue
		}
		return "", raw, false
	}
	return "", raw, false
}

// splitHeaderTokens separates a "diff --git " operand suffix into left and right path tokens
// when either operand uses Git C-quoting.
func splitHeaderTokens(operandSuffix string) (left, right string, ok bool) {
	if strings.HasPrefix(operandSuffix, `"`) {
		first, rem, parsed := decodeGitCPath(operandSuffix)
		if !parsed || !strings.HasPrefix(rem, " ") {
			return "", "", false
		}
		rem = rem[1:]
		if strings.HasPrefix(rem, `"`) {
			second, tail, parsedRight := decodeGitCPath(rem)
			if !parsedRight || tail != "" {
				return "", "", false
			}
			return first, second, true
		}
		return first, rem, true
	}

	firstQuote := strings.IndexByte(operandSuffix, '"')
	if firstQuote <= 0 || operandSuffix[firstQuote-1] != ' ' {
		return "", "", false
	}
	second, tail, parsedRight := decodeGitCPath(operandSuffix[firstQuote:])
	if !parsedRight || tail != "" {
		return "", "", false
	}
	return operandSuffix[:firstQuote-1], second, true
}

func splitIdenticalUnquotedPaths(operandSuffix string) (oldPath, newPath string, ok bool) {
	const sep = " b/"
	for i := 0; i+len(sep) <= len(operandSuffix); i++ {
		if operandSuffix[i:i+len(sep)] != sep {
			continue
		}
		if !strings.HasPrefix(operandSuffix[:i], "a/") {
			continue
		}
		left := operandSuffix[2:i]
		right := operandSuffix[i+len(sep):]
		if left == right {
			return left, right, true
		}
	}
	return "", "", false
}

// parseDiffHeaderLine parses unquoted, space-containing, and C-quoted "diff --git a/... b/..." headers.
func parseDiffHeaderLine(line string) (oldPath, newPath string, ok bool) {
	suffix, hasPrefix := strings.CutPrefix(line, "diff --git ")
	if !hasPrefix {
		return "", "", false
	}
	if strings.HasPrefix(suffix, `"`) || strings.Contains(suffix, ` "`) {
		left, right, parsed := splitHeaderTokens(suffix)
		if !parsed {
			return "", "", false
		}
		strippedOld, okOld := strings.CutPrefix(left, "a/")
		strippedNew, okNew := strings.CutPrefix(right, "b/")
		if !okOld || !okNew {
			return "", "", false
		}
		return strippedOld, strippedNew, true
	}
	if left, right, same := splitIdenticalUnquotedPaths(suffix); same {
		return left, right, true
	}
	if m := diffHeaderRegex.FindStringSubmatch(line); len(m) == 3 {
		return m[1], m[2], true
	}
	return "", "", false
}

// unquoteRenamePath decodes Git rename/copy path operands if C-quoted.
func unquoteRenamePath(raw string) string {
	if !strings.HasPrefix(raw, `"`) {
		return raw
	}
	decoded, tail, ok := decodeGitCPath(raw)
	if !ok || tail != "" {
		return raw
	}
	return decoded
}
