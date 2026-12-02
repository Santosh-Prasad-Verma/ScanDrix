// Copyright (c) ScanDrix Authors. All rights reserved.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).

package formatters

import (
	"encoding/csv"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/scandrix/backend/internal/cli/types"
)

// sanitizeCSVCell neutralizes CWE-1236 spreadsheet formula injection while preserving literal values.
func sanitizeCSVCell(val string) string {
	cleaned := strings.NewReplacer("\r\n", " ", "\r", " ", "\n", " ").Replace(val)
	if cleaned == "" {
		return ""
	}
	trimmedLeft := strings.TrimLeft(cleaned, " \t")
	if trimmedLeft != "" {
		switch trimmedLeft[0] {
		case '=', '+', '-', '@':
			return "'" + cleaned
		}
	}
	switch cleaned[0] {
	case '\t', '\r', '\n', '=', '+', '-', '@':
		return "'" + cleaned
	}
	return cleaned
}

// FormatCSV serializes review issues into standard comma-separated values (CSV).
func FormatCSV(w io.Writer, result *types.ReviewResult) error {
	if result == nil {
		result = &types.ReviewResult{}
	}

	writer := csv.NewWriter(w)
	defer writer.Flush()

	header := []string{
		"ID",
		"Severity",
		"Category",
		"File",
		"Line",
		"EndLine",
		"Message",
		"Recommendation",
		"Suggestion",
		"Fixable",
	}
	if err := writer.Write(header); err != nil {
		return err
	}

	for _, issue := range result.Issues {
		record := []string{
			sanitizeCSVCell(issue.ID),
			sanitizeCSVCell(string(issue.Severity)),
			sanitizeCSVCell(issue.Category),
			sanitizeCSVCell(issue.File),
			strconv.Itoa(issue.Line),
			strconv.Itoa(issue.EndLine),
			sanitizeCSVCell(issue.Message),
			sanitizeCSVCell(issue.Recommendation),
			sanitizeCSVCell(issue.Suggestion),
			fmt.Sprintf("%t", issue.Fixable),
		}
		if err := writer.Write(record); err != nil {
			return err
		}
	}

	return nil
}
