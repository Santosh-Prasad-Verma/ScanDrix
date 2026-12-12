package controllers

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/provenance/intoto"
	"github.com/scandrix/backend/internal/security/kms"
)

// KMSController manages workspace CMEK bindings, manual/scheduled key rotation,
// and DSSE attestation signature verification.
type KMSController struct {
	store    kms.BindingStore
	router   *kms.TenantKMSRouter
	attestor *intoto.ProvenanceAttestor
}

func NewKMSController(store kms.BindingStore, router *kms.TenantKMSRouter) *KMSController {
	if isNilInterface(store) {
		store = nil
	}
	return &KMSController{store: store, router: router}
}

func (c *KMSController) WithAttestor(a *intoto.ProvenanceAttestor) *KMSController {
	c.attestor = a
	return c
}

func (c *KMSController) Routes() chi.Router {
	r := chi.NewRouter()
	r.Get("/binding", c.handleGetBinding)
	r.Put("/binding", c.handleUpsertBinding)
	r.Post("/rotate", c.handleRotateKey)
	return r
}

func (c *KMSController) handleGetBinding(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil || wsID == uuid.Nil {
		writeJSONError(w, r, http.StatusUnauthorized, "Organization context required", err)
		return
	}
	if c.store == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "KMS binding store unavailable", nil)
		return
	}
	b, gErr := c.store.GetBinding(r.Context(), wsID)
	if gErr != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "Failed reading KMS binding", gErr)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]any{"binding": b})
}

func (c *KMSController) handleUpsertBinding(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil || wsID == uuid.Nil {
		writeJSONError(w, r, http.StatusUnauthorized, "Organization context required", err)
		return
	}
	if c.store == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "KMS binding store unavailable", nil)
		return
	}
	var req struct {
		Provider string `json:"provider"`
		KeyURI   string `json:"keyUri"`
		Region   string `json:"region"`
		Endpoint string `json:"endpoint"`
		Active   bool   `json:"active"`
	}
	if decErr := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64*1024)).Decode(&req); decErr != nil {
		writeJSONError(w, r, http.StatusBadRequest, "Invalid KMS binding payload", decErr)
		return
	}
	prov := strings.ToLower(strings.TrimSpace(req.Provider))
	switch prov {
	case "aws_kms", "gcp_kms", "azure_kv", "vault_transit", "local_env":
	default:
		writeJSONError(w, r, http.StatusBadRequest, "Unsupported CMEK provider", nil)
		return
	}
	if strings.TrimSpace(req.KeyURI) == "" {
		writeJSONError(w, r, http.StatusBadRequest, "keyUri is required", nil)
		return
	}
	saved, sErr := c.store.UpsertBinding(r.Context(), kms.TenantKMSBinding{
		WorkspaceID: wsID,
		Provider:    prov,
		KeyURI:      strings.TrimSpace(req.KeyURI),
		Region:      strings.TrimSpace(req.Region),
		Endpoint:    strings.TrimSpace(req.Endpoint),
		Active:      req.Active,
	})
	if sErr != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "Failed persisting KMS binding", sErr)
		return
	}
	if c.router != nil {
		c.router.InvalidateWorkspace(wsID)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(saved)
}

func (c *KMSController) handleRotateKey(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil || wsID == uuid.Nil {
		writeJSONError(w, r, http.StatusUnauthorized, "Organization context required", err)
		return
	}
	if c.router == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "KMS router unavailable", nil)
		return
	}
	rotated, rotErr := c.router.RotateWorkspaceKey(r.Context(), wsID)
	if rotErr != nil {
		writeJSONError(w, r, http.StatusBadRequest, rotErr.Error(), rotErr)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(rotated)
}

// HandleVerifyAttestation validates an in-toto DSSE envelope against the active durable Ed25519 key.
func (c *KMSController) HandleVerifyAttestation(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil || wsID == uuid.Nil {
		writeJSONError(w, r, http.StatusUnauthorized, "Organization context required", err)
		return
	}
	if c.attestor == nil || c.attestor.PublicKey() == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "Provenance verifier unavailable", nil)
		return
	}
	var env intoto.DSSEEnvelope
	if decErr := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256*1024)).Decode(&env); decErr != nil {
		writeJSONError(w, r, http.StatusBadRequest, "Invalid DSSE envelope payload", decErr)
		return
	}
	if stmt, verErr := c.attestor.VerifyEnvelope(&env, c.attestor.PublicKey()); verErr == nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"verified":  true,
			"statement": stmt,
		})
		return
	}
	genStmt, genErr := c.attestor.VerifyGenericEnvelope(&env, c.attestor.PublicKey())
	if genErr != nil {
		writeJSONError(w, r, http.StatusUnprocessableEntity, genErr.Error(), genErr)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"verified":  true,
		"statement": genStmt,
	})
}
