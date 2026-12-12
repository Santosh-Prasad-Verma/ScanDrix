package zoho

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDeskClient_IsEnabledRequiresAllRequiredFields(t *testing.T) {
	assert.False(t, NewDeskClient(DeskConfig{}).IsEnabled())
	assert.False(t, NewDeskClient(DeskConfig{
		OrgID:        "600123",
		ClientID:     "cid",
		ClientSecret: "csec",
		RefreshToken: "rtok",
	}).IsEnabled(), "departmentId is mandatory")

	assert.True(t, NewDeskClient(DeskConfig{
		OrgID:        "600123",
		DepartmentID: "9001",
		ClientID:     "cid",
		ClientSecret: "csec",
		RefreshToken: "rtok",
	}).IsEnabled())
}

func TestDeskClient_CreateTicketReusesExistingContact(t *testing.T) {
	tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/oauth/v2/token", r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "desk_access_token_abc",
			"expires_in":   3600,
		})
	}))
	defer tokenServer.Close()

	var createdContact bool
	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Zoho-oauthtoken desk_access_token_abc", r.Header.Get("Authorization"))
		assert.Equal(t, "600123456", r.Header.Get("orgId"))

		switch r.URL.Path {
		case "/api/v1/contacts/search":
			assert.Equal(t, "ops@acme.dev", r.URL.Query().Get("email"))
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{{"id": "contact_existing_1"}},
			})
		case "/api/v1/contacts":
			createdContact = true
			w.WriteHeader(http.StatusCreated)
		case "/api/v1/tickets":
			var body map[string]any
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			assert.Equal(t, "900900", body["departmentId"])
			assert.Equal(t, "contact_existing_1", body["contactId"])
			assert.Equal(t, "Need extra review quota", body["subject"])

			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":           "ticket_777",
				"ticketNumber": "1042",
				"webUrl":       "https://desk.zoho.in/agent/scandrix/tickets/1042",
				"status":       "Open",
			})
		default:
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer apiServer.Close()

	client := NewDeskClient(DeskConfig{
		OrgID:        "600123456",
		DepartmentID: "900900",
		ClientID:     "cid",
		ClientSecret: "csec",
		RefreshToken: "rtok",
		AccountsURL:  tokenServer.URL,
		APIDomain:    apiServer.URL,
	})
	client.AllowLoopbackForTest(t)

	res, err := client.CreateTicket(context.Background(), DeskTicketRequest{
		Subject:     "Need extra review quota",
		Description: "Workspace ws-1 needs 10 more reviews",
		Email:       "ops@acme.dev",
	})
	require.NoError(t, err)
	assert.False(t, createdContact)
	assert.Equal(t, "ticket_777", res.ID)
	assert.Equal(t, "1042", res.TicketNumber)
	assert.Equal(t, "Open", res.Status)
}

func TestDeskClient_CreateTicketCreatesMissingContact(t *testing.T) {
	tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "tok_new", "expires_in": 3600})
	}))
	defer tokenServer.Close()

	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/contacts/search":
			w.WriteHeader(http.StatusNoContent)
		case "/api/v1/contacts":
			var body map[string]any
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			assert.Equal(t, "alice@startup.io", body["email"])
			assert.Equal(t, "alice", body["lastName"])
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "contact_created_9"})
		case "/api/v1/tickets":
			var body map[string]any
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			assert.Equal(t, "contact_created_9", body["contactId"])
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":           "ticket_888",
				"ticketNumber": "1043",
				"status":       "Open",
			})
		default:
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer apiServer.Close()

	client := NewDeskClient(DeskConfig{
		OrgID:        "600123456",
		DepartmentID: "900900",
		ClientID:     "cid",
		ClientSecret: "csec",
		RefreshToken: "rtok",
		AccountsURL:  tokenServer.URL,
		APIDomain:    apiServer.URL,
	})
	client.AllowLoopbackForTest(t)

	res, err := client.CreateTicket(context.Background(), DeskTicketRequest{
		Subject: "Trial extension request",
		Email:   "alice@startup.io",
	})
	require.NoError(t, err)
	assert.Equal(t, "ticket_888", res.ID)
	assert.Equal(t, "1043", res.TicketNumber)
}
