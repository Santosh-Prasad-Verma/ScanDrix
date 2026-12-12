package artifacts

import "math"

// ScoreInput carries measured PR review signals for computing derived scores honestly.
type ScoreInput struct {
	ChangedFilesCount   int
	TotalLinesChanged   int
	BlastRadiusScore    *float64
	CriticalCount       int
	HighCount           int
	MediumCount         int
	ReviewCompleted     bool
	SandboxTestsFailed  *bool
	DocumentedSymbols   int
	TotalPublicSymbols  int
}

// ComputeHonestScores calculates derived PR effort, merge-risk, and docstring coverage scores
// strictly from observed telemetry. Missing inputs yield nil + explicit unavailable reason.
func ComputeHonestScores(in ScoreInput) PRReviewScores {
	var out PRReviewScores

	if in.ChangedFilesCount <= 0 {
		out.Unavailable = append(out.Unavailable,
			"effort_score:insufficient_data",
			"merge_risk_score:insufficient_data",
		)
	} else {
		// 1..5 scale grounded in changed file count, diff churn, and measured blast radius.
		raw := 1.0 + math.Log2(float64(in.TotalLinesChanged+1))*0.45 + float64(in.ChangedFilesCount)*0.15
		if in.BlastRadiusScore != nil {
			raw += (*in.BlastRadiusScore) * 1.5
		}
		effort := int(math.Round(raw))
		if effort < 1 {
			effort = 1
		}
		if effort > 5 {
			effort = 5
		}
		out.EffortScore = &effort

		if !in.ReviewCompleted {
			out.Unavailable = append(out.Unavailable, "merge_risk_score:insufficient_data")
		} else {
			risk := in.CriticalCount*35 + in.HighCount*15 + in.MediumCount*4
			if in.BlastRadiusScore != nil {
				risk += int(math.Round((*in.BlastRadiusScore) * 20))
			}
			if in.SandboxTestsFailed != nil && *in.SandboxTestsFailed {
				risk += 25
			}
			if risk < 0 {
				risk = 0
			}
			if risk > 100 {
				risk = 100
			}
			out.MergeRiskScore = &risk
		}
	}

	if in.TotalPublicSymbols > 0 {
		cov := float64(in.DocumentedSymbols) / float64(in.TotalPublicSymbols)
		if cov > 1.0 {
			cov = 1.0
		}
		out.DocstringCoverage = &cov
	} else {
		out.Unavailable = append(out.Unavailable, "docstring_coverage:no_data_source")
	}

	return out
}
