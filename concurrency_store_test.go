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
