// ScanDrix AI - Enterprise Multi-Agent Code Review Platform
// Copyright (c) 2026 ScanDrix Authors. All rights reserved.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).
// Domain: scandrix.dev

package ci

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"strconv"
)

// JSONReport represents standardized structured JSON export of review findings.
type JSONReport struct {
	Summary struct {
		TotalFindings int `json:"total_findings"`
		CriticalCount int `json:"critical_count"`
		ErrorCount    int `json:"error_count"`
		WarningCount  int `json:"warning_count"`
		InfoCount     int `json:"info_count"`
	} `json:"summary"`
	Findings []CIFinding `json:"findings"`
}

// FormatJSON produces a structured JSON export of CI findings.
func FormatJSON(findings []CIFinding) ([]byte, error) {
	report := JSONReport{
		Findings: findings,
	}
	report.Summary.TotalFindings = len(findings)
	for _, f := range findings {
		switch f.Severity {
		case FailCritical:
			report.Summary.CriticalCount++
		case FailError:
			report.Summary.ErrorCount++
		case FailWarning:
			report.Summary.WarningCount++
		case FailInfo:
			report.Summary.InfoCount++
		}
	}
	return json.MarshalIndent(report, "", "  ")
}

// FormatCSV exports CI findings into a standard comma-separated values document for enterprise compliance audits.
func FormatCSV(findings []CIFinding) ([]byte, error) {
	var buf bytes.Buffer
	writer := csv.NewWriter(&buf)

	// Write header row
	headers := []string{"ID", "Rule ID", "Severity", "Category", "File Path", "Line", "Message"}
	if err := writer.Write(headers); err != nil {
		return nil, err
	}

	for _, f := range findings {
		row := []string{
			f.ID,
			f.RuleID,
			string(f.Severity),
			f.Category,
			f.FilePath,
			strconv.Itoa(f.StartLine),
			f.Message,
		}
		if err := writer.Write(row); err != nil {
			return nil, err
		}
	}

	writer.Flush()
	if err := writer.Error(); err != nil {
		return nil, err
	}

	return buf.Bytes(), nil
}
