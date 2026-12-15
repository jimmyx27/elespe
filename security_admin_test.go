package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// withIsolatedTestRuntime saves/restores package globals and tears down spawned Hub/Angel/Demon managers cleanly.
func withIsolatedTestRuntime(t *testing.T) (*localStore, *Hub, *AngelManager, *DemonManager) {
	t.Helper()
	if err := loadTranslationsAndGuides(); err != nil {
		t.Fatalf("loadTranslationsAndGuides: %v", err)
	}
	ls, err := newLocalStore(filepath.Join(t.TempDir(), "data.json"))
	if err != nil {
		t.Fatalf("newLocalStore: %v", err)
	}

	prevStore := store
	prevHub := globalHub
	prevAM := getGlobalAngelManager()
	prevDM := getGlobalDemonManager()
	prevAdmin := getGlobalAdmin()
	prevBal := GetDemonSyncBalance()

	h := newHub()
	go h.run()
	am := newAngelManager(ls, h)
	dm := newDemonManager(ls, h)

	store = ls
	globalHub = h
	setGlobalAngelManager(am)
	setGlobalDemonManager(dm)
	setGlobalAdmin(nil)

	t.Cleanup(func() {
		am.StopGlobalAngel()
		dm.Stop()
		h.Stop()
		store = prevStore
		globalHub = prevHub
		setGlobalAngelManager(prevAM)
		setGlobalDemonManager(prevDM)
		setGlobalAdmin(prevAdmin)
		SetDemonSyncBalance(prevBal)
	})

	return ls, h, am, dm
}

func TestCryptoAuthTokensAndInputSanitizers(t *testing.T) {
	// 1. Password validation & bcrypt verification
	if _, err := hashPassword("short7!"); err == nil {
		t.Errorf("Expected <8 char password to fail")
	}
	if _, err := hashPassword(strings.Repeat("a", 73)); err == nil {
		t.Errorf("Expected >72 byte password to fail")
	}
	maxValid := strings.Repeat("A", 72)
	h72, err := hashPassword(maxValid)
	if err != nil {
		t.Fatalf("Expected 72-byte password to succeed: %v", err)
	}
	if !verifyStoredPassword(h72, maxValid) {
		t.Errorf("Expected bcrypt password verification to succeed")
	}
	if verifyStoredPassword(h72, "wrong-password") {
		t.Errorf("Expected wrong password to fail verification")
	}
	if needsPasswordUpgrade(h72) {
		t.Errorf("Expected fresh bcrypt hash not to need upgrade")
	}

	// Legacy v1 & v2 verification and upgrade detection
	legacyV1 := legacyPrehashV1("oldpass123")
	if !verifyStoredPassword(legacyV1, "oldpass123") || !needsPasswordUpgrade(legacyV1) {
		t.Errorf("Expected legacy v1 password to verify and flag for upgrade")
	}
	legacyV2 := deriveLegacyV2Hash("deadbeef", legacyV1)
	if !verifyStoredPassword(legacyV2, "oldpass123") || !needsPasswordUpgrade(legacyV2) {
		t.Errorf("Expected legacy v2 password to verify and flag for upgrade")
	}

	// 2. Auth token signing, tampering, UID binding, and revocation
	tok := signAuthToken("acc_alice")
	if !verifyAuthToken("acc_alice", tok) {
		t.Fatalf("Expected freshly signed v1 token to verify")
	}
	if verifyAuthToken("acc_bob", tok) {
		t.Errorf("Token signed for acc_alice must NOT verify for acc_bob")
	}
	if verifyAuthToken("acc_alice", tok+"tampered") {
		t.Errorf("Tampered token signature must NOT verify")
	}
	if verifyAuthToken("acc_alice", "") {
		t.Errorf("Empty token must NOT verify")
	}
	revokeAuthToken(tok)
	if verifyAuthToken("acc_alice", tok) {
		t.Errorf("Revoked token must NOT verify")
	}

	// 3. UID, display name, hex color, and rune truncation sanitizers
	validUIDs := []string{"user_123", "acc_david-9", "Guest_ABC"}
	for _, u := range validUIDs {
		if !isValidClientUID(u) {
			t.Errorf("Expected valid UID %q", u)
		}
	}
	invalidUIDs := []string{"", "bad|pipe", "angel-michael", "demon-imp", "wild-1", "has space", strings.Repeat("x", 81)}
	for _, u := range invalidUIDs {
		if isValidClientUID(u) {
			t.Errorf("Expected invalid UID %q to be rejected", u)
		}
	}

	if got := sanitizeDisplayName("  \x00Hello\x07 World  "); got != "Hello World" {
		t.Errorf("Expected control chars stripped, got %q", got)
	}
	longEmoji := strings.Repeat("🔥", 50)
	if got := sanitizeDisplayName(longEmoji); len([]rune(got)) != 40 {
		t.Errorf("Expected 40-rune cap for multi-byte displayName, got %d runes", len([]rune(got)))
	}
	if got := truncateRunes("ÁÉÍÓÚ🔥✨", 6); got != "ÁÉÍÓÚ🔥" {
		t.Errorf("Expected rune-safe truncation, got %q", got)
	}
	if got := sanitizeHexColor("#abc"); got != "#abc" {
		t.Errorf("Expected #abc valid, got %q", got)
	}
	if got := sanitizeHexColor("red; background:url(x)"); got != "#6366f1" {
		t.Errorf("Expected CSS injection color to fall back to #6366f1, got %q", got)
	}
}

func TestAdminSessionLifecyclePasswordRotationModerationAndLockFreeLogin(t *testing.T) {
	ls, _, _, dm := withIsolatedTestRuntime(t)
	ctx := context.Background()

	// Seed a short ADMIN_PASSWORD (<12 chars) and verify admin console STILL initializes a usable fallback password
	t.Setenv("ADMIN_USERNAME", "ops_admin")
	t.Setenv("ADMIN_PASSWORD", "tooshort")
	shortDir := t.TempDir()
	mgrShort := initAdminSystem(shortDir)
	mgrShort.mu.RLock()
	hasFallbackHash := mgrShort.passwordHash != ""
	mgrShort.mu.RUnlock()
	if !hasFallbackHash {
		t.Fatalf("Expected short ADMIN_PASSWORD not to leave admin locked out with empty passwordHash")
	}

	// Now initialize with a valid >=12 char password
	t.Setenv("ADMIN_USERNAME", "ops_admin")
	t.Setenv("ADMIN_PASSWORD", "InitialAdminPass123!")
	adminDir := t.TempDir()
	mgr := initAdminSystem(adminDir)

	mux := http.NewServeMux()
	registerAdminRoutes(mux)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	// 1. Unauthenticated /api/admin/session returns authenticated=false
	resp, err := http.Get(srv.URL + "/api/admin/session")
	if err != nil {
		t.Fatal(err)
	}
	var sessStatus map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&sessStatus)
	resp.Body.Close()
	if sessStatus["authenticated"] != false {
		t.Fatalf("Expected unauthenticated session status false, got %+v", sessStatus)
	}

	// 2. Oversized login body (>1MB) must be rejected cleanly via MaxBytesReader
	hugeBody := strings.NewReader(`{"username":"ops_admin","password":"` + strings.Repeat("x", (1<<20)+100) + `"}`)
	hugeResp, err := http.Post(srv.URL+"/api/admin/login", "application/json", hugeBody)
	if err != nil {
		t.Fatal(err)
	}
	hugeResp.Body.Close()
	if hugeResp.StatusCode != http.StatusBadRequest {
		t.Errorf("Expected 400 Bad Request for oversized login body, got %d", hugeResp.StatusCode)
	}

	// 3. Login from two separate sessions to test credential rotation & session revocation
	doLogin := func(user, pass string) (*http.Cookie, string, int) {
		t.Helper()
		body := fmt.Sprintf(`{"username":%q,"password":%q}`, user, pass)
		r, err := http.Post(srv.URL+"/api/admin/login", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer r.Body.Close()
		var out struct {
			Authenticated bool   `json:"authenticated"`
			CSRFToken     string `json:"csrf_token"`
		}
		_ = json.NewDecoder(r.Body).Decode(&out)
		var ck *http.Cookie
		for _, c := range r.Cookies() {
			if c.Name == adminCookieName {
				ck = c
				break
			}
		}
		return ck, out.CSRFToken, r.StatusCode
	}

	cookie1, csrf1, code1 := doLogin("ops_admin", "InitialAdminPass123!")
	if code1 != http.StatusOK || cookie1 == nil || csrf1 == "" {
		t.Fatalf("Session 1 login failed: code=%d cookie=%v csrf=%q", code1, cookie1, csrf1)
	}
	cookie2, csrf2, code2 := doLogin("ops_admin", "InitialAdminPass123!")
	if code2 != http.StatusOK || cookie2 == nil || csrf2 == "" {
		t.Fatalf("Session 2 login failed: code=%d", code2)
	}

	// Authenticated /api/admin/session returns true
	sReq, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/admin/session", nil)
	sReq.AddCookie(cookie1)
	sResp, err := http.DefaultClient.Do(sReq)
	if err != nil {
		t.Fatal(err)
	}
	var sData map[string]any
	_ = json.NewDecoder(sResp.Body).Decode(&sData)
	sResp.Body.Close()
	if sData["authenticated"] != true || sData["username"] != "ops_admin" {
		t.Fatalf("Expected authenticated session for ops_admin, got %+v", sData)
	}

	// 4. Lock-free bcrypt check: calling GetOptions() concurrently during failed logins must stay fast
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 3; i++ {
			req, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/admin/login", strings.NewReader(`{"username":"ops_admin","password":"wrong-password-attempt"}`))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Forwarded-For", fmt.Sprintf("203.0.113.%d", i+1))
			r, err := http.DefaultClient.Do(req)
			if err == nil {
				r.Body.Close()
			}
		}
	}()
	maxReadWait := time.Duration(0)
	go func() {
		defer wg.Done()
		for i := 0; i < 50; i++ {
			start := time.Now()
			_ = mgr.GetOptions()
			if d := time.Since(start); d > maxReadWait {
				maxReadWait = d
			}
			time.Sleep(2 * time.Millisecond)
		}
	}()
	wg.Wait()
	if maxReadWait > 50*time.Millisecond {
		t.Errorf("Expected GetOptions() not to block on bcrypt login, max wait=%v", maxReadWait)
	}

	// 5. Password rotation: reject <12 chars, reject wrong current password, then rotate & verify session 2 revoked
	postAdmin := func(path, payload string, ck *http.Cookie, csrf string) *http.Response {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, srv.URL+path, strings.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		if ck != nil {
			req.AddCookie(ck)
		}
		if csrf != "" {
			req.Header.Set("X-CSRF-Token", csrf)
		}
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}

	rShort := postAdmin("/api/admin/security/password", `{"current_password":"InitialAdminPass123!","new_password":"short"}`, cookie1, csrf1)
	rShort.Body.Close()
	if rShort.StatusCode != http.StatusBadRequest {
		t.Errorf("Expected 400 for <12 char new password, got %d", rShort.StatusCode)
	}

	rWrong := postAdmin("/api/admin/security/password", `{"current_password":"NotTheCurrentPassword","new_password":"RotatedPassword123!"}`, cookie1, csrf1)
	rWrong.Body.Close()
	if rWrong.StatusCode != http.StatusForbidden {
		t.Errorf("Expected 403 for wrong current password, got %d", rWrong.StatusCode)
	}

	rRotate := postAdmin("/api/admin/security/password", `{"current_password":"InitialAdminPass123!","new_username":"ops_admin","new_password":"RotatedPassword123!"}`, cookie1, csrf1)
	rRotate.Body.Close()
	if rRotate.StatusCode != http.StatusOK {
		t.Fatalf("Expected 200 rotating password, got %d", rRotate.StatusCode)
	}

	// Session 2 must be revoked after session 1 rotated credentials
	s2Req, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/admin/session", nil)
	s2Req.AddCookie(cookie2)
	s2Resp, _ := http.DefaultClient.Do(s2Req)
	var s2Data map[string]any
	_ = json.NewDecoder(s2Resp.Body).Decode(&s2Data)
	s2Resp.Body.Close()
	if s2Data["authenticated"] != false {
		t.Errorf("Expected other admin session to be revoked after password rotation, got %+v", s2Data)
	}

	// 6. Moderation & User Update actions: omitting demons_defeated must NOT wipe existing DemonsDefeated!
	_ = ls.EnsureUser(ctx, "user_mod_target")
	targetSanc, _ := ls.GetCustomizations(ctx, "user_mod_target")
	targetSanc.DemonsDefeated = 9
	targetSanc.TrackerUnlocked = true
	targetSanc.SummonTokens = 4
	_ = ls.SaveCustomizations(ctx, "user_mod_target", *targetSanc)

	rUpdate := postAdmin("/api/admin/action", `{"action":"update_user","uid":"user_mod_target","guardian_level":12}`, cookie1, csrf1)
	rUpdate.Body.Close()
	if rUpdate.StatusCode != http.StatusOK {
		t.Fatalf("Expected 200 on update_user, got %d", rUpdate.StatusCode)
	}
	afterSanc, _ := ls.GetCustomizations(ctx, "user_mod_target")
	if afterSanc.GuardianLevel != 12 || afterSanc.DemonsDefeated != 9 || !afterSanc.TrackerUnlocked || afterSanc.SummonTokens != 4 {
		t.Errorf("Partial update_user corrupted fields: got %+v", afterSanc)
	}

	// Seed comment & chat, then delete via admin actions
	cmt, err := ls.AddVerseComment(ctx, VerseComment{UID: "user_mod_target", Translation: "kjv", BookName: "Genesis", Chapter: 1, Verse: 1, Content: "Moderated comment"})
	if err != nil {
		t.Fatal(err)
	}
	_ = ls.FlagVerseComment(ctx, cmt.ID)
	rUnflag := postAdmin("/api/admin/action", fmt.Sprintf(`{"action":"unflag_comment","comment_id":%d}`, cmt.ID), cookie1, csrf1)
	rUnflag.Body.Close()
	if rUnflag.StatusCode != http.StatusOK {
		t.Errorf("Expected 200 unflag_comment, got %d", rUnflag.StatusCode)
	}
	rDelCmt := postAdmin("/api/admin/action", fmt.Sprintf(`{"action":"delete_comment","comment_id":%d}`, cmt.ID), cookie1, csrf1)
	rDelCmt.Body.Close()
	if rDelCmt.StatusCode != http.StatusOK {
		t.Errorf("Expected 200 delete_comment, got %d", rDelCmt.StatusCode)
	}
	remCmts, _ := ls.GetVerseComments(ctx, "kjv", "Genesis", 1, 1, "user_mod_target")
	if len(remCmts) != 0 {
		t.Errorf("Expected comment deleted, found %d", len(remCmts))
	}

	_ = ls.AddChatMessage(ctx, ChatMessage{UID: "user_mod_target", Channel: "global", Content: "Spam message"})
	chats, _ := ls.GetRecentChat(ctx, "global", 10)
	if len(chats) == 0 {
		t.Fatalf("Expected chat message persisted")
	}
	rDelChat := postAdmin("/api/admin/action", fmt.Sprintf(`{"action":"delete_chat","chat_id":%d}`, chats[0].ID), cookie1, csrf1)
	rDelChat.Body.Close()
	if rDelChat.StatusCode != http.StatusOK {
		t.Errorf("Expected 200 delete_chat, got %d", rDelChat.StatusCode)
	}

	// Live demon admin actions: evolve_demons, slay_all_demons, reset_demons, broadcast_announcement
	for _, payload := range []string{
		`{"action":"evolve_demons"}`,
		`{"action":"broadcast_announcement","message":"Server maintenance in 5 minutes"}`,
		`{"action":"slay_all_demons"}`,
	} {
		r := postAdmin("/api/admin/action", payload, cookie1, csrf1)
		r.Body.Close()
		if r.StatusCode != http.StatusOK {
			t.Errorf("Expected 200 for %s, got %d", payload, r.StatusCode)
		}
	}
	if len(dm.GetWildDemons()) != 0 {
		t.Errorf("Expected 0 wild demons after slay_all_demons, got %d", len(dm.GetWildDemons()))
	}
	rReset := postAdmin("/api/admin/action", `{"action":"reset_demons"}`, cookie1, csrf1)
	rReset.Body.Close()
	if rReset.StatusCode != http.StatusOK {
		t.Errorf("Expected 200 for reset_demons, got %d", rReset.StatusCode)
	}
	if len(dm.GetWildDemons()) == 0 {
		t.Errorf("Expected default wild demons restored after reset_demons")
	}

	// 7. Logout enforcement: GET rejected (405), POST without CSRF rejected (401), POST with CSRF succeeds and invalidates session
	getLogout, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/admin/logout", nil)
	getLogout.AddCookie(cookie1)
	rGetLogout, _ := http.DefaultClient.Do(getLogout)
	rGetLogout.Body.Close()
	if rGetLogout.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("Expected 405 on GET /api/admin/logout, got %d", rGetLogout.StatusCode)
	}

	rNoCsrfLogout := postAdmin("/api/admin/logout", `{}`, cookie1, "")
	rNoCsrfLogout.Body.Close()
	if rNoCsrfLogout.StatusCode != http.StatusUnauthorized {
		t.Errorf("Expected 401 on logout without CSRF token, got %d", rNoCsrfLogout.StatusCode)
	}

	rLogout := postAdmin("/api/admin/logout", `{}`, cookie1, csrf1)
	rLogout.Body.Close()
	if rLogout.StatusCode != http.StatusOK {
		t.Fatalf("Expected 200 on authenticated POST logout, got %d", rLogout.StatusCode)
	}

	// Session 1 must now be unauthenticated
	sAfterReq, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/admin/session", nil)
	sAfterReq.AddCookie(cookie1)
	sAfterResp, _ := http.DefaultClient.Do(sAfterReq)
	var sAfter map[string]any
	_ = json.NewDecoder(sAfterResp.Body).Decode(&sAfter)
	sAfterResp.Body.Close()
	if sAfter["authenticated"] != false {
		t.Errorf("Expected session to be invalidated after logout, got %+v", sAfter)
	}
}
