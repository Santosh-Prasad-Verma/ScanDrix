package controllers

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/auth/mailer"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/storage"
	"github.com/scandrix/backend/pkg/models"
)

type fakeAvatarReferralRepo struct {
	avatar       *database.UserAvatarRecord
	avatarSaved  int
	avatarURLSet string
	referrals    []database.ReferralInviteRecord
	recentCount  int
}

func (f *fakeAvatarReferralRepo) GetUserByID(context.Context, uuid.UUID) (*database.UserRecord, error) {
	return nil, nil
}
func (f *fakeAvatarReferralRepo) GetUserByEmail(context.Context, string) (*database.UserRecord, error) {
	return nil, nil
}
func (f *fakeAvatarReferralRepo) UpdateUserStatus(context.Context, uuid.UUID, string) error {
	return nil
}
func (f *fakeAvatarReferralRepo) UpdateUserPassword(context.Context, string, string) error {
	return nil
}
func (f *fakeAvatarReferralRepo) SaveUserAvatar(_ context.Context, userID uuid.UUID, contentType string, data []byte) (string, error) {
	f.avatarSaved++
	f.avatar = &database.UserAvatarRecord{
		UserID:      userID,
		ContentType: contentType,
		ImageData:   data,
	}
	return "/api/v1/user/avatar/" + userID.String() + "?v=abc123", nil
}
func (f *fakeAvatarReferralRepo) GetUserAvatar(_ context.Context, userID uuid.UUID) (*database.UserAvatarRecord, error) {
	if f.avatar == nil || f.avatar.UserID != userID {
		return nil, http.ErrNoLocation
	}
	return f.avatar, nil
}
func (f *fakeAvatarReferralRepo) SaveUserAvatarURL(_ context.Context, _ uuid.UUID, avatarURL string) error {
	f.avatarURLSet = avatarURL
	f.avatar = nil
	return nil
}
func (f *fakeAvatarReferralRepo) DeleteUserAvatar(_ context.Context, userID uuid.UUID) error {
	f.avatarURLSet = ""
	if f.avatar != nil && f.avatar.UserID == userID {
		f.avatar = nil
	}
	return nil
}
func (f *fakeAvatarReferralRepo) RecordReferralInvite(_ context.Context, _ uuid.UUID, _ *uuid.UUID, code, email string) (*database.ReferralInviteRecord, error) {
	rec := database.ReferralInviteRecord{
		ID:           uuid.New(),
		ReferralCode: code,
		InviteeEmail: email,
		Status:       "sent",
		CreatedAt:    time.Now().UTC(),
	}
	f.referrals = append(f.referrals, rec)
	return &rec, nil
}
func (f *fakeAvatarReferralRepo) ListUserReferrals(context.Context, uuid.UUID) ([]database.ReferralInviteRecord, error) {
	return f.referrals, nil
}
func (f *fakeAvatarReferralRepo) CountRecentReferrals(context.Context, uuid.UUID, time.Duration) (int, error) {
	return f.recentCount, nil
}

func makeValidPNG(w, h int) []byte {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	img.Set(0, 0, color.RGBA{R: 255, G: 100, B: 50, A: 255})
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	return buf.Bytes()
}

func TestSanitizeAvatarImage_RejectsSVGAndScripts(t *testing.T) {
	svgPayload := []byte(`<svg xmlns="http://www.w3.org/2000/svg" onload="alert(1)"></svg>`)
	if _, err := SanitizeAvatarImage(svgPayload); err == nil {
		t.Fatal("expected SVG upload to be rejected")
	}
	if _, err := SanitizeAvatarImage([]byte("<html><script>alert(1)</script></html>")); err == nil {
		t.Fatal("expected HTML payload to be rejected")
	}
}

func TestSanitizeAvatarImage_ReencodesAndStripsMetadata(t *testing.T) {
	rawPNG := makeValidPNG(320, 320)
	// Append malicious trailing HTML payload (polyglot attempt)
	polyglot := append(append([]byte{}, rawPNG...), []byte(`<script>alert(1)</script>`)...)
	clean, err := SanitizeAvatarImage(polyglot)
	if err != nil {
		t.Fatalf("expected valid PNG to sanitize cleanly, got error: %v", err)
	}
	if bytes.Contains(clean, []byte("<script>")) {
		t.Fatal("expected trailing script payload to be stripped during re-encoding")
	}
	cfg, err := png.DecodeConfig(bytes.NewReader(clean))
	if err != nil {
		t.Fatalf("re-encoded avatar is not valid PNG: %v", err)
	}
	if cfg.Width != targetAvatarSize || cfg.Height != targetAvatarSize {
		t.Fatalf("expected %dx%d resized avatar, got %dx%d", targetAvatarSize, targetAvatarSize, cfg.Width, cfg.Height)
	}
}

func TestUserReferralInvite_ValidationRateLimitAndMailDispatch(t *testing.T) {
	repo := &fakeAvatarReferralRepo{}
	noop := mailer.NewNoopSender()
	ctrl := NewUserController(nil, repo).WithMailer(noop, "https://app.scandrix.dev")

	userID := uuid.New()
	wsID := uuid.New()
	ctxWithProfile := func(r *http.Request) *http.Request {
		ctx := auth.WithAccountContext(r.Context(), &models.AccountProfile{
			ID:          userID,
			WorkspaceID: wsID,
			Email:       "sender@scandrix.dev",
			DisplayName: "Alice Dev",
			Role:        models.RoleAdmin,
		})
		return r.WithContext(ctx)
	}

	// Self referral blocked
	selfReq := ctxWithProfile(httptest.NewRequest(http.MethodPost, "/referral/invite", strings.NewReader(`{"email":"sender@scandrix.dev"}`)))
	wSelf := httptest.NewRecorder()
	ctrl.handleSendReferralInvite(wSelf, selfReq)
	if wSelf.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on self referral, got %d", wSelf.Code)
	}

	// Valid referral succeeds & dispatches email
	okReq := ctxWithProfile(httptest.NewRequest(http.MethodPost, "/referral/invite", strings.NewReader(`{"email":"friend@acme.dev"}`)))
	wOK := httptest.NewRecorder()
	ctrl.handleSendReferralInvite(wOK, okReq)
	if wOK.Code != http.StatusOK {
		t.Fatalf("expected 200 on valid referral invite, got %d: %s", wOK.Code, wOK.Body.String())
	}
	if noop.LastRecipient != "friend@acme.dev" {
		t.Fatalf("expected mailer recipient friend@acme.dev, got %q", noop.LastRecipient)
	}

	var resp map[string]any
	if err := json.Unmarshal(wOK.Body.Bytes(), &resp); err != nil || resp["sent"] != true {
		t.Fatalf("unexpected response payload: %s", wOK.Body.String())
	}

	// Rate-limited user rejected with 429
	repo.recentCount = maxReferralsPerHour
	rateReq := ctxWithProfile(httptest.NewRequest(http.MethodPost, "/referral/invite", strings.NewReader(`{"email":"other@acme.dev"}`)))
	wRate := httptest.NewRecorder()
	ctrl.handleSendReferralInvite(wRate, rateReq)
	if wRate.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 on hourly referral cap, got %d", wRate.Code)
	}
}

type fakeSupabaseAvatarStore struct {
	objects map[string][]byte
	uploads int
	deletes int
}

func (s *fakeSupabaseAvatarStore) UploadArtifact(_ context.Context, bucketID, fileID, _ string, data io.Reader) (string, error) {
	s.uploads++
	raw, err := io.ReadAll(data)
	if err != nil {
		return "", err
	}
	s.objects[bucketID+"/"+fileID] = raw
	return fileID, nil
}

func (s *fakeSupabaseAvatarStore) DownloadArtifact(_ context.Context, bucketID, fileID string) ([]byte, error) {
	raw, ok := s.objects[bucketID+"/"+fileID]
	if !ok {
		return nil, http.ErrMissingFile
	}
	return raw, nil
}

func (s *fakeSupabaseAvatarStore) DeleteArtifact(_ context.Context, bucketID, fileID string) error {
	s.deletes++
	delete(s.objects, bucketID+"/"+fileID)
	return nil
}

func TestUserAvatar_UsesSupabaseStorageWithLegacyDBFallback(t *testing.T) {
	repo := &fakeAvatarReferralRepo{}
	objStore := &fakeSupabaseAvatarStore{objects: make(map[string][]byte)}
	ctrl := NewUserController(nil, repo).WithAvatarStorage(objStore, "user-avatars")

	userID := uuid.New()
	wsID := uuid.New()
	withAuth := func(r *http.Request) *http.Request {
		ctx := auth.WithAccountContext(r.Context(), &models.AccountProfile{
			ID:          userID,
			WorkspaceID: wsID,
			Email:       "avatar@scandrix.dev",
			DisplayName: "Avatar Tester",
			Role:        models.RoleMember,
		})
		return r.WithContext(ctx)
	}

	// 1. Legacy Postgres avatar row serves cleanly as fallback when absent in Supabase Storage.
	legacyID := uuid.New()
	repo.avatar = &database.UserAvatarRecord{UserID: legacyID, ContentType: "image/png", ImageData: []byte("legacy-png")}
	reqLegacy := httptest.NewRequest(http.MethodGet, "/avatar/"+legacyID.String(), nil)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("userId", legacyID.String())
	reqLegacy = reqLegacy.WithContext(context.WithValue(reqLegacy.Context(), chi.RouteCtxKey, rctx))
	wLegacy := httptest.NewRecorder()
	ctrl.handleGetAvatar(wLegacy, reqLegacy)
	if wLegacy.Code != http.StatusOK || wLegacy.Body.String() != "legacy-png" {
		t.Fatalf("expected legacy DB avatar fallback 200 'legacy-png', got %d %q", wLegacy.Code, wLegacy.Body.String())
	}

	// 2. Upload stores sanitized PNG strictly in Supabase Storage (NOT Postgres BYTEA).
	rawPNG := makeValidPNG(200, 200)
	upReq := withAuth(httptest.NewRequest(http.MethodPost, "/avatar", bytes.NewReader(rawPNG)))
	wUp := httptest.NewRecorder()
	ctrl.handleUploadAvatar(wUp, upReq)
	if wUp.Code != http.StatusOK {
		t.Fatalf("expected 200 upload, got %d: %s", wUp.Code, wUp.Body.String())
	}
	if objStore.uploads != 1 || repo.avatarSaved != 0 {
		t.Fatalf("expected upload strictly to Supabase object store (uploads=%d, dbBytesSaved=%d)", objStore.uploads, repo.avatarSaved)
	}
	if _, ok := objStore.objects["user-avatars/"+userID.String()+".png"]; !ok {
		t.Fatalf("expected object key %s in user-avatars bucket", userID.String()+".png")
	}
	if !strings.HasPrefix(repo.avatarURLSet, "/api/v1/user/avatar/"+userID.String()) {
		t.Fatalf("expected avatar URL persisted in DB metadata, got %q", repo.avatarURLSet)
	}

	// 3. Get serves PNG from Supabase Storage.
	getReq := httptest.NewRequest(http.MethodGet, "/avatar/"+userID.String(), nil)
	rctx2 := chi.NewRouteContext()
	rctx2.URLParams.Add("userId", userID.String())
	getReq = getReq.WithContext(context.WithValue(getReq.Context(), chi.RouteCtxKey, rctx2))
	wGet := httptest.NewRecorder()
	ctrl.handleGetAvatar(wGet, getReq)
	if wGet.Code != http.StatusOK || wGet.Header().Get("Content-Type") != "image/png" {
		t.Fatalf("expected 200 image/png from Supabase Storage, got %d %q", wGet.Code, wGet.Header().Get("Content-Type"))
	}

	// 4. Delete removes object from Supabase Storage and clears DB metadata.
	delReq := withAuth(httptest.NewRequest(http.MethodDelete, "/avatar", nil))
	wDel := httptest.NewRecorder()
	ctrl.handleDeleteAvatar(wDel, delReq)
	if wDel.Code != http.StatusOK || objStore.deletes != 1 {
		t.Fatalf("expected delete from Supabase Storage + DB, code=%d deletes=%d", wDel.Code, objStore.deletes)
	}
	if _, ok := objStore.objects["user-avatars/"+userID.String()+".png"]; ok {
		t.Fatal("expected Supabase avatar object removed after delete")
	}

	// 5. Typed nil driver falls back cleanly to Postgres repository without panicking.
	var typedNil *storage.SupabaseStorageDriver
	ctrlFallback := NewUserController(nil, repo).WithAvatarStorage(typedNil, "")
	if ctrlFallback.avatarStore != nil {
		t.Fatal("expected typed nil AvatarObjectStore to normalize to nil")
	}
}
