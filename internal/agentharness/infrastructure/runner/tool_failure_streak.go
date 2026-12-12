// Copyright (c) ScanDrix Authors. All rights reserved.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).

package runner

import "fmt"

// toolFailureStreak tracks consecutive failed executions per tool within a
// single agent run so repeated identical failures escalate cleanly rather than
// burning all remaining step budget.
type toolFailureStreak struct {
	counts map[string]int
}

func newToolFailureStreak() *toolFailureStreak {
	return &toolFailureStreak{counts: make(map[string]int)}
}

func (s *toolFailureStreak) record(toolName string) int {
	if s == nil {
		return 1
	}
	s.counts[toolName]++
	return s.counts[toolName]
}

func (s *toolFailureStreak) reset(toolName string) {
	if s == nil {
		return
	}
	delete(s.counts, toolName)
}

// formatEscalation turns a failed tool output into an escalated message based
// on consecutive failures. Failures 1 and 2 remain errors (with explicit repeat
// warning on failure 2); failure 3+ on non-result tools returns an accepted
// skip message so the model moves on instead of looping forever.
func (s *toolFailureStreak) formatEscalation(toolName, errMsg string, isResultTool bool) (output string, isError bool, streak int) {
	streak = s.record(toolName)
	switch streak {
	case 1:
		return errMsg, true, streak
	case 2:
		return fmt.Sprintf(
			"%s\nThis is the second consecutive failure calling %s. Fix your arguments or move on to another step.",
			errMsg, toolName,
		), true, streak
	default:
		if isResultTool {
			return fmt.Sprintf(
				"%s\n%s has failed %d consecutive times. Submit valid structured JSON matching the schema or conclude with text.",
				errMsg, toolName, streak,
			), true, streak
		}
		return fmt.Sprintf(
			"%s has failed repeatedly (%d times) and has been skipped for this run; do not retry it again. Move on to your next step.",
			toolName, streak,
		), false, streak
	}
}
