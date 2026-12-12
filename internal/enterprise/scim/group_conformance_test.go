package scim_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/scandrix/backend/internal/enterprise/scim"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSCIM_ConformanceUsersAndGroupsFailClosedWithoutTenantStore(t *testing.T) {
	svc := newBoundService(t)
	router := svc.Routes()

	// 1. Discovery endpoints & Users require bearer auth
	unauthReq := httptest.NewRequest(http.MethodGet, "/Users", nil)
	unauthRec := httptest.NewRecorder()
	router.ServeHTTP(unauthRec, unauthReq)
	assert.Equal(t, http.StatusUnauthorized, unauthRec.Code)

	// 2. ServiceProviderConfig advertises patch, filter, and bearer token auth per RFC 7643
	spReq := httptest.NewRequest(http.MethodGet, "/ServiceProviderConfig", nil)
	spReq.Header.Set("Authorization", "Bearer test-bearer-token")
	spRec := httptest.NewRecorder()
	router.ServeHTTP(spRec, spReq)
	require.Equal(t, http.StatusOK, spRec.Code)
	assert.Contains(t, spRec.Body.String(), `"patch":{"supported":true}`)
	assert.Contains(t, spRec.Body.String(), `"filter":{"maxResults":100,"supported":true}`)

	// 3. Groups endpoint fails closed (503) without PostgreSQL storage
	grpReq := httptest.NewRequest(http.MethodGet, "/Groups", nil)
	grpReq.Header.Set("Authorization", "Bearer test-bearer-token")
	grpRec := httptest.NewRecorder()
	router.ServeHTTP(grpRec, grpReq)
	assert.Equal(t, http.StatusServiceUnavailable, grpRec.Code)

	// 4. User provisioning & PATCH deactivation lifecycle against bound tenant resolver
	userPayload, _ := json.Marshal(scim.SCIMUser{
		Schemas:  []string{scim.UserSchemaURN},
		UserName: "alice@acme.com",
		Active:   true,
		Emails:   []scim.SCIMEmail{{Value: "alice@acme.com", Primary: true, Type: "work"}},
	})
	createReq := httptest.NewRequest(http.MethodPost, "/Users", bytes.NewReader(userPayload))
	createReq.Header.Set("Authorization", "Bearer test-bearer-token")
	createRec := httptest.NewRecorder()
	router.ServeHTTP(createRec, createReq)
	require.Equal(t, http.StatusCreated, createRec.Code, createRec.Body.String())

	var created scim.SCIMUser
	require.NoError(t, json.Unmarshal(createRec.Body.Bytes(), &created))
	assert.True(t, created.Active)

	// Deactivate via PATCH RFC 7644
	patchPayload := []byte(`{"schemas":["urn:ietf:params:scim:api:messages:2.0:PatchOp"],"Operations":[{"op":"replace","path":"active","value":false}]}`)
	patchReq := httptest.NewRequest(http.MethodPatch, "/Users/"+created.ID, bytes.NewReader(patchPayload))
	patchReq.Header.Set("Authorization", "Bearer test-bearer-token")
	patchRec := httptest.NewRecorder()
	router.ServeHTTP(patchRec, patchReq)
	require.Equal(t, http.StatusOK, patchRec.Code, patchRec.Body.String())

	var patched scim.SCIMUser
	require.NoError(t, json.Unmarshal(patchRec.Body.Bytes(), &patched))
	assert.False(t, patched.Active)
}
