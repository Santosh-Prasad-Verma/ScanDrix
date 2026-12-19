package controllers

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/api/dtos"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/pkg/models"
)

// FeedbackRepository defines the data contract for finding feedback and security memory (Clean Architecture).
type FeedbackRepository interface {
	RecordFindingFeedback(ctx context.Context, wsID, findingID uuid.UUID, sentiment, comments string) error
	GetFindingByID(ctx context.Context, wsID, findingID uuid.UUID) (*models.CodeFinding, error)
	SaveSecurityMemory(ctx context.Context, wsID uuid.UUID, mem *database.SecurityMemoryRecord) error
}

// FeedbackController collects developer feedback on AI findings to tune detection accuracy.
type FeedbackController struct {
	repo FeedbackRepository
}

// NewFeedbackController initializes the feedback controller with database persistence.
func NewFeedbackController(repo FeedbackRepository) *FeedbackController {
	if isNilInterface(repo) {
		repo = nil
	}
	return &FeedbackController{repo: repo}
}

// Routes mounts feedback endpoints.
func (c *FeedbackController) Routes() chi.Router {
	r := chi.NewRouter()

	r.Post("/{id}/feedback", c.handleSubmitFeedback)

	return r
}

func (c *FeedbackController) handleSubmitFeedback(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}

	idStr := chi.URLParam(r, "id")
	findingID, err := uuid.Parse(idStr)
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid finding id", nil)
		return
	}

	var req dtos.FindingFeedbackRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Sentiment == "" {
		writeJSONError(w, r, http.StatusBadRequest, "sentiment is required", nil)
		return
	}

	if c.repo != nil {
		if err := c.repo.RecordFindingFeedback(r.Context(), wsID, findingID, req.Sentiment, req.Comments); err != nil {
			writeJSONError(w, r, http.StatusInternalServerError, "failed recording feedback", nil)
			return
		}

		// Master Rule 2.1 & Area 5 Parity: Index dismissed / false positive findings into pgvector semantic memory.
		// The memory must carry the finding's own fingerprint, because suppression
		// looks findings up by that value. A synthetic "fp_<finding id>" can never
		// match, so it is not stored when the finding cannot be read.
		upperSentiment := strings.ToUpper(req.Sentiment)
		if upperSentiment == "FALSE_POSITIVE" || upperSentiment == "DISMISSED" || upperSentiment == "THUMBS_DOWN" {
			if finding, err := c.repo.GetFindingByID(r.Context(), wsID, findingID); err == nil && finding != nil && finding.Fingerprint != "" {
				mem := &database.SecurityMemoryRecord{
					ID:                 uuid.New(),
					WorkspaceID:        wsID,
					FindingFingerprint: finding.Fingerprint,
					Category:           "false_positive",
					RuleID:             req.Sentiment,
					CodeSnippet:        req.Comments,
					Justification:      req.Comments,
					DismissalReason:    req.Sentiment,
				}
				_ = c.repo.SaveSecurityMemory(r.Context(), wsID, mem)
			}
		}
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"finding_id": findingID,
		"status":     "RECORDED",
		"sentiment":  req.Sentiment,
	})
}
