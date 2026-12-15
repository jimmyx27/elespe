package main

import (
	"context"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func dialTestWS(t *testing.T, srv *httptest.Server, query string) *websocket.Conn {
	t.Helper()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + query
	c, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("WS dial %s failed: %v", query, err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func readWSUntil(t *testing.T, c *websocket.Conn, timeout time.Duration, wantTypes ...string) (Message, error) {
	t.Helper()
	_ = c.SetReadDeadline(time.Now().Add(timeout))
	for {
		var m Message
		if err := c.ReadJSON(&m); err != nil {
			return m, err
		}
		for _, w := range wantTypes {
			if m.Type == w {
				return m, nil
			}
		}
	}
}

func TestMultiClientHubPresenceChatCommentsAndSpectator(t *testing.T) {
	ls, h, _, _ := withIsolatedTestRuntime(t)
	ctx := context.Background()

	// Initialize admin with Chat/Comments enabled initially
	t.Setenv("ADMIN_PASSWORD", "HubTestAdminPass123!")
	adm := initAdminSystem(t.TempDir())

	srv := httptest.NewServer(http.HandlerFunc(handleWebSocket))
	defer srv.Close()

	// Pre-complete Genesis intro for both users so they land directly on Genesis 1:1
	for _, u := range []string{"hub_peer_a", "hub_peer_b"} {
		_ = ls.UpdateBookProgress(ctx, u, "kjv", "Genesis", &BookProgress{
			CurrentVerse:   0,
			TotalVerses:    1533,
			IntroCompleted: true,
		})
	}
	tokA := signAuthToken("hub_peer_a")
	tokB := signAuthToken("hub_peer_b")

	cA := dialTestWS(t, srv, "?uid=hub_peer_a&trans=kjv&token="+tokA)
	cB := dialTestWS(t, srv, "?uid=hub_peer_b&trans=kjv&token="+tokB)
	if _, err := readWSUntil(t, cA, 3*time.Second, "books"); err != nil {
		t.Fatalf("peer A init: %v", err)
	}
	if _, err := readWSUntil(t, cB, 3*time.Second, "books"); err != nil {
		t.Fatalf("peer B init: %v", err)
	}

	if h.ClientCount() < 2 {
		t.Errorf("Expected Hub ClientCount >= 2, got %d", h.ClientCount())
	}

	// 1. Both select Genesis -> both are on Genesis 1:1; peer A gets typers_on_verse >= 2
	_ = cA.WriteJSON(Message{Type: "select_book", Content: "Genesis"})
	if _, err := readWSUntil(t, cA, 3*time.Second, "verse"); err != nil {
		t.Fatalf("peer A select_book: %v", err)
	}
	_ = cB.WriteJSON(Message{Type: "select_book", Content: "Genesis"})
	if _, err := readWSUntil(t, cB, 3*time.Second, "verse"); err != nil {
		t.Fatalf("peer B select_book: %v", err)
	}

	// 2. Peer A sends presence_cursor -> Peer B receives ghost_cursor!
	_ = cA.WriteJSON(Message{Type: "presence_cursor", CharIndex: 12, WPM: 75})
	ghostMsg, err := readWSUntil(t, cB, 3*time.Second, "ghost_cursor")
	if err != nil || ghostMsg.Ghost == nil || ghostMsg.Ghost.UID != "hub_peer_a" || ghostMsg.Ghost.CharIndex != 12 {
		t.Errorf("Expected peer B to receive peer A ghost_cursor at char 12, got %+v (err %v)", ghostMsg, err)
	}

	// Verify Hub.GetActivePlayerOnVerse sees active non-spectator player
	if idx, wpm, ok := h.GetActivePlayerOnVerse("kjv", "Genesis", 1, 1); !ok || idx < 0 || wpm < 0 {
		t.Errorf("Expected active player on Genesis 1:1, got idx=%d wpm=%d ok=%v", idx, wpm, ok)
	}

	// 3. Toggle spectator on peer A -> receives spectator_state "true"
	_ = cA.WriteJSON(Message{Type: "toggle_spectator"})
	specMsg, err := readWSUntil(t, cA, 3*time.Second, "spectator_state")
	if err != nil || specMsg.Content != "true" {
		t.Errorf("Expected spectator_state=true, got %+v (err %v)", specMsg, err)
	}

	// 4. Update profile on peer A (preserves color if omitted; updates display name)
	_ = cA.WriteJSON(Message{Type: "update_profile", Content: "Brother Alpha", Color: "#22c55e"})
	prof1, err := readWSUntil(t, cA, 3*time.Second, "profile_updated")
	if err != nil || prof1.Account == nil || prof1.Account.DisplayName != "Brother Alpha" || prof1.Account.AvatarColor != "#22c55e" {
		t.Fatalf("Unexpected profile_updated: %+v (err %v)", prof1, err)
	}
	_ = cA.WriteJSON(Message{Type: "update_profile", Content: "Brother Alpha II"})
	prof2, err := readWSUntil(t, cA, 3*time.Second, "profile_updated")
	if err != nil || prof2.Account == nil || prof2.Account.AvatarColor != "#22c55e" {
		t.Errorf("Expected omitted color on update_profile to preserve #22c55e, got %+v (err %v)", prof2, err)
	}

	// 5. Fellowship Chat: peer A posts global chat -> peer B receives chat_message; get_chat returns history
	_ = cA.WriteJSON(Message{Type: "chat_message", Channel: "global", Content: "Grace and peace!"})
	chatBroadcast, err := readWSUntil(t, cB, 3*time.Second, "chat_message")
	if err != nil || chatBroadcast.ChatMessage == nil || chatBroadcast.ChatMessage.Content != "Grace and peace!" {
		t.Errorf("Expected peer B to receive broadcast chat_message, got %+v (err %v)", chatBroadcast, err)
	}
	_ = cB.WriteJSON(Message{Type: "get_chat", Channel: "global"})
	chatHist, err := readWSUntil(t, cB, 3*time.Second, "chat_history")
	if err != nil || len(chatHist.ChatHistory) == 0 {
		t.Errorf("Expected non-empty chat_history, got %+v (err %v)", chatHist, err)
	}

	// Admin disables ChatEnabled -> server rejects chat_message with "wrong"
	adm.mu.Lock()
	adm.options.ChatEnabled = false
	adm.mu.Unlock()
	_ = cA.WriteJSON(Message{Type: "chat_message", Channel: "global", Content: "Blocked chat"})
	wrongChat, err := readWSUntil(t, cA, 3*time.Second, "wrong")
	if err != nil || !strings.Contains(strings.ToLower(wrongChat.Content), "disabled") {
		t.Errorf("Expected chat_message rejection when ChatEnabled=false, got %+v (err %v)", wrongChat, err)
	}

	// 6. Comments: public comment broadcasts to peer B, private comment stays isolated; react allowlist + flag
	_ = cA.WriteJSON(Message{
		Type:    "add_comment",
		Book:    "Genesis",
		Verse:   &Verse{Chapter: 1, Verse: 1},
		Content: "Public reflection on Genesis 1:1",
	})
	ackPub, err := readWSUntil(t, cA, 3*time.Second, "comment_added_ack")
	if err != nil || ackPub.Comment == nil {
		t.Fatalf("Expected comment_added_ack, got %+v (err %v)", ackPub, err)
	}
	pubBcast, err := readWSUntil(t, cB, 3*time.Second, "comment_added")
	if err != nil || pubBcast.Comment == nil || pubBcast.Comment.ID != ackPub.Comment.ID {
		t.Errorf("Expected peer B to receive public comment_added broadcast, got %+v (err %v)", pubBcast, err)
	}

	// Valid reaction succeeds; invalid reaction is silently ignored
	_ = cB.WriteJSON(Message{Type: "react_comment", CommentID: ackPub.Comment.ID, Reaction: "amen"})
	reactAck, err := readWSUntil(t, cB, 3*time.Second, "reaction_ack")
	if err != nil || reactAck.Reaction != "amen" {
		t.Errorf("Expected reaction_ack=amen, got %+v (err %v)", reactAck, err)
	}
	_ = cB.WriteJSON(Message{Type: "react_comment", CommentID: ackPub.Comment.ID, Reaction: "evil_key_injection"})
	_ = cB.WriteJSON(Message{Type: "flag_comment", CommentID: ackPub.Comment.ID})
	flagAck, err := readWSUntil(t, cB, 3*time.Second, "flag_ack")
	if err != nil || flagAck.CommentID != ackPub.Comment.ID {
		t.Errorf("Expected flag_ack for comment %d, got %+v (err %v)", ackPub.Comment.ID, flagAck, err)
	}

	// Private comment must NOT appear in peer B's get_comments
	_ = cA.WriteJSON(Message{
		Type:      "add_comment",
		Book:      "Genesis",
		Verse:     &Verse{Chapter: 1, Verse: 1},
		Content:   "Private prayer journal",
		IsPrivate: true,
	})
	if _, err := readWSUntil(t, cA, 3*time.Second, "comment_added_ack"); err != nil {
		t.Fatalf("Private comment ack failed: %v", err)
	}
	_ = cB.WriteJSON(Message{Type: "get_comments", Book: "Genesis", Verse: &Verse{Chapter: 1, Verse: 1}})
	cmtsB, err := readWSUntil(t, cB, 3*time.Second, "verse_comments")
	if err != nil {
		t.Fatalf("get_comments failed: %v", err)
	}
	for _, c := range cmtsB.Comments {
		if c.IsPrivate {
			t.Errorf("Private comment leaked to another user: %+v", c)
		}
	}

	// Admin disables CommentsEnabled -> server rejects add_comment
	adm.mu.Lock()
	adm.options.CommentsEnabled = false
	adm.mu.Unlock()
	_ = cA.WriteJSON(Message{Type: "add_comment", Book: "Genesis", Verse: &Verse{Chapter: 1, Verse: 1}, Content: "Blocked comment"})
	wrongCmt, err := readWSUntil(t, cA, 3*time.Second, "wrong")
	if err != nil || !strings.Contains(strings.ToLower(wrongCmt.Content), "disabled") {
		t.Errorf("Expected add_comment rejection when CommentsEnabled=false, got %+v (err %v)", wrongCmt, err)
	}

	// 7. Peer B moves away -> peer A receives updated typers_on_verse=1
	_ = cB.WriteJSON(Message{Type: "select_book", Content: "Exodus"})
	typersMsg, err := readWSUntil(t, cA, 3*time.Second, "typers_on_verse")
	if err != nil || typersMsg.TypersCount != 1 {
		t.Errorf("Expected departed verse typers_on_verse=1 for peer A, got %+v (err %v)", typersMsg, err)
	}
}

func TestWebSocketGameplayEndpointsTranslationsOfflineSyncAndCombatGuards(t *testing.T) {
	ls, _, am, dm := withIsolatedTestRuntime(t)
	am.StartGlobalAngel("michael")
	ctx := context.Background()

	srv := httptest.NewServer(http.HandlerFunc(handleWebSocket))
	defer srv.Close()

	c := dialTestWS(t, srv, "?uid=ws_gameplay_user&trans=kjv")
	if _, err := readWSUntil(t, c, 3*time.Second, "books"); err != nil {
		t.Fatalf("init failed: %v", err)
	}

	// 1. select_translation -> ESV must return English book guide (NOT Spanish!)
	_ = c.WriteJSON(Message{Type: "select_translation", Content: "esv"})
	if _, err := readWSUntil(t, c, 3*time.Second, "books"); err != nil {
		t.Fatalf("select_translation esv failed: %v", err)
	}
	_ = c.WriteJSON(Message{Type: "select_book", Content: "Genesis"})
	introESV, err := readWSUntil(t, c, 3*time.Second, "intro")
	if err != nil || introESV.Guide == nil {
		t.Fatalf("Expected ESV Genesis intro, got %+v (err %v)", introESV, err)
	}
	if introESV.Guide.Name == "Génesis" {
		t.Errorf("ESV received Spanish book guide: %+v", introESV.Guide)
	}

	// Switch to RVR1909 -> must receive Spanish guide
	_ = c.WriteJSON(Message{Type: "select_translation", Content: "rvr1909"})
	introES, err := readWSUntil(t, c, 3*time.Second, "intro")
	if err != nil || introES.Guide == nil || introES.Guide.Name != "Génesis" {
		t.Errorf("Expected RVR1909 to receive Spanish Genesis guide, got %+v (err %v)", introES, err)
	}

	// Switch back to KJV
	_ = c.WriteJSON(Message{Type: "select_translation", Content: "kjv"})
	if _, err := readWSUntil(t, c, 3*time.Second, "books"); err != nil {
		t.Fatalf("select_translation kjv failed: %v", err)
	}

	// 2. save_sanctuary must reject locked cosmetics (e.g., "gold" requires 1 completed book)
	_ = c.WriteJSON(Message{
		Type: "save_sanctuary",
		Sanctuary: &SanctuarySettings{
			TextColor: "gold",
			CaretAura: "rainbow",
		},
	})
	savedMsg, err := readWSUntil(t, c, 3*time.Second, "sanctuary_saved")
	if err != nil || savedMsg.Sanctuary == nil {
		t.Fatalf("Expected sanctuary_saved: %v", err)
	}
	if savedMsg.Sanctuary.TextColor == "gold" || savedMsg.Sanctuary.CaretAura == "rainbow" {
		t.Errorf("Expected locked cosmetics to be rejected server-side, got %+v", savedMsg.Sanctuary)
	}

	// 3. sync_offline_progress via real WebSocket handler (including extreme duration clamping)
	_ = c.WriteJSON(Message{
		Type: "sync_offline_progress",
		SyncItems: []SyncVerseItem{
			{Translation: "kjv", BookName: "Genesis", Chapter: 1, Verse: 2, WPM: 65, Duration: 10.0},
			{Translation: "kjv", BookName: "Genesis", Chapter: 1, Verse: 3, WPM: 999, Duration: 999999.0},
		},
	})
	// Also verify NaN/+Inf guards in verifySubmissionTiming directly
	if d, w, _ := verifySubmissionTiming(time.Now().Add(-5*time.Second), math.NaN(), "In the beginning God created the heaven and the earth.", 80); math.IsNaN(d) || d <= 0 || w < 1 {
		t.Errorf("Expected verifySubmissionTiming to guard NaN duration, got dur=%v wpm=%d", d, w)
	}
	if d, w, _ := verifySubmissionTiming(time.Now().Add(-5*time.Second), math.Inf(1), "In the beginning God created the heaven and the earth.", 80); math.IsInf(d, 0) || d <= 0 || w < 1 {
		t.Errorf("Expected verifySubmissionTiming to guard +Inf duration, got dur=%v wpm=%d", d, w)
	}
	syncDone, err := readWSUntil(t, c, 3*time.Second, "sync_complete")
	if err != nil || syncDone.Streak == nil || syncDone.Streak.TotalVersesTyped < 2 {
		t.Errorf("Expected sync_complete with TotalVersesTyped >= 2, got %+v (err %v)", syncDone, err)
	}

	// 4. Daily Challenge end-to-end: invalid date rejected, valid date completes -> race_complete
	_ = c.WriteJSON(Message{Type: "start_daily_challenge", Content: "invalid-date"})
	badDateMsg, err := readWSUntil(t, c, 3*time.Second, "wrong")
	if err != nil || !strings.Contains(badDateMsg.Content, "invalid challenge date") {
		t.Errorf("Expected invalid date rejection, got %+v (err %v)", badDateMsg, err)
	}

	_ = c.WriteJSON(Message{Type: "start_daily_challenge", Content: "2026-10-10"})
	chMsg, err := readWSUntil(t, c, 3*time.Second, "daily_challenge")
	if err != nil || chMsg.Challenge == nil || chMsg.Content == "" {
		t.Fatalf("Expected daily_challenge, got %+v (err %v)", chMsg, err)
	}
	_ = c.WriteJSON(Message{Type: "content", Content: chMsg.Content, WPM: 60, Duration: 12.0})
	raceMsg, err := readWSUntil(t, c, 3*time.Second, "race_complete")
	if err != nil || raceMsg.RaceRank < 1 {
		t.Errorf("Expected race_complete with rank >= 1, got %+v (err %v)", raceMsg, err)
	}

	// 5. start_favorite flow
	_ = ls.AddFavorite(ctx, Favorite{
		UID:         "ws_gameplay_user",
		Translation: "kjv",
		BookName:    "Psalms",
		Chapter:     23,
		Verse:       1,
		Text:        "The LORD is my shepherd; I shall not want.",
	})
	favs, _ := ls.GetFavorites(ctx, "ws_gameplay_user")
	_ = c.WriteJSON(Message{Type: "start_favorite", Number: favs[0].ID})
	favVerse, err := readWSUntil(t, c, 3*time.Second, "favorite_verse")
	if err != nil || favVerse.Content != "The LORD is my shepherd; I shall not want." {
		t.Errorf("Expected favorite_verse for Psalm 23:1, got %+v (err %v)", favVerse, err)
	}

	// 6. watch_global_angel jumps straight to Big Mike's verse even in an unstarted book
	am.SummonGlobalMichaelToVerse("kjv", "Psalms", 23, 1, "The LORD is my shepherd; I shall not want.")
	_ = c.WriteJSON(Message{Type: "watch_global_angel"})
	watchVerse, err := readWSUntil(t, c, 3*time.Second, "verse")
	if err != nil || watchVerse.Verse == nil || watchVerse.Verse.BookName != "Psalms" || watchVerse.Verse.Chapter != 23 || watchVerse.Verse.Verse != 1 {
		t.Errorf("Expected watch_global_angel to jump to Psalms 23:1, got %+v (err %v)", watchVerse, err)
	}

	// 7. wild_demon_rebuke & demon_mistake_backlash location enforcement
	dm.mu.Lock()
	wd := &WildDemon{
		ID:          nextWildDemonID("wild-ws-test"),
		Rank:        "imp",
		Level:       1,
		MaxLevel:    5,
		Name:        "Test Imp",
		Title:       "Whisperer",
		Translation: "kjv",
		BookName:    "Psalms",
		Chapter:     23,
		Verse:       1,
		Text:        "The LORD is my shepherd; I shall not want.",
		WPM:         18,
		BaseWPM:     18,
		MaxHP:       400,
		CurrentHP:   400,
	}
	dm.wildDemons = append(dm.wildDemons, wd)
	dm.wildDemonBases[wd.ID] = 18
	dm.mu.Unlock()

	_ = c.WriteJSON(Message{Type: "wild_demon_rebuke", DemonID: wd.ID, Damage: 99999})
	rebukeMsg, err := readWSUntil(t, c, 3*time.Second, "wild_demon_rebuked")
	if err != nil || rebukeMsg.Damage > 80 {
		t.Errorf("Expected wild_demon_rebuke clamped <= 80, got %+v (err %v)", rebukeMsg, err)
	}

	_ = c.WriteJSON(Message{Type: "demon_mistake_backlash", DemonID: wd.ID})
	enragedMsg, err := readWSUntil(t, c, 3*time.Second, "wild_demon_enraged")
	if err != nil || enragedMsg.WildDemon == nil || enragedMsg.WildDemon.EnrageCount < 1 {
		t.Errorf("Expected demon_mistake_backlash to enrage demon on current verse, got %+v (err %v)", enragedMsg, err)
	}

	// 8. interact_angel rejects fake peerUID and accepts an active guardian
	_ = c.WriteJSON(Message{Type: "interact_angel", PeerAngelUID: "nonexistent_fake_peer"})
	am.EnsurePlayerGuardian("real_peer_guardian", "Peer", "#a855f7", "kjv", "Psalms", 23, 1, "The LORD is my shepherd; I shall not want.")
	_ = c.WriteJSON(Message{Type: "interact_angel", PeerAngelUID: "real_peer_guardian"})
	buffMsg, err := readWSUntil(t, c, 3*time.Second, "angel_interaction_buff")
	if err != nil || buffMsg.AngelBuff == nil || buffMsg.AngelBuff.SourceUID != "real_peer_guardian" {
		t.Errorf("Expected angel_interaction_buff for real guardian, got %+v (err %v)", buffMsg, err)
	}
	// Verify fake peer was NEVER created in store
	if ls.UserExists(ctx, "nonexistent_fake_peer") {
		t.Errorf("Fake interact_angel peerUID must NOT pollute store")
	}

	// 9. guardian_sync_tick grants bounded XP
	_ = c.WriteJSON(Message{Type: "guardian_sync_tick", GuardianSyncedLetters: 25, GuardianSyncedWords: 5})
	syncTick, err := readWSUntil(t, c, 3*time.Second, "guardian_sync_update")
	if err != nil || syncTick.GuardianXPGained <= 0 {
		t.Errorf("Expected guardian_sync_update with positive XP, got %+v (err %v)", syncTick, err)
	}
}

func TestHubSlowConsumerDoesNotBlockBroadcasts(t *testing.T) {
	h := newHub()
	go h.run()
	defer h.Stop()

	// Create a client with a tiny full outbound channel simulating a stalled TCP socket
	stalled := &Client{
		UID:         "stalled_client",
		Translation: "kjv",
		Book:        "Genesis",
		Chapter:     1,
		Verse:       1,
		send:        make(chan Message, 1),
	}
	stalled.send <- Message{Type: "fill_buffer"}

	h.mu.Lock()
	h.clients[stalled] = true
	h.mu.Unlock()

	start := time.Now()
	for i := 0; i < 20; i++ {
		h.broadcastAll(Message{Type: "crowd_metrics"})
		h.BroadcastBossRaidUpdate(BossRaid{ID: "boss-1", BossName: "Big Mike"}, nil)
		h.BroadcastDemonEscaped("kjv", "Genesis", 1, 1, WildDemon{Name: "Imp", Icon: "😈"}, Verse{BookName: "Genesis", Chapter: 1, Verse: 2})
	}
	if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
		t.Errorf("Hub broadcasts blocked on stalled consumer: elapsed=%v", elapsed)
	}
}
