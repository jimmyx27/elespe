package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestLocalStoreUncoveredOperationsAndDeepCopies(t *testing.T) {
	ls, _, am, dm := withIsolatedTestRuntime(t)
	ctx := context.Background()

	// 1. AddFavorite + RemoveFavorite + IsFavorite
	fav := Favorite{UID: "u_fav", Translation: "kjv", BookName: "John", Chapter: 3, Verse: 16, Text: "For God so loved..."}
	if err := ls.AddFavorite(ctx, fav); err != nil {
		t.Fatalf("AddFavorite: %v", err)
	}
	if ok, _ := ls.IsFavorite(ctx, "u_fav", "kjv", "John", 3, 16); !ok {
		t.Errorf("Expected IsFavorite=true after AddFavorite")
	}
	if err := ls.RemoveFavorite(ctx, "u_fav", "kjv", "John", 3, 16); err != nil {
		t.Fatalf("RemoveFavorite: %v", err)
	}
	if ok, _ := ls.IsFavorite(ctx, "u_fav", "kjv", "John", 3, 16); ok {
		t.Errorf("Expected IsFavorite=false after RemoveFavorite")
	}

	// 2. UpdateProfile creates & updates account cleanly
	acc, err := ls.UpdateProfile(ctx, "u_prof", "  Scribe Hannah  ", "#10b981")
	if err != nil || acc.DisplayName != "Scribe Hannah" || acc.AvatarColor != "#10b981" {
		t.Fatalf("UpdateProfile unexpected: %+v (err %v)", acc, err)
	}

	// 3. AddChatMessage + GetRecentChat filtering
	_ = ls.AddChatMessage(ctx, ChatMessage{UID: "u_prof", Channel: "global", Content: "Global hello"})
	_ = ls.AddChatMessage(ctx, ChatMessage{UID: "u_prof", Channel: "Genesis", Content: "Genesis hello"})
	genChat, err := ls.GetRecentChat(ctx, "Genesis", 10)
	if err != nil || len(genChat) != 1 || genChat[0].Content != "Genesis hello" {
		t.Errorf("Expected 1 Genesis chat message, got %+v (err %v)", genChat, err)
	}

	// 4. GetCrowdMetrics
	_ = ls.RecordTypingSession(ctx, "u_prof", "kjv", "Genesis", 100, 100, 72, 16.0)
	cm, err := ls.GetCrowdMetrics(ctx)
	if err != nil || cm.TotalVersesGlobal < 1 || cm.TodayVersesGlobal < 1 {
		t.Errorf("Expected populated crowd metrics, got %+v (err %v)", cm, err)
	}

	// 5. ListGuardianSeedEntries & SeedExistingUserGuardians
	sanc, _ := ls.GetCustomizations(ctx, "u_prof")
	sanc.GuardianName = "Hannah's Sentinel"
	sanc.GuardianBookName = "Psalms"
	sanc.GuardianChapter = 23
	sanc.GuardianVerse = 1
	sanc.PreferredAngelLevels = map[string]int{"cherub": 3}
	_ = ls.SaveCustomizations(ctx, "u_prof", *sanc)

	// Deep copy check: mutating returned PreferredAngelLevels must NOT mutate stored copy
	got1, _ := ls.GetCustomizations(ctx, "u_prof")
	got1.PreferredAngelLevels["cherub"] = 999
	got2, _ := ls.GetCustomizations(ctx, "u_prof")
	if got2.PreferredAngelLevels["cherub"] != 3 {
		t.Errorf("Expected GetCustomizations deep copy isolation, got %d", got2.PreferredAngelLevels["cherub"])
	}

	seeds, _ := ls.ListGuardianSeedEntries(ctx)
	if len(seeds) == 0 {
		t.Errorf("Expected non-empty ListGuardianSeedEntries")
	}
	am.SeedExistingUserGuardians()
	if !am.HasGuardian("u_prof") {
		t.Errorf("Expected SeedExistingUserGuardians to launch guardian for u_prof")
	}

	// 6. DemonManager StartDevil24_7, titleCaseASCII, GetSyncDamageTier
	dm.StartDevil24_7("imp", 1)
	if got := titleCaseASCII("shadow_fiend_ñandú"); got != "Shadow Fiend Ñandú" {
		t.Errorf("Expected rune-safe titleCaseASCII, got %q", got)
	}
	if tier := GetSyncDamageTier(15); tier != 3 {
		t.Errorf("Expected sync damage tier 3 for 15 stacks, got %d", tier)
	}

	// 7. Postgres cache eviction helper evictIfFull keeps maps bounded
	m := make(map[int]int, pgCacheMaxEntries+10)
	for i := 0; i < pgCacheMaxEntries; i++ {
		m[i] = i
	}
	evictIfFull(m)
	if len(m) >= pgCacheMaxEntries {
		t.Errorf("Expected evictIfFull to reduce map below %d, got %d", pgCacheMaxEntries, len(m))
	}
}

func TestConcurrencyStressUnderRaceDetector(t *testing.T) {
	ls, h, am, dm := withIsolatedTestRuntime(t)
	ctx := context.Background()

	am.StartGlobalAngel("michael")
	dm.StartDevil24_7("imp", 1)

	const workers = 8
	var wg sync.WaitGroup
	wg.Add(workers)

	for w := 0; w < workers; w++ {
		wID := w
		go func() {
			defer wg.Done()
			uid := fmt.Sprintf("race_worker_%d", wID)
			_ = ls.EnsureUser(ctx, uid)

			c := &Client{
				UID:         uid,
				DisplayName: fmt.Sprintf("Worker %d", wID),
				AvatarColor: "#6366f1",
				Translation: "kjv",
			}
			h.Register(c)
			defer h.Unregister(c)

			for iter := 0; iter < 15; iter++ {
				h.UpdateClientAccount(c, uid, fmt.Sprintf("Worker %d-%d", wID, iter), "#22c55e")
				h.UpdateClientLocation(c, "kjv", "Genesis", 1, (iter%5)+1)
				h.UpdateCursor(c, iter*3, 50+iter)
				h.ToggleClientSpectator(c)
				_, _, _ = h.GetClientProfile(c)
				_, _, _, _ = h.GetClientLocation(c)
				_, _, _ = h.GetClientStatusOnVerse(uid, "kjv", "Genesis", 1, (iter%5)+1)

				_, _ = ls.RecordVerseCompleted(ctx, uid, 54, 8.0)
				_, _, _ = ls.RecordVerseCompletion(ctx, uid, "kjv", "Genesis", 1, (iter%5)+1)
				_, _, _, _ = ls.RecordGuardianSyncProgress(ctx, uid, 10, 2, 1, 0, 5, 0)
				_, _ = ls.GetBossRaidForLevel(ctx, (iter%4)+1, iter%2 == 0)
				_, _ = ls.RecordBossStrike(ctx, uid, c.DisplayName, "#22c55e", 80, 15)

				am.EnsurePlayerGuardian(uid, "Worker", "#22c55e", "kjv", "Genesis", 1, 1, "In the beginning God created the heaven and the earth.")
				am.AdjustGuardianPaceForPlayer(uid, "kjv", "Genesis", 1, 1, iter*2, 60)

				if list := dm.GetWildDemons(); len(list) > 0 {
					target := list[iter%len(list)]
					dm.ApplyWildDemonDamage(target.ID, 5)
					dm.RespawnWildDemon(target.ID)
				}
			}
		}()
	}

	wg.Wait()
}

// TestPostgresStoreIntegration runs full PostgreSQL integration tests whenever TEST_DATABASE_URL is configured.
func TestPostgresStoreIntegration(t *testing.T) {
	dbURL := os.Getenv("TEST_DATABASE_URL")
	if dbURL == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping live PostgreSQL store integration test")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	pool, err := pgxpool.New(ctx, dbURL)
	if err != nil {
		t.Fatalf("pgxpool.New: %v", err)
	}
	defer pool.Close()

	ps := newPostgresStore(pool)
	defer ps.Close()

	if err := ps.initDB(ctx); err != nil {
		t.Fatalf("initDB: %v", err)
	}

	guestUID := fmt.Sprintf("pg_guest_%d", time.Now().UnixNano())
	uname := fmt.Sprintf("pguser_%d", time.Now().UnixNano())

	if err := ps.EnsureUser(ctx, guestUID); err != nil {
		t.Fatalf("EnsureUser: %v", err)
	}
	if !ps.UserExists(ctx, guestUID) {
		t.Errorf("Expected UserExists=true for %s", guestUID)
	}

	// UpdateProfile with NULL email -> GetAccount must NOT fail with NULL scan error
	if _, err := ps.UpdateProfile(ctx, guestUID, "PG Guest", "#3b82f6"); err != nil {
		t.Fatalf("UpdateProfile: %v", err)
	}
	if gotAcc, err := ps.GetAccount(ctx, guestUID); err != nil || gotAcc.DisplayName != "PG Guest" {
		t.Fatalf("GetAccount after UpdateProfile failed: %+v (err %v)", gotAcc, err)
	}

	// Register + Login + Idempotent Merge
	_, _ = ps.ReconcileSyncedVerses(ctx, guestUID, 12)
	acc, err := ps.RegisterAccount(ctx, uname, uname+"@example.com", "PgStrongPass123!", "PG User", "#10b981", guestUID)
	if err != nil {
		t.Fatalf("RegisterAccount: %v", err)
	}
	if _, err := ps.LoginAccount(ctx, uname, "PgStrongPass123!", ""); err != nil {
		t.Fatalf("LoginAccount: %v", err)
	}
	// Second merge of already-merged guestUID must be idempotent
	if err := ps.MergeUserProgress(ctx, acc.UID, guestUID); err != nil {
		t.Fatalf("MergeUserProgress repeat: %v", err)
	}
	st, err := ps.GetStreak(ctx, acc.UID)
	if err != nil || st.TotalVersesTyped != 12 {
		t.Errorf("Expected idempotent PG merge TotalVersesTyped=12, got %+v (err %v)", st, err)
	}
	ps.Flush(ctx)
}

func TestLocalStoreTempFileIsolation(t *testing.T) {
	// Sanity check that a fresh localStore creates parent directory and persists across reloads
	p := filepath.Join(t.TempDir(), "nested", "data.json")
	ls1, err := newLocalStore(p)
	if err != nil {
		t.Fatalf("newLocalStore 1: %v", err)
	}
	ctx := context.Background()
	_, _ = ls1.RecordVerseCompleted(ctx, "reload_user", 80, 10.0)

	ls2, err := newLocalStore(p)
	if err != nil {
		t.Fatalf("newLocalStore 2: %v", err)
	}
	st, err := ls2.GetStreak(ctx, "reload_user")
	if err != nil || st.TotalVersesTyped != 1 || st.CurrentStreak != 1 {
		t.Errorf("Expected persisted Day-1 streak across reload, got %+v (err %v)", st, err)
	}
}

func TestBossRaidIsolationFavoritesChatAndCrossTranslationDemons(t *testing.T) {
	p := filepath.Join(t.TempDir(), "isolation_store.json")
	ls, err := newLocalStore(p)
	if err != nil {
		t.Fatalf("newLocalStore: %v", err)
	}
	ctx := context.Background()

	// 1. Multi-user Boss Raid isolation: User A fights Level 4 (Apollyon), User B opens Level 1 (Big Mike).
	// Striking Raid A explicitly via RecordBossStrikeForRaid must NOT strike Raid B!
	raidA, err := ls.GetBossRaidForLevel(ctx, 4, true)
	if err != nil || raidA == nil {
		t.Fatalf("GetBossRaidForLevel(4): %v", err)
	}
	raidB, err := ls.GetBossRaidForLevel(ctx, 1, false)
	if err != nil || raidB == nil {
		t.Fatalf("GetBossRaidForLevel(1): %v", err)
	}
	if raidA.ID == raidB.ID {
		t.Fatalf("Expected distinct raid IDs for different boss levels, got %q", raidA.ID)
	}
	origA := raidA.CurrentHP
	origB := raidB.CurrentHP

	afterA, err := ls.RecordBossStrikeForRaid(ctx, raidA.ID, "user_a", "Alice", "#22c55e", 110, 40)
	if err != nil {
		t.Fatalf("RecordBossStrikeForRaid: %v", err)
	}
	if afterA.ID != raidA.ID || afterA.CurrentHP != origA-40 {
		t.Errorf("Expected raidA HP %d -> %d, got id=%q hp=%d", origA, origA-40, afterA.ID, afterA.CurrentHP)
	}
	checkB, err := ls.GetBossRaidForLevel(ctx, 1, false)
	if err != nil {
		t.Fatalf("re-fetch raidB: %v", err)
	}
	if checkB.CurrentHP != origB {
		t.Errorf("Cross-raid contamination! raidB HP changed from %d to %d", origB, checkB.CurrentHP)
	}

	// 2. Favorite ID monotonicity after deletion (no ID collision)
	if err := ls.AddFavorite(ctx, Favorite{UID: "fav_user", Translation: "kjv", BookName: "Genesis", Chapter: 1, Verse: 1, Text: "In the beginning..."}); err != nil {
		t.Fatalf("AddFavorite 1: %v", err)
	}
	if err := ls.AddFavorite(ctx, Favorite{UID: "fav_user", Translation: "kjv", BookName: "Genesis", Chapter: 1, Verse: 2, Text: "And the earth..."}); err != nil {
		t.Fatalf("AddFavorite 2: %v", err)
	}
	if err := ls.RemoveFavorite(ctx, "fav_user", "kjv", "Genesis", 1, 1); err != nil {
		t.Fatalf("RemoveFavorite: %v", err)
	}
	if err := ls.AddFavorite(ctx, Favorite{UID: "fav_user", Translation: "kjv", BookName: "Genesis", Chapter: 1, Verse: 3, Text: "And God said..."}); err != nil {
		t.Fatalf("AddFavorite 3: %v", err)
	}
	favs, err := ls.GetFavorites(ctx, "fav_user")
	if err != nil || len(favs) != 2 {
		t.Fatalf("Expected 2 favorites after add/remove/add, got %+v (err %v)", favs, err)
	}
	if favs[0].ID == favs[1].ID {
		t.Errorf("Favorite ID collided after deletion: %+v", favs)
	}

	// 3. Strict chat channel isolation ("global" must NOT leak book channels)
	_ = ls.AddChatMessage(ctx, ChatMessage{UID: "u1", DisplayName: "Alice", AvatarColor: "#22c55e", Channel: "global", Content: "Hello global!"})
	_ = ls.AddChatMessage(ctx, ChatMessage{UID: "u2", DisplayName: "Bob", AvatarColor: "#3b82f6", Channel: "Genesis", Content: "Hello Genesis!"})
	globalMsgs, err := ls.GetRecentChat(ctx, "global", 10)
	if err != nil {
		t.Fatalf("GetRecentChat global: %v", err)
	}
	if len(globalMsgs) != 1 || globalMsgs[0].Content != "Hello global!" {
		t.Errorf("Expected only global channel messages, got %+v", globalMsgs)
	}
	genMsgs, err := ls.GetRecentChat(ctx, "Genesis", 10)
	if err != nil {
		t.Fatalf("GetRecentChat Genesis: %v", err)
	}
	if len(genMsgs) != 1 || genMsgs[0].Content != "Hello Genesis!" {
		t.Errorf("Expected only Genesis channel messages, got %+v", genMsgs)
	}

	// 4. Multi-translation wild demon parity: demons roaming in KJV must also be discoverable in ESV/RVR1909
	hub := newHub()
	dm := newDemonManager(ls, hub)
	defer dm.Stop()
	existing := dm.GetWildDemons()
	if len(existing) == 0 {
		t.Fatalf("Expected at least one roaming wild demon")
	}
	target := existing[0]
	esvDemon := dm.GetWildDemonAt("esv", target.BookName, target.Chapter, target.Verse)
	if esvDemon == nil {
		t.Fatalf("Expected ESV reader on %s %d:%d to encounter roaming demon", target.BookName, target.Chapter, target.Verse)
	}
	if esvDemon.Translation != "esv" {
		t.Errorf("Expected localized translation 'esv', got %q", esvDemon.Translation)
	}
	esVerse := Verse{BookName: target.BookName, Chapter: target.Chapter, Verse: target.Verse, Text: "Texto localizado en español"}
	esDemon, _, _ := dm.CheckOrSpawnWildDemonForUser("rvr1909", esVerse, 5, 1533)
	if esDemon == nil || esDemon.Translation != "rvr1909" || esDemon.Text != esVerse.Text {
		t.Errorf("Expected Spanish reader to encounter localized demon on %s %d:%d, got %+v", target.BookName, target.Chapter, target.Verse, esDemon)
	}
}
