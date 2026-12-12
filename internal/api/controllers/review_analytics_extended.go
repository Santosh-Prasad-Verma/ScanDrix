package controllers

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/enterprise/license"
	"github.com/scandrix/backend/pkg/models"
)

func parseAnalyticsWindowFromQuery(r *http.Request) database.AnalyticsWindow {
	end := time.Now().UTC()
	start := end.AddDate(0, 0, -30)
	q := r.URL.Query()
	for key, target := range map[string]*time.Time{"startDate": &start, "start": &start, "endDate": &end, "end": &end} {
		if raw := strings.TrimSpace(q.Get(key)); raw != "" {
			if t, err := time.Parse(time.RFC3339, raw); err == nil {
				*target = t.UTC()
			} else if t, err := time.Parse("2006-01-02", raw); err == nil {
				if key == "endDate" || key == "end" {
					*target = t.UTC().Add(24 * time.Hour)
				} else {
					*target = t.UTC()
				}
			}
		}
	}
	if !start.Before(end) {
		start = end.AddDate(0, 0, -30)
	}
	w := database.AnalyticsWindow{
		Start:      start,
		End:        end,
		Repository: strings.TrimSpace(q.Get("repository")),
	}
	if rawID := strings.TrimSpace(q.Get("repositoryId")); rawID != "" {
		if id, err := uuid.Parse(rawID); err == nil && id != uuid.Nil {
			w.RepositoryID = &id
		}
	}
	return w
}

func (c *CockpitController) getPostgresAnalytics() (*database.PostgresAnalyticsRepository, bool) {
	pg, ok := c.analytics.(*database.PostgresAnalyticsRepository)
	return pg, ok && pg != nil
}

// MountExtendedRoutes registers Review Analytics sub-routes (/review-analytics/*).
// Cockpit (/cockpit/*), Code Health (/code-health/*), and Productivity (/productivity/*)
// routes are registered directly on CockpitController's respective route groups.
func (c *CockpitController) MountExtendedRoutes(r chi.Router) {
	// Review Analytics (/review-analytics/*)
	r.Route("/review-analytics", func(ra chi.Router) {
		ra.Get("/suggestions", c.handleSearchSuggestions)
		ra.Get("/charts/implementation-rate-by-category", c.handleImplRateByCategory)
		ra.Get("/charts/implementation-rate-by-severity", c.handleImplRateBySeverity)
		ra.Get("/charts/implementation-rate-weekly", c.handleImplRateWeekly)
		ra.Get("/charts/negative-feedback-by-category", c.handleNegFeedbackByCategory)
		ra.Get("/charts/negative-feedback-weekly", c.handleNegFeedbackWeekly)
		ra.Get("/charts/operational-outcomes-weekly", c.handleOperationalWeekly)
		ra.Get("/highlights/ignored-criticals", c.handleIgnoredCriticals)
		ra.Get("/highlights/negative-vote-rate", c.handleNegVoteRate)
		ra.Get("/highlights/operational-metrics", c.handleOperationalMetrics)
		ra.Get("/tables/drixy-rules-health", c.handleDrixyRulesHealth)
		ra.Get("/tables/kody-rules-health", c.handleDrixyRulesHealth)
		ra.Get("/tables/repositories-health", c.handleRepositoriesHealth)
	})
}

func (c *CockpitController) handleCockpitValidate(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeCockpitError(w, http.StatusUnauthorized, "missing workspace context")
		return
	}
	pg, ok := c.getPostgresAnalytics()
	if !ok {
		writeCockpitError(w, http.StatusServiceUnavailable, "analytics is not available on this deployment")
		return
	}
	hasData, count, qErr := pg.GetCockpitValidation(r.Context(), wsID)
	if qErr != nil {
		writeCockpitError(w, http.StatusInternalServerError, "failed validating cockpit status")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"hasData":           hasData,
		"pullRequestsCount": count,
	})
}

func (c *CockpitController) handleCockpitAccess(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil || wsID == uuid.Nil {
		writeCockpitError(w, http.StatusUnauthorized, "missing workspace context")
		return
	}
	allowed := true
	reason := ""
	if c.entitlementResolver != nil {
		ent := c.entitlementResolver.Resolve(r.Context(), wsID)
		if ent == nil || !ent.Allows(license.FeatureDORAMetrics) {
			allowed = false
			reason = "Cockpit analytics requires an active Teams or Enterprise plan or trial"
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"allowed": allowed,
		"reason":  reason,
	})
}

func (c *CockpitController) handleCockpitSource(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil || wsID == uuid.Nil {
		writeCockpitError(w, http.StatusUnauthorized, "missing workspace context")
		return
	}
	source := "INTERNAL"
	if c.entitlementResolver != nil {
		if ent := c.entitlementResolver.Resolve(r.Context(), wsID); ent != nil && ent.Allows(license.FeatureAuditWarehouse) {
			if paramReader, ok := c.repo.(interface {
				GetOrganizationParameter(ctx context.Context, wsID uuid.UUID, key string) (*models.OrganizationParameter, error)
			}); ok {
				if p, pErr := paramReader.GetOrganizationParameter(r.Context(), wsID, "analytics_warehouse_config"); pErr == nil && p != nil && len(p.ConfigValue) > 2 {
					source = "WAREHOUSE"
				}
			}
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"source": source})
}

const analyticsQueryCacheTTL = 15 * time.Second

func (c *CockpitController) respondAnalyticsQuery(w http.ResponseWriter, r *http.Request, fn func(pg *database.PostgresAnalyticsRepository, wsID uuid.UUID, win database.AnalyticsWindow) (any, error)) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeCockpitError(w, http.StatusUnauthorized, "missing workspace context")
		return
	}
	pg, ok := c.getPostgresAnalytics()
	if !ok {
		writeCockpitError(w, http.StatusServiceUnavailable, "analytics is not available on this deployment")
		return
	}

	cacheKey := wsID.String() + "|" + r.URL.Path + "|" + r.URL.RawQuery
	now := time.Now()

	c.analyticsMu.Lock()
	if c.analyticsCache != nil {
		if entry, hit := c.analyticsCache[cacheKey]; hit && now.Before(entry.expiresAt) {
			c.analyticsMu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(entry.payload)
			return
		}
	}
	if c.analyticsInFlight == nil {
		c.analyticsInFlight = make(map[string]*analyticsInFlightCall)
	}
	if existing, inflight := c.analyticsInFlight[cacheKey]; inflight {
		c.analyticsMu.Unlock()
		select {
		case <-existing.done:
			if existing.err != nil {
				writeCockpitError(w, http.StatusInternalServerError, "failed querying analytics")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(existing.payload)
			return
		case <-r.Context().Done():
			writeCockpitError(w, http.StatusRequestTimeout, "request cancelled")
			return
		}
	}
	call := &analyticsInFlightCall{done: make(chan struct{})}
	c.analyticsInFlight[cacheKey] = call
	c.analyticsMu.Unlock()

	res, qErr := fn(pg, wsID, parseAnalyticsWindowFromQuery(r))
	var encoded []byte
	if qErr == nil {
		encoded, qErr = json.Marshal(res)
	}

	c.analyticsMu.Lock()
	delete(c.analyticsInFlight, cacheKey)
	if qErr == nil {
		if c.analyticsCache == nil {
			c.analyticsCache = make(map[string]analyticsCacheEntry)
		}
		if len(c.analyticsCache) >= 512 {
			cutoff := time.Now()
			for k, v := range c.analyticsCache {
				if !cutoff.Before(v.expiresAt) {
					delete(c.analyticsCache, k)
				}
			}
			if len(c.analyticsCache) >= 512 {
				c.analyticsCache = make(map[string]analyticsCacheEntry)
			}
		}
		c.analyticsCache[cacheKey] = analyticsCacheEntry{
			payload:   encoded,
			expiresAt: time.Now().Add(analyticsQueryCacheTTL),
		}
	}
	call.payload = encoded
	call.err = qErr
	close(call.done)
	c.analyticsMu.Unlock()

	if qErr != nil {
		writeCockpitError(w, http.StatusInternalServerError, "failed querying analytics")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(encoded)
}

func (c *CockpitController) handleImplRateByCategory(w http.ResponseWriter, r *http.Request) {
	c.respondAnalyticsQuery(w, r, func(pg *database.PostgresAnalyticsRepository, wsID uuid.UUID, win database.AnalyticsWindow) (any, error) {
		return pg.GetImplementationRateByCategory(r.Context(), wsID, win)
	})
}

func (c *CockpitController) handleImplRateBySeverity(w http.ResponseWriter, r *http.Request) {
	c.respondAnalyticsQuery(w, r, func(pg *database.PostgresAnalyticsRepository, wsID uuid.UUID, win database.AnalyticsWindow) (any, error) {
		return pg.GetImplementationRateBySeverity(r.Context(), wsID, win)
	})
}

func (c *CockpitController) handleImplRateWeekly(w http.ResponseWriter, r *http.Request) {
	c.respondAnalyticsQuery(w, r, func(pg *database.PostgresAnalyticsRepository, wsID uuid.UUID, win database.AnalyticsWindow) (any, error) {
		return pg.GetImplementationRateWeekly(r.Context(), wsID, win)
	})
}

func (c *CockpitController) handleNegFeedbackByCategory(w http.ResponseWriter, r *http.Request) {
	c.respondAnalyticsQuery(w, r, func(pg *database.PostgresAnalyticsRepository, wsID uuid.UUID, win database.AnalyticsWindow) (any, error) {
		return pg.GetNegativeFeedbackByCategory(r.Context(), wsID, win)
	})
}

func (c *CockpitController) handleNegFeedbackWeekly(w http.ResponseWriter, r *http.Request) {
	c.respondAnalyticsQuery(w, r, func(pg *database.PostgresAnalyticsRepository, wsID uuid.UUID, win database.AnalyticsWindow) (any, error) {
		return pg.GetNegativeFeedbackWeekly(r.Context(), wsID, win)
	})
}

func (c *CockpitController) handleOperationalWeekly(w http.ResponseWriter, r *http.Request) {
	c.respondAnalyticsQuery(w, r, func(pg *database.PostgresAnalyticsRepository, wsID uuid.UUID, win database.AnalyticsWindow) (any, error) {
		return pg.GetReviewOperationalWeekly(r.Context(), wsID, win)
	})
}

func (c *CockpitController) handleIgnoredCriticals(w http.ResponseWriter, r *http.Request) {
	c.respondAnalyticsQuery(w, r, func(pg *database.PostgresAnalyticsRepository, wsID uuid.UUID, win database.AnalyticsWindow) (any, error) {
		return pg.GetIgnoredCriticals(r.Context(), wsID, win)
	})
}

func (c *CockpitController) handleNegVoteRate(w http.ResponseWriter, r *http.Request) {
	c.respondAnalyticsQuery(w, r, func(pg *database.PostgresAnalyticsRepository, wsID uuid.UUID, win database.AnalyticsWindow) (any, error) {
		return pg.GetNegativeVoteRate(r.Context(), wsID, win)
	})
}

func (c *CockpitController) handleOperationalMetrics(w http.ResponseWriter, r *http.Request) {
	c.respondAnalyticsQuery(w, r, func(pg *database.PostgresAnalyticsRepository, wsID uuid.UUID, win database.AnalyticsWindow) (any, error) {
		return pg.GetReviewOperationalMetrics(r.Context(), wsID, win)
	})
}

func (c *CockpitController) handleDrixyRulesHealth(w http.ResponseWriter, r *http.Request) {
	c.respondAnalyticsQuery(w, r, func(pg *database.PostgresAnalyticsRepository, wsID uuid.UUID, win database.AnalyticsWindow) (any, error) {
		return pg.GetDrixyRulesHealth(r.Context(), wsID, win)
	})
}

func (c *CockpitController) handleRepositoriesHealth(w http.ResponseWriter, r *http.Request) {
	c.respondAnalyticsQuery(w, r, func(pg *database.PostgresAnalyticsRepository, wsID uuid.UUID, win database.AnalyticsWindow) (any, error) {
		return pg.GetRepositoriesHealth(r.Context(), wsID, win)
	})
}

func (c *CockpitController) handleCodeHealthByCategory(w http.ResponseWriter, r *http.Request) {
	c.respondAnalyticsQuery(w, r, func(pg *database.PostgresAnalyticsRepository, wsID uuid.UUID, win database.AnalyticsWindow) (any, error) {
		return pg.GetCodeHealthSuggestionsByCategory(r.Context(), wsID, win)
	})
}

func (c *CockpitController) handleCodeHealthByRepo(w http.ResponseWriter, r *http.Request) {
	c.respondAnalyticsQuery(w, r, func(pg *database.PostgresAnalyticsRepository, wsID uuid.UUID, win database.AnalyticsWindow) (any, error) {
		return pg.GetCodeHealthSuggestionsByRepository(r.Context(), wsID, win)
	})
}

func (c *CockpitController) handleCodeHealthBugRatio(w http.ResponseWriter, r *http.Request) {
	c.respondAnalyticsQuery(w, r, func(pg *database.PostgresAnalyticsRepository, wsID uuid.UUID, win database.AnalyticsWindow) (any, error) {
		return pg.GetCodeHealthBugRatio(r.Context(), wsID, win)
	})
}

func (c *CockpitController) handleCodeHealthImplRate(w http.ResponseWriter, r *http.Request) {
	c.respondAnalyticsQuery(w, r, func(pg *database.PostgresAnalyticsRepository, wsID uuid.UUID, _ database.AnalyticsWindow) (any, error) {
		return pg.GetCodeHealthImplementationRate(r.Context(), wsID)
	})
}

func (c *CockpitController) handleProductivityDevActivity(w http.ResponseWriter, r *http.Request) {
	c.respondAnalyticsQuery(w, r, func(pg *database.PostgresAnalyticsRepository, wsID uuid.UUID, win database.AnalyticsWindow) (any, error) {
		return pg.GetProductivityDeveloperActivity(r.Context(), wsID, win)
	})
}

func (c *CockpitController) handleProductivityLeadBreakdown(w http.ResponseWriter, r *http.Request) {
	c.respondAnalyticsQuery(w, r, func(pg *database.PostgresAnalyticsRepository, wsID uuid.UUID, win database.AnalyticsWindow) (any, error) {
		return pg.GetProductivityLeadTimeBreakdown(r.Context(), wsID, win)
	})
}

func (c *CockpitController) handleProductivityLeadWeekly(w http.ResponseWriter, r *http.Request) {
	c.respondAnalyticsQuery(w, r, func(pg *database.PostgresAnalyticsRepository, wsID uuid.UUID, win database.AnalyticsWindow) (any, error) {
		return pg.GetProductivityLeadTimeWeekly(r.Context(), wsID, win)
	})
}

func (c *CockpitController) handleProductivityByDeveloper(w http.ResponseWriter, r *http.Request) {
	c.respondAnalyticsQuery(w, r, func(pg *database.PostgresAnalyticsRepository, wsID uuid.UUID, win database.AnalyticsWindow) (any, error) {
		return pg.GetProductivityPRsByDeveloper(r.Context(), wsID, win)
	})
}

func (c *CockpitController) handleProductivityOpenedVsClosed(w http.ResponseWriter, r *http.Request) {
	c.respondAnalyticsQuery(w, r, func(pg *database.PostgresAnalyticsRepository, wsID uuid.UUID, win database.AnalyticsWindow) (any, error) {
		return pg.GetProductivityPRsOpenedVsClosed(r.Context(), wsID, win)
	})
}

func (c *CockpitController) handleProductivityDeployFreq(w http.ResponseWriter, r *http.Request) {
	c.respondAnalyticsQuery(w, r, func(pg *database.PostgresAnalyticsRepository, wsID uuid.UUID, win database.AnalyticsWindow) (any, error) {
		return pg.GetProductivityDeployFrequency(r.Context(), wsID, win)
	})
}

func (c *CockpitController) handleProductivityLeadHighlight(w http.ResponseWriter, r *http.Request) {
	c.respondAnalyticsQuery(w, r, func(pg *database.PostgresAnalyticsRepository, wsID uuid.UUID, win database.AnalyticsWindow) (any, error) {
		return pg.GetProductivityLeadTimeHighlight(r.Context(), wsID, win)
	})
}

func (c *CockpitController) handleProductivityPRSize(w http.ResponseWriter, r *http.Request) {
	c.respondAnalyticsQuery(w, r, func(pg *database.PostgresAnalyticsRepository, wsID uuid.UUID, win database.AnalyticsWindow) (any, error) {
		return pg.GetProductivityPRSize(r.Context(), wsID, win)
	})
}

var _ = models.ReviewAnalyticsFilter{}
