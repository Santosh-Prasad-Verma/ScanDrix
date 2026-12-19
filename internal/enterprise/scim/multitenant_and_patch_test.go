package scim_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/enterprise/license"
	"github.com/scandrix/backend/internal/enterprise/scim"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type memMultiTenantSCIMRepo struct {
	mu           sync.Mutex
	tokensByHash map[string]uuid.UUID
	usersByWS    map[uuid.UUID][]database.SCIMUserRecord
	groupsByWS   map[uuid.UUID]map[string]database.SCIMGroupRecord
	wsCount      int
}

func newMemMultiTenantSCIMRepo(wsCount int) *memMultiTenantSCIMRepo {
	return &memMultiTenantSCIMRepo{
		tokensByHash: make(map[string]uuid.UUID),
		usersByWS:    make(map[uuid.UUID][]database.SCIMUserRecord),
		groupsByWS:   make(map[uuid.UUID]map[string]database.SCIMGroupRecord),
		wsCount:      wsCount,
	}
}

func (m *memMultiTenantSCIMRepo) ResolveSCIMWorkspace(context.Context) (uuid.UUID, error) {
	if m.wsCount > 1 {
		return uuid.Nil, errors.New("ambiguous scim tenant: multiple workspaces exist; resolve by provisioning token")
	}
	return uuid.Nil, nil
}

func (m *memMultiTenantSCIMRepo) ResolveSCIMWorkspaceByToken(_ context.Context, tokenHash string) (uuid.UUID, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.tokensByHash[strings.ToLower(strings.TrimSpace(tokenHash))], nil
}

func (m *memMultiTenantSCIMRepo) SetSCIMToken(_ context.Context, wsID uuid.UUID, tokenHash, _ string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for h, owner := range m.tokensByHash {
		if owner == wsID {
			delete(m.tokensByHash, h)
		}
	}
	if tokenHash != "" {
		m.tokensByHash[strings.ToLower(strings.TrimSpace(tokenHash))] = wsID
	}
	return nil
}

func (m *memMultiTenantSCIMRepo) HasSCIMToken(_ context.Context, wsID uuid.UUID) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, owner := range m.tokensByHash {
		if owner == wsID {
			return true, nil
		}
	}
	return false, nil
}

func (m *memMultiTenantSCIMRepo) ListSCIMUsers(_ context.Context, wsID uuid.UUID, userName string, _, _ int) ([]database.SCIMUserRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []database.SCIMUserRecord
	for _, u := range m.usersByWS[wsID] {
		if userName == "" || u.UserName == userName {
			out = append(out, u)
		}
	}
	return out, nil
}

func (m *memMultiTenantSCIMRepo) CountSCIMUsers(ctx context.Context, wsID uuid.UUID, userName string) (int, error) {
	u, err := m.ListSCIMUsers(ctx, wsID, userName, 1, 100)
	return len(u), err
}

func (m *memMultiTenantSCIMRepo) AllocateSeatAndCreateUserTx(_ context.Context, email, _ string, role string, orgID *uuid.UUID, seatCap int) (*database.UserRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	wsID := *orgID
	if seatCap > 0 && len(m.usersByWS[wsID])+1 > seatCap {
		return nil, database.ErrSeatQuotaExceeded
	}
	id := uuid.New()
	now := time.Now().UTC()
	m.usersByWS[wsID] = append(m.usersByWS[wsID], database.SCIMUserRecord{
		ID:         id.String(),
		UserName:   email,
		Email:      email,
		Active:     true,
		Role:       role,
		CreatedAt:  now,
		ModifiedAt: now,
	})
	return &database.UserRecord{
		UUID:           id,
		Email:          email,
		Role:           role,
		Status:         "active",
		OrganizationID: &wsID,
		CreatedAt:      now,
		UpdatedAt:      now,
	}, nil
}

func (m *memMultiTenantSCIMRepo) GetSCIMUserByID(_ context.Context, wsID uuid.UUID, id string) (*database.SCIMUserRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, u := range m.usersByWS[wsID] {
		if u.ID == id {
			cp := u
			return &cp, nil
		}
	}
	return nil, nil
}

func (m *memMultiTenantSCIMRepo) SetSCIMUserActive(_ context.Context, wsID uuid.UUID, id string, active bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	list := m.usersByWS[wsID]
	for i := range list {
		if list[i].ID == id {
			list[i].Active = active
		}
	}
	return nil
}

func (m *memMultiTenantSCIMRepo) GetUserByEmail(context.Context, string) (*database.UserRecord, error) {
	return nil, nil
}
func (m *memMultiTenantSCIMRepo) InvalidateAllUserRefreshTokens(context.Context, uuid.UUID) error {
	return nil
}
func (m *memMultiTenantSCIMRepo) UpdateUserStatus(context.Context, uuid.UUID, string) error {
	return nil
}

func (m *memMultiTenantSCIMRepo) ListSCIMGroups(_ context.Context, wsID uuid.UUID) ([]database.SCIMGroupRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []database.SCIMGroupRecord
	for _, g := range m.groupsByWS[wsID] {
		out = append(out, g)
	}
	return out, nil
}

func (m *memMultiTenantSCIMRepo) GetSCIMGroup(_ context.Context, wsID uuid.UUID, scimID string) (*database.SCIMGroupRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	g, ok := m.groupsByWS[wsID][scimID]
	if !ok {
		return nil, nil
	}
	cp := g
	return &cp, nil
}

func (m *memMultiTenantSCIMRepo) UpsertSCIMGroup(_ context.Context, wsID uuid.UUID, g database.SCIMGroupRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.groupsByWS[wsID] == nil {
		m.groupsByWS[wsID] = make(map[string]database.SCIMGroupRecord)
	}
	now := time.Now().UTC()
	if existing, ok := m.groupsByWS[wsID][g.ID]; ok {
		g.CreatedAt = existing.CreatedAt
	} else {
		g.CreatedAt = now
	}
	g.UpdatedAt = now
	m.groupsByWS[wsID][g.ID] = g
	return nil
}

func (m *memMultiTenantSCIMRepo) DeleteSCIMGroup(_ context.Context, wsID uuid.UUID, scimID string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.groupsByWS[wsID][scimID]; !ok {
		return false, nil
	}
	delete(m.groupsByWS[wsID], scimID)
	return true, nil
}

type perWorkspaceLicenseStore struct {
	licenses map[uuid.UUID]*license.StoredLicense
	repo     *memMultiTenantSCIMRepo
}

func (s perWorkspaceLicenseStore) GetActiveLicense(_ context.Context, wsID uuid.UUID) (*license.StoredLicense, error) {
	return s.licenses[wsID], nil
}

func (s perWorkspaceLicenseStore) CountSeats(_ context.Context, wsID uuid.UUID) (int, error) {
	s.repo.mu.Lock()
	defer s.repo.mu.Unlock()
	return len(s.repo.usersByWS[wsID]), nil
}

func hashTokenHex(tok string) string {
	sum := sha256.Sum256([]byte(tok))
	return hex.EncodeToString(sum[:])
}

func TestSCIM_MultiTenantResolutionWhenMultipleWorkspacesExist(t *testing.T) {
	wsA := uuid.New()
	wsB := uuid.New()
	wsNoSCIM := uuid.New()

	repo := newMemMultiTenantSCIMRepo(3)
	licStore := perWorkspaceLicenseStore{
		repo: repo,
		licenses: map[uuid.UUID]*license.StoredLicense{
			wsA: {
				Tier:      "ENTERPRISE",
				MaxSeats:  5,
				Features:  []string{string(license.FeatureSCIM)},
				ExpiresAt: time.Now().Add(24 * time.Hour),
			},
			wsB: {
				Tier:      "ENTERPRISE",
				MaxSeats:  1,
				Features:  []string{string(license.FeatureSCIM)},
				ExpiresAt: time.Now().Add(24 * time.Hour),
			},
			wsNoSCIM: {
				Tier:      "TEAM",
				MaxSeats:  10,
				Features:  []string{"sso"},
				ExpiresAt: time.Now().Add(24 * time.Hour),
			},
		},
	}

	svc := scim.NewSCIMServiceWithRepo(repo)
	// Simulate startup in multi-tenant DB: ResolveSCIMWorkspace errors, so ONLY resolver is set.
	svc.SetEntitlementResolver(license.NewResolver(nil, licStore, licStore))

	ctx := context.Background()
	tokA, _, err := svc.IssueToken(ctx, wsA)
	require.NoError(t, err)
	tokB, _, err := svc.IssueToken(ctx, wsB)
	require.NoError(t, err)
	tokNoSCIM, _, err := svc.IssueToken(ctx, wsNoSCIM)
	require.NoError(t, err)

	routes := svc.Routes()

	// Unknown token must get 401 (never 503)
	unkReq := httptest.NewRequest(http.MethodGet, "/Users", nil)
	unkReq.Header.Set("Authorization", "Bearer unknown-scim-token")
	unkRec := httptest.NewRecorder()
	routes.ServeHTTP(unkRec, unkReq)
	assert.Equal(t, http.StatusUnauthorized, unkRec.Code)

	// Workspace without FeatureSCIM gets 403
	forbReq := httptest.NewRequest(http.MethodGet, "/Users", nil)
	forbReq.Header.Set("Authorization", "Bearer "+tokNoSCIM)
	forbRec := httptest.NewRecorder()
	routes.ServeHTTP(forbRec, forbReq)
	assert.Equal(t, http.StatusForbidden, forbRec.Code)

	// Workspace A provisions cleanly into wsA
	createA := httptest.NewRequest(http.MethodPost, "/Users", strings.NewReader(`{"userName":"alice@ws-a.com","emails":[{"value":"alice@ws-a.com","primary":true}]}`))
	createA.Header.Set("Authorization", "Bearer "+tokA)
	recA := httptest.NewRecorder()
	routes.ServeHTTP(recA, createA)
	require.Equal(t, http.StatusCreated, recA.Code, recA.Body.String())
	assert.Len(t, repo.usersByWS[wsA], 1)
	assert.Len(t, repo.usersByWS[wsB], 0)

	// Workspace B provisions 1 user into wsB, then hits its 1-seat quota atomically
	createB1 := httptest.NewRequest(http.MethodPost, "/Users", strings.NewReader(`{"userName":"bob@ws-b.com","emails":[{"value":"bob@ws-b.com","primary":true}]}`))
	createB1.Header.Set("Authorization", "Bearer "+tokB)
	recB1 := httptest.NewRecorder()
	routes.ServeHTTP(recB1, createB1)
	require.Equal(t, http.StatusCreated, recB1.Code, recB1.Body.String())
	assert.Len(t, repo.usersByWS[wsB], 1)

	createB2 := httptest.NewRequest(http.MethodPost, "/Users", strings.NewReader(`{"userName":"carol@ws-b.com","emails":[{"value":"carol@ws-b.com","primary":true}]}`))
	createB2.Header.Set("Authorization", "Bearer "+tokB)
	recB2 := httptest.NewRecorder()
	routes.ServeHTTP(recB2, createB2)
	assert.Equal(t, http.StatusConflict, recB2.Code)
}

func TestSCIM_PatchGroupAddDedupAndTargetedRemove(t *testing.T) {
	wsID := uuid.New()
	repo := newMemMultiTenantSCIMRepo(2)
	require.NoError(t, repo.SetSCIMToken(context.Background(), wsID, hashTokenHex("group-tok"), "scim_g"))
	require.NoError(t, repo.UpsertSCIMGroup(context.Background(), wsID, database.SCIMGroupRecord{
		ID:          "grp-eng",
		DisplayName: "Engineering",
		Members: []database.SCIMGroupMemberRecord{
			{Ref: "u1", Display: "Alice"},
			{Ref: "u2", Display: "Bob"},
		},
	}))

	svc := scim.NewSCIMServiceWithRepo(repo)
	svc.SetEntitlementResolver(newEntitledResolver())
	routes := svc.Routes()

	patchReq := func(payload string) scim.SCIMGroup {
		req := httptest.NewRequest(http.MethodPatch, "/Groups/grp-eng", bytes.NewReader([]byte(payload)))
		req.Header.Set("Authorization", "Bearer group-tok")
		req.Header.Set("Content-Type", "application/scim+json")
		rec := httptest.NewRecorder()
		routes.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var out scim.SCIMGroup
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
		return out
	}

	// 1. Add duplicate u2 + new u3 -> no duplicate u2
	afterAdd := patchReq(`{"schemas":["urn:ietf:params:scim:api:messages:2.0:PatchOp"],"Operations":[{"op":"add","path":"members","value":[{"value":"u2","display":"Bob"},{"value":"u3","display":"Carol"}]}]}`)
	require.Len(t, afterAdd.Members, 3)

	// 2. Targeted path filter remove of u1 -> retains u2 and u3
	afterFilterRemove := patchReq(`{"schemas":["urn:ietf:params:scim:api:messages:2.0:PatchOp"],"Operations":[{"op":"Remove","path":"members[value eq \"u1\"]"}]}`)
	require.Len(t, afterFilterRemove.Members, 2)
	assert.Equal(t, []string{"u2", "u3"}, []string{afterFilterRemove.Members[0].Value, afterFilterRemove.Members[1].Value})

	// 3. Targeted op.Value slice removal -> retains u2
	afterValueRemove := patchReq(`{"schemas":["urn:ietf:params:scim:api:messages:2.0:PatchOp"],"Operations":[{"op":"remove","path":"members","value":[{"value":"u3"}]}]}`)
	require.Len(t, afterValueRemove.Members, 1)
	assert.Equal(t, "u2", afterValueRemove.Members[0].Value)

	// 4. Bare path="members" without filter and value=nil -> clears remaining members per RFC 7644
	afterClear := patchReq(`{"schemas":["urn:ietf:params:scim:api:messages:2.0:PatchOp"],"Operations":[{"op":"remove","path":"members"}]}`)
	assert.Empty(t, afterClear.Members)
}

type deprovisionSpyRepo struct {
	*memMultiTenantSCIMRepo
	users       map[string]*database.UserRecord
	invalidated []uuid.UUID
	statuses    map[uuid.UUID]string
	revokeErr   error
}

func (d *deprovisionSpyRepo) GetUserByEmail(_ context.Context, email string) (*database.UserRecord, error) {
	return d.users[email], nil
}
func (d *deprovisionSpyRepo) InvalidateAllUserRefreshTokens(_ context.Context, userID uuid.UUID) error {
	if d.revokeErr != nil {
		return d.revokeErr
	}
	d.invalidated = append(d.invalidated, userID)
	return nil
}
func (d *deprovisionSpyRepo) UpdateUserStatus(_ context.Context, userID uuid.UUID, status string) error {
	d.statuses[userID] = status
	return nil
}

func TestSCIM_DeprovisionCrossTenantIsolationAndFailClosed(t *testing.T) {
	wsA := uuid.New()
	wsB := uuid.New()
	foreignUserID := uuid.New()
	localUserID := uuid.New()

	base := newMemMultiTenantSCIMRepo(10)
	require.NoError(t, base.SetSCIMToken(context.Background(), wsA, hashTokenHex("scim-tok-a"), "scim_a"))
	base.usersByWS[wsA] = []database.SCIMUserRecord{
		{ID: "u-foreign", UserName: "alice@other.com", Email: "alice@other.com", Active: true},
		{ID: "u-local", UserName: "bob@ws-a.com", Email: "bob@ws-a.com", Active: true},
	}
	spy := &deprovisionSpyRepo{
		memMultiTenantSCIMRepo: base,
		users: map[string]*database.UserRecord{
			"alice@other.com": {UUID: foreignUserID, Email: "alice@other.com", OrganizationID: &wsB, Status: "active"},
			"bob@ws-a.com":    {UUID: localUserID, Email: "bob@ws-a.com", OrganizationID: &wsA, Status: "active"},
		},
		statuses: map[uuid.UUID]string{},
	}

	svc := scim.NewSCIMServiceWithRepo(spy)
	svc.SetEntitlementResolver(newEntitledResolver())
	routes := svc.Routes()

	// 1. Cross-tenant deprovisioning fails closed & NEVER touches wsB user
	reqForeign := httptest.NewRequest(http.MethodDelete, "/Users/u-foreign", nil)
	reqForeign.Header.Set("Authorization", "Bearer scim-tok-a")
	recForeign := httptest.NewRecorder()
	routes.ServeHTTP(recForeign, reqForeign)
	assert.Equal(t, http.StatusServiceUnavailable, recForeign.Code)
	assert.Empty(t, spy.invalidated)
	assert.Empty(t, spy.statuses[foreignUserID])

	// 2. Refresh token revocation failure surfaces 503 instead of fake 200 on PATCH active=false
	spy.revokeErr = errors.New("db write failure")
	reqFail := httptest.NewRequest(http.MethodPatch, "/Users/u-local", bytes.NewReader([]byte(`{"schemas":["urn:ietf:params:scim:api:messages:2.0:PatchOp"],"Operations":[{"op":"replace","path":"active","value":false}]}`)))
	reqFail.Header.Set("Authorization", "Bearer scim-tok-a")
	reqFail.Header.Set("Content-Type", "application/scim+json")
	recFail := httptest.NewRecorder()
	routes.ServeHTTP(recFail, reqFail)
	assert.Equal(t, http.StatusServiceUnavailable, recFail.Code)
	assert.Empty(t, spy.statuses[localUserID])

	// 3. Valid same-workspace deprovisioning revokes tokens & sets inactive
	spy.revokeErr = nil
	reqOK := httptest.NewRequest(http.MethodDelete, "/Users/u-local", nil)
	reqOK.Header.Set("Authorization", "Bearer scim-tok-a")
	recOK := httptest.NewRecorder()
	routes.ServeHTTP(recOK, reqOK)
	assert.Equal(t, http.StatusNoContent, recOK.Code)
	assert.Equal(t, []uuid.UUID{localUserID}, spy.invalidated)
	assert.Equal(t, "inactive", spy.statuses[localUserID])
}
