// Copyright (c) ScanDrix Authors. All rights reserved.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).

package agentcore

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

var fileKeyMarkerRe = regexp.MustCompile(`"relevantFile"\s*:`)

var allowedSuggestionKeys = map[string]struct{}{
	"relevantFile":       {},
	"language":           {},
	"label":              {},
	"suggestionContent":  {},
	"existingCode":       {},
	"improvedCode":       {},
	"oneSentenceSummary": {},
	"relevantLinesStart": {},
	"relevantLinesEnd":   {},
	"severity":           {},
	"confidence":         {},
	"ruleUuid":           {},
	"tags":               {},
}

var suggestionStringFields = []string{
	"relevantFile",
	"suggestionContent",
	"existingCode",
	"improvedCode",
}

// SuggestionsRepair summarizes deterministic JSON escaping repairs performed when a model
// emits `suggestions` as a raw serialized string with dropped inner escaping.
type SuggestionsRepair struct {
	EscapedChars int
}

// Message returns a compact audit summary of the performed JSON recovery.
func (r *SuggestionsRepair) Message() string {
	return fmt.Sprintf("suggestions arrived as a serialized string instead of an array; repaired %d unescaped character(s)", r.EscapedChars)
}

func hasValidJSONEscapeAt(s string, nextIdx int) bool {
	if nextIdx >= len(s) {
		return false
	}
	switch s[nextIdx] {
	case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
		return true
	case 'u':
		if nextIdx+5 > len(s) {
			return false
		}
		_, err := hex.DecodeString(s[nextIdx+1 : nextIdx+5])
		return err == nil
	default:
		return false
	}
}

func sanitizeStringifiedSuggestions(raw string) (string, int) {
	var out strings.Builder
	out.Grow(len(raw) + 16)

	repairs := 0
	inString := false
	for i := 0; i < len(raw); {
		b := raw[i]
		if !inString {
			if b == '"' {
				inString = true
			}
			out.WriteByte(b)
			i++
			continue
		}

		switch {
		case b == '\\':
			if hasValidJSONEscapeAt(raw, i+1) {
				out.WriteByte('\\')
				out.WriteByte(raw[i+1])
				i += 2
			} else {
				out.WriteString(`\\`)
				repairs++
				i++
			}
		case b == '"':
			if isClosingStringQuote(raw, i+1) {
				inString = false
				out.WriteByte('"')
			} else {
				out.WriteString(`\"`)
				repairs++
			}
			i++
		case b < 0x20:
			out.WriteString(encodeControlByte(b))
			repairs++
			i++
		default:
			out.WriteByte(b)
			i++
		}
	}
	return out.String(), repairs
}

func isClosingStringQuote(s string, from int) bool {
	for i := from; i < len(s); i++ {
		switch s[i] {
		case ' ', '\t', '\r', '\n':
			continue
		case ',', '}', ']', ':':
			return true
		default:
			return false
		}
	}
	return true
}

func encodeControlByte(b byte) string {
	switch b {
	case '\n':
		return `\n`
	case '\r':
		return `\r`
	case '\t':
		return `\t`
	case '\b':
		return `\b`
	case '\f':
		return `\f`
	default:
		return fmt.Sprintf(`\u%04x`, b)
	}
}

func isValidSuggestionShape(entries []map[string]any) bool {
	if len(entries) == 0 {
		return false
	}
	for _, entry := range entries {
		if entry == nil {
			return false
		}
		content, _ := entry["suggestionContent"].(string)
		file, _ := entry["relevantFile"].(string)
		if strings.TrimSpace(content) == "" || strings.TrimSpace(file) == "" {
			return false
		}
		for k := range entry {
			if _, ok := allowedSuggestionKeys[k]; !ok {
				return false
			}
		}
	}
	return true
}

func verifyRepairedSuggestions(entries []map[string]any, original string) bool {
	if !isValidSuggestionShape(entries) {
		return false
	}
	for _, entry := range entries {
		for _, field := range suggestionStringFields {
			if val, ok := entry[field].(string); ok && strings.Count(val, `"`)%2 != 0 {
				return false
			}
		}
	}
	expectedMin := len(fileKeyMarkerRe.FindAllStringIndex(original, -1))
	return len(entries) >= expectedMin
}

// parseRepairedSuggestions parses a serialized stringified `suggestions` payload into
// validated FinderSuggestion slices, repairing inner unescaped quotes/control bytes safely.
func parseRepairedSuggestions(raw string) ([]FinderSuggestion, *SuggestionsRepair) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}

	var directMap []map[string]any
	if json.Unmarshal([]byte(trimmed), &directMap) == nil {
		if !isValidSuggestionShape(directMap) {
			return nil, nil
		}
		var out []FinderSuggestion
		if json.Unmarshal([]byte(trimmed), &out) == nil && len(out) > 0 {
			return out, &SuggestionsRepair{EscapedChars: 0}
		}
		return nil, nil
	}

	sanitized, edits := sanitizeStringifiedSuggestions(trimmed)
	if edits == 0 {
		return nil, nil
	}

	var repairedMap []map[string]any
	if json.Unmarshal([]byte(sanitized), &repairedMap) != nil || !verifyRepairedSuggestions(repairedMap, trimmed) {
		return nil, nil
	}

	var parsed []FinderSuggestion
	if json.Unmarshal([]byte(sanitized), &parsed) != nil || len(parsed) == 0 {
		return nil, nil
	}
	return parsed, &SuggestionsRepair{EscapedChars: edits}
}
