package controllers_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/api/controllers"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/enterprise/license"
	"github.com/scandrix/backend/pkg/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type stubBillingInvoiceRepo struct {
	wsID uuid.UUID
	ws   *models.Workspace
	txs  []models.BillingTransaction
}

func (s *stubBillingInvoiceRepo) GetWorkspacePlanDetails(context.Context, uuid.UUID) (*models.WorkspacePlanDetails, error) {
	return nil, nil
}
func (s *stubBillingInvoiceRepo) InsertOutboxEvent(context.Context, *models.OutboxRecord) error {
	return nil
}
func (s *stubBillingInvoiceRepo) SyncRulesWithPlanLimit(context.Context, uuid.UUID, int) (int, error) {
	return 0, nil
}
func (s *stubBillingInvoiceRepo) UpgradeWorkspacePlan(context.Context, uuid.UUID, string, int, time.Time, []string) error {
	return nil
}
func (s *stubBillingInvoiceRepo) ListPlanConfigurations(context.Context) ([]models.PlanConfiguration, error) {
	return nil, nil
}
func (s *stubBillingInvoiceRepo) RecordWebhookEvent(context.Context, string, string, string) (bool, error) {
	return true, nil
}
func (s *stubBillingInvoiceRepo) GetWorkspaceByID(_ context.Context, id uuid.UUID) (*models.Workspace, error) {
	if id == s.wsID {
		return s.ws, nil
	}
	return nil, nil
}
func (s *stubBillingInvoiceRepo) ListBillingInvoices(_ context.Context, wsID uuid.UUID) ([]models.BillingTransaction, error) {
	if wsID != s.wsID {
		return []models.BillingTransaction{}, nil
	}
	return s.txs, nil
}
func (s *stubBillingInvoiceRepo) GetBillingInvoice(_ context.Context, wsID uuid.UUID, idOrOrder string) (*models.BillingTransaction, error) {
	if wsID != s.wsID {
		return nil, nil
	}
	for i := range s.txs {
		if s.txs[i].ID.String() == idOrOrder || s.txs[i].OrderID == idOrOrder {
			return &s.txs[i], nil
		}
	}
	return nil, nil
}

type stubSeatAssignRepo struct {
	lic   *models.OrganizationLicense
	seats []models.LicenseSeatAssignment
}

func (s *stubSeatAssignRepo) GetActiveLicense(_ context.Context, _ uuid.UUID) (*models.OrganizationLicense, error) {
	return s.lic, nil
}
func (s *stubSeatAssignRepo) ActivateLicense(context.Context, uuid.UUID, string, string, string, int, time.Time, []string) error {
	return nil
}
func (s *stubSeatAssignRepo) ListLicenseSeatAssignments(_ context.Context, _ uuid.UUID) ([]models.LicenseSeatAssignment, error) {
	return s.seats, nil
}
func (s *stubSeatAssignRepo) UpsertLicenseSeatAssignment(_ context.Context, wsID uuid.UUID, a models.LicenseSeatAssignment) error {
	for i := range s.seats {
		if strings.EqualFold(s.seats[i].GitTool, a.GitTool) && strings.EqualFold(s.seats[i].GitID, a.GitID) {
			s.seats[i].LicenseStatus = a.LicenseStatus
			return nil
		}
	}
	a.WorkspaceID = wsID
	s.seats = append(s.seats, a)
	return nil
}
func (s *stubSeatAssignRepo) RevokeLicenseSeatAssignment(_ context.Context, _ uuid.UUID, idOrGitID string) (bool, error) {
	var next []models.LicenseSeatAssignment
	removed := false
	for _, seat := range s.seats {
		if seat.ID.String() == idOrGitID || strings.EqualFold(seat.GitID, idOrGitID) {
			removed = true
			continue
		}
		next = append(next, seat)
	}
	s.seats = next
	return removed, nil
}

func TestBillingInvoicesAndNormalizedSeatAssignments(t *testing.T) {
	wsID := uuid.New()
	txID := uuid.New()
	repo := &stubBillingInvoiceRepo{
		wsID: wsID,
		ws:   &models.Workspace{ID: wsID, Name: "Acme Billing"},
		txs: []models.BillingTransaction{
			{
				ID:              txID,
				WorkspaceID:     wsID,
				Provider:        "razorpay",
				OrderID:         "order_inv_101",
				PaymentID:       "pay_inv_101",
				Amount:          249900,
				Currency:        "INR",
				PlanTier:        "TEAM",
				BillingInterval: "monthly",
				Status:          "paid",
				CreatedAt:       time.Now().UTC(),
			},
		},
	}

	ctrl := controllers.NewBillingController(nil, repo, nil, "")
	r := ctrl.ProtectedRoutes()

	listReq := httptest.NewRequest(http.MethodGet, "/invoices", nil)
	listReq = listReq.WithContext(context.WithValue(listReq.Context(), auth.WorkspaceContextKey, wsID))
	listRR := httptest.NewRecorder()
	r.ServeHTTP(listRR, listReq)
	require.Equal(t, http.StatusOK, listRR.Code, "body: %s", listRR.Body.String())

	var invoices []map[string]any
	require.NoError(t, json.Unmarshal(listRR.Body.Bytes(), &invoices))
	require.Len(t, invoices, 1)
	assert.Equal(t, txID.String(), invoices[0]["id"])
	assert.Equal(t, "INR", invoices[0]["currency"])
	assert.InDelta(t, 2499.0, invoices[0]["amount"], 0.01)

	pdfReq := httptest.NewRequest(http.MethodGet, "/invoices/"+txID.String()+"/pdf", nil)
	pdfReq = pdfReq.WithContext(context.WithValue(pdfReq.Context(), auth.WorkspaceContextKey, wsID))
	pdfRR := httptest.NewRecorder()
	r.ServeHTTP(pdfRR, pdfReq)
	require.Equal(t, http.StatusOK, pdfRR.Code)
	assert.Contains(t, pdfRR.Header().Get("Content-Type"), "application/pdf")
	assert.True(t, strings.HasPrefix(pdfRR.Body.String(), "%PDF-1.4"), "expected PDF header")

	// Cross-tenant invoice fetch must fail 404.
	otherReq := httptest.NewRequest(http.MethodGet, "/invoices/"+txID.String()+"/pdf", nil)
	otherReq = otherReq.WithContext(context.WithValue(otherReq.Context(), auth.WorkspaceContextKey, uuid.New()))
	otherRR := httptest.NewRecorder()
	r.ServeHTTP(otherRR, otherReq)
	assert.Equal(t, http.StatusNotFound, otherRR.Code)

	// Normalized seat store + quota enforcement
	seatRepo := &stubSeatAssignRepo{
		lic: &models.OrganizationLicense{
			WorkspaceID: wsID,
			PlanTier:    string(license.TierTeam),
			TotalSeats:  1,
		},
	}
	licCtrl := controllers.NewLicenseController(seatRepo)
	licRouter := licCtrl.Routes()

	assign := func(gitID string) *httptest.ResponseRecorder {
		payload, _ := json.Marshal(map[string]any{
			"users": []map[string]string{{"gitId": gitID, "gitTool": "github", "licenseStatus": "active"}},
		})
		req := httptest.NewRequest(http.MethodPost, "/assign", bytes.NewReader(payload))
		ctx := context.WithValue(req.Context(), auth.WorkspaceContextKey, wsID)
		ctx = context.WithValue(ctx, auth.AccountContextKey, &models.AccountProfile{
			ID:          uuid.New(),
			WorkspaceID: wsID,
			Role:        models.RoleAdmin,
		})
		rr := httptest.NewRecorder()
		licRouter.ServeHTTP(rr, req.WithContext(ctx))
		return rr
	}

	rr1 := assign("octocat")
	require.Equal(t, http.StatusOK, rr1.Code)
	require.Len(t, seatRepo.seats, 1)

	rr2 := assign("hubot")
	assert.Equal(t, http.StatusForbidden, rr2.Code, "second seat must exceed 1-seat limit")
}
