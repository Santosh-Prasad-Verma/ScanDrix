// Copyright (c) ScanDrix Authors. All rights reserved.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).

package runner

// extractTopLevelJSON locates the leading balanced JSON object or array prefix inside raw
// model output so trailing control tokens after tool arguments do not fail unmarshaling.
func extractTopLevelJSON(raw string) (string, bool) {
	openPos := -1
	depth := 0
	inQuotes := false
	escaped := false

	for idx := 0; idx < len(raw); idx++ {
		ch := raw[idx]
		if openPos < 0 {
			if ch == '{' || ch == '[' {
				openPos = idx
				depth = 1
			}
			continue
		}
		if inQuotes {
			if escaped {
				escaped = false
			} else if ch == '\\' {
				escaped = true
			} else if ch == '"' {
				inQuotes = false
			}
			continue
		}
		switch ch {
		case '"':
			inQuotes = true
		case '{', '[':
			depth++
		case '}', ']':
			depth--
			if depth == 0 {
				return raw[openPos : idx+1], true
			}
		}
	}
	return "", false
}
