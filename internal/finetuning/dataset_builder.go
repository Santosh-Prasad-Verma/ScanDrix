package finetuning

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/llm"
)

// FeedbackStatus indicates developer sentiment on an AI code review finding.
type FeedbackStatus string

const (
	FeedbackAccepted FeedbackStatus = "accepted"
	FeedbackRejected FeedbackStatus = "rejected"
	FeedbackIgnored  FeedbackStatus = "ignored"
)

// ReviewSuggestionTrainingSample represents a single fine-tuning data point.
type ReviewSuggestionTrainingSample struct {
	ID                 uuid.UUID      `json:"id"`
	WorkspaceID        uuid.UUID      `json:"workspace_id"`
	SystemPrompt       string         `json:"system_prompt"`
	InputCodeDiff      string         `json:"input_code_diff"`
	ExpectedSuggestion string         `json:"expected_suggestion"`
	Status             FeedbackStatus `json:"status"`
	CapturedAt         time.Time      `json:"captured_at"`
}

// OpenAIMessage represents the chat completion format for fine-tuning.
type OpenAIMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// ChatFineTuningEntry represents an individual JSONL line for OpenAI/Gemini tuning.
type ChatFineTuningEntry struct {
	Messages []OpenAIMessage `json:"messages"`
}

// FineTuningDatasetBuilder accumulates verified developer reactions into training corpora.
type FineTuningDatasetBuilder struct {
	mu      sync.RWMutex
	samples []ReviewSuggestionTrainingSample
}

func NewFineTuningDatasetBuilder() *FineTuningDatasetBuilder {
	return &FineTuningDatasetBuilder{
		samples: make([]ReviewSuggestionTrainingSample, 0),
	}
}

// RecordSample adds a reviewed code suggestion with developer feedback scoped to a workspace.
func (b *FineTuningDatasetBuilder) RecordSample(sample ReviewSuggestionTrainingSample) {
	if sample.WorkspaceID == uuid.Nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.samples = append(b.samples, sample)
}

// ExportJSONLForWorkspace filters accepted samples strictly for workspaceID, redacts secrets,
// and writes OpenAI-compatible fine-tuning JSONL to a writer.
func (b *FineTuningDatasetBuilder) ExportJSONLForWorkspace(workspaceID uuid.UUID, w io.Writer) (int, error) {
	if workspaceID == uuid.Nil {
		return 0, errors.New("workspace_id is required for fine-tuning JSONL export")
	}
	b.mu.RLock()
	defer b.mu.RUnlock()

	return writeRedactedJSONL(b.samples, workspaceID, w)
}

// ExportJSONL refuses mixed-tenant or unscoped datasets and otherwise writes secret-redacted JSONL.
// Prefer ExportJSONLForWorkspace for explicit tenant scoping.
func (b *FineTuningDatasetBuilder) ExportJSONL(w io.Writer) (int, error) {
	b.mu.RLock()
	defer b.mu.RUnlock()

	var targetWS uuid.UUID
	for _, s := range b.samples {
		if s.Status != FeedbackAccepted {
			continue
		}
		if s.WorkspaceID == uuid.Nil {
			return 0, errors.New("unscoped fine-tuning sample refused; workspace_id is required")
		}
		if targetWS == uuid.Nil {
			targetWS = s.WorkspaceID
		} else if s.WorkspaceID != targetWS {
			return 0, errors.New("cross-tenant fine-tuning export refused; use ExportJSONLForWorkspace")
		}
	}
	if targetWS == uuid.Nil {
		return 0, nil
	}
	return writeRedactedJSONL(b.samples, targetWS, w)
}

func writeRedactedJSONL(samples []ReviewSuggestionTrainingSample, workspaceID uuid.UUID, w io.Writer) (int, error) {
	count := 0
	for _, s := range samples {
		if s.Status != FeedbackAccepted || s.WorkspaceID != workspaceID {
			continue
		}

		entry := ChatFineTuningEntry{
			Messages: []OpenAIMessage{
				{Role: "system", Content: llm.RedactSecrets(s.SystemPrompt)},
				{Role: "user", Content: fmt.Sprintf("Review the following code diff:\n\n%s", llm.RedactSecrets(s.InputCodeDiff))},
				{Role: "assistant", Content: llm.RedactSecrets(s.ExpectedSuggestion)},
			},
		}

		lineBytes, err := json.Marshal(entry)
		if err != nil {
			return count, fmt.Errorf("failed serializing fine-tuning entry: %w", err)
		}

		if _, err := w.Write(append(lineBytes, '\n')); err != nil {
			return count, fmt.Errorf("failed writing JSONL: %w", err)
		}
		count++
	}

	return count, nil
}
