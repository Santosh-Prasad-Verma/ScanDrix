package finetuning

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/llm"
)

type ExportFormat string

const (
	FormatChat       ExportFormat = "chat"
	FormatOpenAI     ExportFormat = "openai"
	FormatDPO        ExportFormat = "dpo"
	FormatCompletion ExportFormat = "completion"

	// DefaultExportLimit bounds fine-tuning exports when callers omit Limit.
	DefaultExportLimit = 1000
	// MaxExportLimit is the hard upper bound on rows returned per dataset export.
	MaxExportLimit = 10_000
)

type ExportOptions struct {
	WorkspaceID       uuid.UUID
	Format            ExportFormat
	IncludeDismissed  bool
	Limit             int
}

type DPOFineTuningEntry struct {
	Prompt   string `json:"prompt"`
	Chosen   string `json:"chosen"`
	Rejected string `json:"rejected"`
}

type CompletionFineTuningEntry struct {
	Prompt     string `json:"prompt"`
	Completion string `json:"completion"`
}

type FinetuningRepository interface {
	GetFineTuningSamples(ctx context.Context, workspaceID uuid.UUID, limit int) ([]ReviewSuggestionTrainingSample, error)
}

// ExportDataset queries the repository and writes formatted JSONL directly to the destination writer.
func ExportDataset(
	ctx context.Context,
	repo FinetuningRepository,
	opts ExportOptions,
	w io.Writer,
) (int, error) {
	if repo == nil {
		return 0, fmt.Errorf("finetuning repository is nil")
	}

	limit := opts.Limit
	if limit <= 0 {
		limit = DefaultExportLimit
	} else if limit > MaxExportLimit {
		limit = MaxExportLimit
	}

	samples, err := repo.GetFineTuningSamples(ctx, opts.WorkspaceID, limit)
	if err != nil {
		return 0, err
	}

	encoder := json.NewEncoder(w)
	count := 0

	format := opts.Format
	if format == "" || format == FormatOpenAI {
		format = FormatChat
	}

	switch format {
	case FormatDPO:
		// Group accepted (chosen) and rejected entries strictly by normalized diff content
		// so unrelated diffs are never cross-paired by raw slice index.
		chosenByDiff := make(map[string][]ReviewSuggestionTrainingSample)
		rejectedByDiff := make(map[string][]ReviewSuggestionTrainingSample)
		var diffOrder []string
		seenDiff := make(map[string]bool)
		for _, s := range samples {
			diffKey := strings.TrimSpace(s.InputCodeDiff)
			if diffKey == "" {
				continue
			}
			if !seenDiff[diffKey] {
				seenDiff[diffKey] = true
				diffOrder = append(diffOrder, diffKey)
			}
			if s.Status == FeedbackAccepted {
				chosenByDiff[diffKey] = append(chosenByDiff[diffKey], s)
			} else if s.Status == FeedbackRejected {
				rejectedByDiff[diffKey] = append(rejectedByDiff[diffKey], s)
			}
		}

		for _, diffKey := range diffOrder {
			chosenList := chosenByDiff[diffKey]
			rejectedList := rejectedByDiff[diffKey]
			maxPairs := len(chosenList)
			if len(rejectedList) < maxPairs {
				maxPairs = len(rejectedList)
			}
			for i := 0; i < maxPairs; i++ {
				c := chosenList[i]
				r := rejectedList[i]
				dpoEntry := DPOFineTuningEntry{
					Prompt:   fmt.Sprintf("Review the following code diff for potential bugs or security defects:\n\n%s", llm.RedactSecrets(c.InputCodeDiff)),
					Chosen:   llm.RedactSecrets(c.ExpectedSuggestion),
					Rejected: llm.RedactSecrets(r.ExpectedSuggestion),
				}
				if err := encoder.Encode(dpoEntry); err != nil {
					return count, err
				}
				count++
			}
		}

	case FormatCompletion:
		for _, s := range samples {
			if s.Status != FeedbackAccepted && !opts.IncludeDismissed {
				continue
			}
			entry := CompletionFineTuningEntry{
				Prompt:     fmt.Sprintf("%s\n\nCode Diff:\n%s\n\nRecommendation:\n", llm.RedactSecrets(s.SystemPrompt), llm.RedactSecrets(s.InputCodeDiff)),
				Completion: llm.RedactSecrets(s.ExpectedSuggestion),
			}
			if err := encoder.Encode(entry); err != nil {
				return count, err
			}
			count++
		}

	case FormatChat:
		fallthrough
	default:
		for _, s := range samples {
			if s.Status != FeedbackAccepted && !opts.IncludeDismissed {
				continue
			}
			entry := ChatFineTuningEntry{
				Messages: []OpenAIMessage{
					{Role: "system", Content: llm.RedactSecrets(s.SystemPrompt)},
					{Role: "user", Content: fmt.Sprintf("Analyze the following code diff and recommend necessary fixes:\n\n%s", llm.RedactSecrets(s.InputCodeDiff))},
					{Role: "assistant", Content: llm.RedactSecrets(s.ExpectedSuggestion)},
				},
			}
			if err := encoder.Encode(entry); err != nil {
				return count, err
			}
			count++
		}
	}

	return count, nil
}
