package controllers

import (
	"net/http"
	"strconv"
)

// PaginationOptions bounds query pagination parameters for list endpoints (ARCH-004).
type PaginationOptions struct {
	DefaultLimit int
	MaxLimit     int
}

// PaginationParams holds validated, bounded page/limit/offset parameters.
type PaginationParams struct {
	Page   int
	Limit  int
	Offset int
}

// PaginatedEnvelope is the standard paginated JSON list payload used by REST list endpoints.
type PaginatedEnvelope[T any] struct {
	Data       []T `json:"data"`
	Total      int `json:"total"`
	Page       int `json:"page"`
	Limit      int `json:"limit"`
	TotalPages int `json:"total_pages"`
}

// ParsePagination extracts and bounds page, limit, and offset query parameters safely.
func ParsePagination(r *http.Request, opts PaginationOptions) PaginationParams {
	defaultLimit := opts.DefaultLimit
	if defaultLimit <= 0 {
		defaultLimit = 20
	}
	limit := defaultLimit
	page := 1
	offset := 0

	if r == nil || r.URL == nil {
		return PaginationParams{Page: page, Limit: limit, Offset: offset}
	}

	q := r.URL.Query()
	if rawLimit := q.Get("limit"); rawLimit != "" {
		if parsed, err := strconv.Atoi(rawLimit); err == nil && parsed > 0 {
			limit = parsed
		}
	} else if rawSize := q.Get("pageSize"); rawSize != "" {
		if parsed, err := strconv.Atoi(rawSize); err == nil && parsed > 0 {
			limit = parsed
		}
	}
	if opts.MaxLimit > 0 && limit > opts.MaxLimit {
		limit = opts.MaxLimit
	}

	hasExplicitOffset := false
	if rawOffset := q.Get("offset"); rawOffset != "" {
		if parsed, err := strconv.Atoi(rawOffset); err == nil && parsed >= 0 {
			offset = parsed
			hasExplicitOffset = true
		}
	}

	if rawPage := q.Get("page"); rawPage != "" {
		if parsed, err := strconv.Atoi(rawPage); err == nil && parsed > 0 {
			page = parsed
		}
	} else if hasExplicitOffset && limit > 0 {
		page = (offset / limit) + 1
	}

	if !hasExplicitOffset {
		offset = (page - 1) * limit
	}

	return PaginationParams{
		Page:   page,
		Limit:  limit,
		Offset: offset,
	}
}

// BuildPaginatedEnvelope wraps a non-nil slice and total count into a uniform PaginatedEnvelope.
func BuildPaginatedEnvelope[T any](items []T, total, page, limit int) PaginatedEnvelope[T] {
	if items == nil {
		items = []T{}
	}
	if page <= 0 {
		page = 1
	}
	if limit <= 0 {
		limit = len(items)
		if limit <= 0 {
			limit = 20
		}
	}
	totalPages := 0
	if total > 0 {
		totalPages = (total + limit - 1) / limit
	}
	return PaginatedEnvelope[T]{
		Data:       items,
		Total:      total,
		Page:       page,
		Limit:      limit,
		TotalPages: totalPages,
	}
}
