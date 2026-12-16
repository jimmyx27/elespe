# Engineering Lessons & Code Review Remediation Guide (`elespe`)

This document chronicles every issue discovered during our full-project code review of `elespe`, **how each issue was found**, **why it is a real risk**, **what to do vs. what not to do in future projects**, and **the exact fix applied**. It is written as a living learning resource for future developers and projects.

---

## How Bugs Were Found (Methodology for Future Reviews)

1. **Always run the race detector and linter first:** `go vet ./...` and `go test -race -count=1 ./...` immediately surfaced both a broken authentication test and a live concurrent data race that normal `go test` missed.
2. **Always parse embedded frontend assets:** Single-file HTML apps (`index.html`, `admin.html`) bypass Go's compiler. Running Node's `vm.Script` over extracted `<script>` tags immediately caught a fatal `SyntaxError` that rendered `/admin` completely blank.
3. **Trace trust boundaries end-to-end:** Following untrusted inputs (WebSocket query strings, JSON messages, HTTP headers, display names) from client -> server -> storage -> broadcast -> DOM sink exposed zero-click XSS, guest hijacking, double-hashing, and anti-cheat bypasses.
4. **Compare parallel implementations side by side:** Diffing `store_local.go` vs. `store_pg.go`, `admin.html` vs. `admin.go`, and `index.html` vs. `main.go` exposed silent contract drift (element ID mismatches, `NULL` scans, missing cache evictions, and divergent defaults).
5. **Audit lock scopes and lifecycle edges:** Checking what executes *inside* a mutex (e.g., `bcrypt`, disk I/O, network writes) and what happens on shutdown, transient errors, or disconnects exposed DoS, goroutine leaks, and write-behind data loss.

---

## Batch 1 — Immediate `master` Blockers & Concurrency Races

### 1.1 Double `bcrypt` Hashing on WebSocket Registration (`C1`)

- **How it was found:** Running `go test -race ./...` failed `TestAccountRegistrationLoginAndProgressMerge` with `invalid credentials`. Tracing `auth_register` in `main.go` into `localStore.RegisterAccount` (`store_local.go`) and `postgresStore.RegisterAccount` (`store_pg.go`) showed `hashPassword` being called twice on the same password.
- **Why it is an issue:** `bcrypt` embeds a random salt in every digest. Calling `bcrypt(bcrypt(plaintext))` produces a valid-looking bcrypt string that will **never** match `bcrypt.CompareHashAndPassword(stored, plaintext)` at login—silently locking out 100% of newly registered users. Additionally, `hashPassword` allowed passwords up to 256 bytes even though `golang.org/x/crypto/bcrypt` rejects inputs > 72 bytes (`bcrypt.ErrPasswordTooLong`).
- **What NOT to do:**
  - Never hash a password in both the transport/handler layer *and* the persistence layer.
  - Never name a parameter `password` in an interface (`Store.RegisterAccount`) if callers sometimes pass a hash and sometimes pass plaintext.
  - Never write an auth test that only tests `auth_register` without immediately testing `auth_login` with the original plaintext password.
- **What TO do:**
  - Pick **one** owner for password hashing (typically the service/store layer) and enforce it via naming (`plaintextPassword` vs `passwordHash`) or distinct types.
  - Validate the exact bcrypt 72-byte ceiling (or pre-hash with SHA-256 + base64 if you intentionally want > 72-byte passwords).
  - Always write an end-to-end `register -> login -> reject wrong password` integration test.
- **Fix applied:**
  - Removed redundant `hashPassword(msg.Password)` in `handleWebSocket` (`main.go`, `case "auth_register"`), passing plaintext `msg.Password` directly to `activeStore.RegisterAccount`.
  - Tightened `hashPassword` max length to 72 bytes in `store.go`.
  - Updated `TestAccountRegistrationLoginAndProgressMerge` (`main_test.go`) to pass plaintext passwords to `RegisterAccount`/`LoginAccount`.

### 1.2 Fatal JavaScript `SyntaxError` & Editor Schema Drift in `admin.html` (`C2`, `H9`, `M14`)

- **How it was found:** Static inspection and parsing the inline `<script>` block of `admin.html` with Node's `vm.Script` threw `SyntaxError: Unexpected token ')'` caused by a duplicated function header on line 1679 (`function readDemonTypeCard(rank) {    function readDemonTypeCard(rank) {`). Cross-checking `renderDemonTypesEditor` against `readDemonTypeCard` and Go's `DemonInfo` struct revealed two broken input IDs (`dt_${r}_base_level` vs `level`, `dt_${r}_wpm` vs `base_wpm`), a password policy mismatch (`minlength="8"` vs server's 12-char requirement), and `req.DemonsDefeated` in `admin.go` being a value `int` instead of `*int`.
- **Why it is an issue:**
  - A single JS syntax error aborts the entire `<script>` tag. Because both `#loginView` and `#consoleView` start hidden (`display: none`), the admin console rendered a blank page.
  - Mismatched DOM IDs caused `getInt(...)` to fall back to defaults, silently resetting any edited demon type to Level 1 and 20 WPM.
  - In Go JSON unmarshaling, a non-pointer `int` field defaults to `0` when omitted. Checking `if req.DemonsDefeated >= 0` silently wiped a player's `DemonsDefeated` to `0` on any partial admin user edit.
- **What NOT to do:**
  - Never ship inline `<script>` blocks without automated syntax validation in tests/CI.
  - Never use non-pointer numeric/bool fields in Go partial-update (`PATCH`-style) request structs when `0` or `false` is a meaningful value.
- **What TO do:**
  - Extract JS into modules (or parse inline `<script>` blocks during `go test`/CI) and derive DOM field IDs from a shared schema map rather than hand-typing string prefixes twice.
  - Use pointer types (`*int`, `*string`, `*bool`) for optional fields in partial-update payloads so "omitted" (`nil`) is distinguishable from "explicitly zero" (`*v == 0`).
- **Fix applied:**
  - Fixed duplicated `function readDemonTypeCard(rank) {` in `admin.html`.
  - Aligned `renderDemonTypesEditor` input IDs and property reads to `dt_${r}_level` (`dt.level`) and `dt_${r}_base_wpm`.
  - Updated admin password form label/validation to `min 12 chars` (`minlength="12"`) matching `admin.go`.
  - Changed `DemonsDefeated` in `admin.go` `handleAction` from `int` to `*int` with `if req.DemonsDefeated != nil && *req.DemonsDefeated >= 0`.

### 1.3 Data Races on Shared `Client`, `AngelBot.Info`, `DemonBot.Info` & `globalAngelManager` (`H1`)

- **How it was found:** `go test -race -count=1 ./...` reported a live data race between `handleWebSocket` writing `client.UID = acc.UID` (`main.go`) and `Hub.GetClientStatusOnVerse` reading `peer.UID` (`hub.go`) from `AngelManager.runCompanionLoop`. Auditing all `client.*` accesses in `main.go` and `bot.Info` reads in `angel.go`/`demon.go` uncovered additional unsynchronized field accesses.
- **Why it is an issue:** In Go, concurrent unsynchronized reads and writes to the same struct field (especially strings, which are 2-word `{ptr, len}` headers) cause undefined behavior, torn reads, corrupted memory, or runtime crashes under load.
- **What NOT to do:**
  - Never mutate fields on a struct pointer after registering it in a shared concurrent container (`Hub.clients`) without holding that container's lock.
  - Never pass a pointer to an internal mutex-guarded struct (`&bot.Info`) directly to a serializer (`WriteJSON`) after unlocking.
- **What TO do:**
  - Treat registered objects as owned by their manager (`Hub`): expose dedicated locked setter/getter methods (`UpdateClientAccount`, `SetClientTranslation`, `ToggleClientSpectator`, `GetClientProfile`, `GetClientLocation`).
  - Always copy small value structs (`infoCopy := bot.Info`) while holding `bot.mu` and pass `&infoCopy` outside the lock.
  - Guard mutable package globals (`globalAngelManager`) with accessor functions + `sync.RWMutex` (or better, inject dependencies instead of using globals).
- **Fix applied:**
  - Added locked `Client` mutators/getters to `hub.go` and updated all post-registration `client.*` accesses in `main.go` to go through them.
  - Snapshotted `bot.Info` under `bot.mu` in `angel.go` and `demon.go`.
  - Added `getGlobalAngelManager()` / `setGlobalAngelManager()` in `angel.go` and used them in `main.go` and `admin.go`.

---

## Batch 2 — Critical Security Hardening (XSS, Auth/Guest Hijacking, Admin DoS & `BookProgressSync` DoS)

### 2.1 Zero-Click Cross-User XSS Escalating to Admin Takeover (`C3`, `H4`)

- **How it was found:** Auditing all `innerHTML` assignments in `index.html` and tracing untrusted fields (`display_name`, `guardian_name`, `avatar_color`, `boss_name`, admin announcements) from server broadcasts into the DOM revealed that `showToast(title, desc, icon)` interpolated all three parameters raw into `t.innerHTML`. Cross-checking cookie scoping in `admin.go` showed the admin cookie had `Path: "/"` and `/` had no `Content-Security-Policy`.
- **Why it is an issue:** An attacker could set `display_name` to `<img src=x onerror=...>`, send `interact_angel` targeting any user from `roaming_guardians`, and immediately execute arbitrary JavaScript in the victim's browser with zero clicks. Because `/` and `/api/admin` share an origin and `/api/admin/session` returned the admin `csrf_token` on a same-origin `GET`, XSS on the public game page could hijack a logged-in admin's full session. Separately, using `escapeHtml()` inside CSS `style="color: ..."` does not block CSS injection (`;`, `{`, `}`, `url(...)`).
- **What NOT to do:**
  - Never pass dynamic text (even "trusted" server messages containing user names) into `innerHTML`.
  - Never use HTML entity escaping to sanitize CSS property values (`style="color: ${escapeHtml(x)}"`).
  - Never scope privileged admin cookies to `Path: "/"` or leak `HttpOnly` session tokens in JSON login responses (`"token": sess.Token`), and never include `csrf_token` in downloadable debug snapshots.
  - Never allow `publicFS` to serve `admin.html` as a static file outside `/admin`.
- **What TO do:**
  - Construct toast/text UI elements with `document.createElement` + `textContent`. Where HTML templates are used, escape **every** interpolated field and validate CSS colors against a strict hex regex (`/^#[0-9a-fA-F]{3,8}$/`).
  - Scope admin cookies tightly (`Path: "/api/admin"`, `HttpOnly`, `SameSite=Strict`, `Secure`), enforce `POST` + CSRF on `/api/admin/logout`, strip secrets from exported snapshots, block `admin.html` in `publicFS`, and serve a `Content-Security-Policy` header on `/`.
- **Fix applied:**
  - Rewrote `showToast` in `index.html` using `textContent` + `aria-live="polite"`, added `sanitizeColor()`, and escaped all remaining `innerHTML` sinks across modals and HUD widgets.
  - Added `Content-Security-Policy` on `/` and excluded `admin.html` from `publicFS` in `main.go`.
  - Scoped `adminCookieName` to `Path: "/api/admin"`, stopped returning raw `token` in `/api/admin/login` JSON, required `POST` + CSRF on `/api/admin/logout` (updated `admin.html` to send `X-CSRF-Token`), and stripped `csrf_token` / `token_prefix` from `btnExportSnapshot`.

### 2.2 Guest Session Hijacking, Offline `claim_progress` Bypass & Non-Idempotent Account Merge (`C4`)

- **How it was found:** Tracing `?uid=` on `/ws` (`main.go`), `claim_progress`, `auth_register`/`auth_login`, and `MergeUserProgress` (`store_local.go`, `store_pg.go`) revealed three compounding flaws: (1) guest HMAC tokens were minted on connect but never verified on reconnect; (2) `claim_progress` allowed claiming any `anon_uid` whenever `!activeHub.IsUserConnected(anonUID)` (no token required); and (3) `MergeUserProgress` copied counters/tokens without clearing `sourceUID`, so re-merging multiplied totals infinitely.
- **Why it is an issue:** Guest UIDs appear publicly in leaderboards, chat, comments, and ghost cursors. Any attacker could hijack a guest's session (including reading their `is_private = true` reflections), steal any offline guest's entire progress into their own account, or farm infinite Summon Tokens and verses by merging the same guest repeatedly.
- **What NOT to do:**
  - Never treat "user is currently offline" (`!IsUserConnected`) as proof of ownership.
  - Never mint an authentication token and then forget to verify it on reconnect.
  - Never write a merge/transfer operation that adds source balances/counters to the target without clearing or marking the source as consumed inside the same atomic lock/transaction.
- **What TO do:**
  - Verify signed HMAC tokens for **both** registered accounts (`acc_*`) and returning guests (`UserExists(ctx, uid)`). Validate UID format (`isValidClientUID`) to prevent cache-key delimiter (`|`) injection or bot-ID spoofing (`angel-`, `demon-`).
  - Require cryptographic proof (`verifyAuthToken`) or verified same-session `initialGuestUID` before merging any guest UID.
  - Make every merge/transfer strictly **idempotent**: delete/zero source rows inside the same lock (`localStore`) or SQL transaction (`postgresStore`), check every `tx.Exec` error, and evict both source and target caches.
- **Fix applied:**
  - Added `UserExists`, `isValidClientUID`, and `sanitizeDisplayName` in `store.go` / `store_local.go` / `store_pg.go`.
  - Enforced returning-guest token verification on WS connect, removed the `!IsUserConnected` bypass in `claim_progress`, required ownership verification on `auth_register`/`auth_login` merges, and fixed `initGuestToken` / `auth_success` guest detection (`!strings.HasPrefix(uid, "acc_")`).
  - Made `MergeUserProgress` idempotent in both `store_local.go` and `store_pg.go` (clearing source transferable rows, preserving `last_active_date`, checking all Postgres `tx.Exec` errors, and evicting `userVerseCompCache` + `leaderboardsCache`).

### 2.3 Mutex-Held `bcrypt` DoS & `X-Forwarded-For` Lockout Bypass in `AdminManager` (`C6`, `H13`)

- **How it was found:** Inspecting lock scopes in `admin.go` showed `handleLogin` and `handleChangePassword` holding exclusive `m.mu.Lock()` across `bcrypt.CompareHashAndPassword` (~60–100ms CPU) while hot-path game handlers read `GetOptions()` under `m.mu.RLock()`. Inspecting `getClientIP` showed it reading `parts[0]` of `X-Forwarded-For`, and none of the admin handlers capped `r.Body`.
- **Why it is an issue:** A handful of unauthenticated `/api/admin/login` requests could starve `GetOptions()` and stall every active game WebSocket across the server. Spoofing `X-Forwarded-For` bypassed the 5-attempt lockout completely and grew `m.failedAttempts` unboundedly. Also, setting a short `ADMIN_PASSWORD` (< 12 chars) left `passwordHash == ""` due to `else if`, permanently locking out `/admin`.
- **What NOT to do:**
  - Never run slow CPU operations (`bcrypt`, Argon2, scrypt) or disk/network I/O while holding a mutex shared with request hot paths.
  - Never trust the leftmost entry (`parts[0]`) of `X-Forwarded-For`—attackers prepend arbitrary fake IPs to that header.
  - Never decode unbounded `r.Body` JSON on public/admin endpoints.
- **What TO do:**
  - Snapshot the needed credentials under a brief `RLock`, release the lock, run `bcrypt`, then re-lock briefly to update state. Use `RLock` on the read-only `authenticateRequest` fast path.
  - Read `X-Real-IP` or walk `X-Forwarded-For` from **right to left** when behind a trusted proxy, and enforce a strict max size + eviction on in-memory rate-limit maps.
  - Wrap JSON request bodies with `http.MaxBytesReader(w, r.Body, 1<<20)`.
- **Fix applied:**
  - Refactored `handleLogin` and `handleChangePassword` in `admin.go` to execute `bcrypt` outside `m.mu`, switched `authenticateRequest` to an `RLock` fast path, fixed `getClientIP` to validate `X-Real-IP` / rightmost `X-Forwarded-For` IP, bounded `failedAttempts` at 1,024 entries with oldest eviction, added `http.MaxBytesReader`, trusted `X-Forwarded-Proto` only from trusted proxies, and fixed the `else if` short-`ADMIN_PASSWORD` lockout.

### 2.4 Synchronous 31,102-Iteration `BookProgressSync` DoS & Unenforced Server Flags (`C7`, `H12`, `M20`)

- **How it was found:** Tracing `case "select_book"` in `main.go` revealed a loop calling `activeStore.RecordVerseCompleted(...)` `totalSyncedVerses - curVerses` times (up to 31,102 iterations, each rewriting the entire `data.json` under `localStore`). Checking `chat_message`, `add_comment`, `content` (`VoiceMode`), `save_sanctuary`, `react_comment`, and `start_daily_challenge` showed missing server-side enforcement of admin toggles, cosmetic unlocks, reaction allowlists, and date format.
- **Why it is an issue:** A single crafted WebSocket frame could freeze the server via 31,102 synchronous disk writes and instantly spoof full-Bible completion. Client-only enforcement of admin toggles (`ChatEnabled`, `CommentsEnabled`, `VoiceModeEnabled`) and Sanctuary cosmetic unlocks is trivially bypassed via raw WebSocket frames.
- **What NOT to do:**
  - Never loop an O(N) persistence write driven by a client-supplied integer difference.
  - Never rely on frontend UI hiding to enforce feature flags, unlocks, or input formats.
- **What TO do:**
  - Replace per-item loops with O(1) bounded reconciliation (`ReconcileSyncedVerses`) capped once per session and bounded by a sane delta.
  - Enforce every admin toggle, cosmetic unlock (`GetAllCustomizationUnlocks`), reaction allowlist, and date format (`YYYY-MM-DD`) on the server.
- **Fix applied:**
  - Added `ReconcileSyncedVerses` in `store.go`/`store_local.go`/`store_pg.go` and capped `BookProgressSync` in `main.go` to once per WS connection and max 250 synced verses.
  - Enforced `CommentsEnabled`, `ChatEnabled`, `VoiceModeEnabled`, `save_sanctuary` unlock checks, `react_comment` allowlist + rate limits, `update_profile` sanitization (preserving existing color when omitted), and strict `YYYY-MM-DD` validation in `challenge.go`.
  - Added `TestBatch1And2SecurityAndAuthRegressions` in `main_test.go` covering every fix above.

---

## Batch 3 — Data Integrity, Persistence, Concurrency Reliability & Resource Leaks

### 3.1 Write-Behind Cache Data Loss, Shutdown Drops & Transient DB-Error Overwrites (`C5`, `H4`, `H2`)

- **How it was found:** Tracing `postgresStore` (`store_pg.go`) lifecycle from `main()` (`defer ps.Close()` followed by `log.Fatal(http.ListenAndServe(...))`) through `Flush()`, `MergeUserProgress()`, `GetCustomizations()`, `GetAccount()`, and `GetBossRaid*()` revealed multiple failure modes:
  1. `log.Fatal` calls `os.Exit(1)` and no `SIGINT`/`SIGTERM` handler existed, so `ps.Close()` never executed on restart—dropping up to 15s of dirty data.
  2. `Flush()` had no flush mutex and swapped dirty maps before SQL execution, dropping failed batches permanently and racing with `MergeUserProgress`.
  3. `GetCustomizations` / `GetBossRaid*` / `RecordBossStrike` treated **any** SQL error (timeout, connection blip) as "row not found" and cached blank Level-1 / 0-token defaults, which the next write flushed back to overwrite real user rows.
  4. `GetAccount` and `LoginAccount` scanned nullable `email` into Go `string` (failing in `pgx/v5` after `UpdateProfile` inserted `NULL`).
  5. `RecordBossStrike` appended to `conquerors` JSONB without truncating in Postgres, and all 11 cache maps had no eviction bound.
- **Why it is an issue:** A single transient database timeout could wipe a player's entire Guardian/Sanctuary progression, every server deploy lost recent progress, and sustained guest traffic leaked memory indefinitely until OOM.
- **What NOT to do:**
  - Never rely on `defer store.Close()` after `log.Fatal(http.ListenAndServe(...))`—signals terminate the process before defers run, and `http.ListenAndServe` has no timeouts.
  - Never treat `if err != nil` from a DB query as "row missing"—always distinguish `errors.Is(err, pgx.ErrNoRows)` from real transport/DB errors.
  - Never discard failed batches in a write-behind cache without re-queuing them safely.
  - Never return pointers into internal maps or shallow copies containing maps/slices across lock boundaries.
- **What TO do:**
  - Always wire `signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)` with `&http.Server{ReadHeaderTimeout, IdleTimeout}` and graceful `srv.Shutdown(ctx)` before flushing stores and exiting.
  - Serialize write-behind flushes with a dedicated `flushMu`, re-queue failed writes (without clobbering newer writes), and bound every in-memory cache with an eviction policy.
  - Use `COALESCE(email, '')` for nullable text columns, truncate JSONB history inside SQL (`LIMIT 50`), and return deep copies (`cloneSanctuarySettings`, `cloneBossRaid`) from all store methods.
- **Fix applied:**
  - Added graceful signal-based shutdown and HTTP server timeouts in `main.go`.
  - Added `flushMu`, failed-item re-queuing, `evictIfFull` cache bounds, `errors.Is(err, pgx.ErrNoRows)` guards, `COALESCE(email, '')` scans, and SQL-side JSONB truncation in `store_pg.go`.
  - Added `cloneSanctuarySettings` / `cloneBossRaid` in `store.go` and updated `store_local.go` and `store_pg.go` to return copies safely.

### 3.2 `Hub` Head-of-Line Blocking & Stale `typers_on_verse` Counts (`H6`, `M19`)

- **How it was found:** Reviewing `hub.go` showed `Hub.run()` and every broadcast helper calling `conn.WriteJSON(...)` synchronously (each with a 10-second `writeWait` deadline) while iterating `h.clients`. `UpdateClientLocation` and `unregister` also never notified the verse a user just left.
- **Why it is an issue:** Even 2–3 stalled mobile/half-open TCP connections could freeze `Hub.run()` for 20–30+ seconds, blocking all new logins (`Register`), disconnects (`Unregister`), bot loops, and admin endpoints.
- **What NOT to do:**
  - Never perform synchronous blocking network writes inside a central event loop (`Hub.run`) or across an arbitrary fan-out of clients on a caller's goroutine.
- **What TO do:**
  - Give each connected client a bounded outbound channel (`send chan Message`) and a dedicated writer goroutine; enqueue broadcasts non-blockingly (`select { case ch <- msg: default: }`) and close the socket on write error. Provide a clean `Hub.Stop()` lifecycle.
- **Fix applied:**
  - Added per-client buffered `send` channels, writer goroutines (`startWriter`, `enqueue`, `closeSend`), `Hub.Stop()`, deterministic tie-breaking for `TrendingBook`, and departed-verse `typers_on_verse` broadcasts in `hub.go`.

### 3.3 Nil-Pointer Panics, Goroutine/Memory Leaks & Duplicate Bot Bugs (`C8`, `H7`, `H8`, `H15`)

- **How it was found:** Tracing error paths in `main.go` and `admin.go` exposed unchecked dereferences of `RecordWildDemonDefeat` and `GetBookProgress` results and a UTC-midnight race between two `time.Now().UTC()` calls in `collectAdminAnalytics`. Auditing `angel.go` and `demon.go` uncovered unbounded background Guardian goroutines, fake `peerUID` farming in `interact_angel`, duplicate `"angel-michael"` bots + `15,660 WPM` (`level = 777`) + free Boss Raid Michael hijack, duplicate `runWildDemonLoop` goroutines on fast respawn, colliding `UnixNano()%1000000` demon IDs, and unbounded `michaelTrail`/`slainDemons`/`wildDemonBases` maps.
- **Why it is an issue:** Any transient DB error or UTC midnight boundary panicked live handlers; ephemeral guests or forged `interact_angel` messages leaked permanent goroutines and memory; fast respawns/swarms corrupted combat state with duplicate goroutines and colliding IDs.
- **What NOT to do:**
  - Never ignore an error and immediately dereference the returned pointer.
  - Never call `time.Now()` twice across two loops that must agree on the same calendar date keys.
  - Never generate unique IDs with `time.Now().UnixNano() % 1000000` (wraps every 1ms).
  - Never spawn unbounded per-visitor permanent goroutines without a cap/eviction strategy.
- **What TO do:**
  - Check `err != nil || val == nil`, snapshot `now := time.Now().UTC()` once per function, use `atomic.Uint64` counters for unique IDs and generation numbers (`loopGen`) to fence stale worker goroutines, cap background caches/goroutines, and validate peer entity IDs (`HasGuardian(peerUID)`).
- **Fix applied:**
  - Guarded all nil dereferences in `main.go` and captured `trendNow` once + nil-checked `ds` in `admin.go`.
  - Added `HasGuardian`, capped concurrent offline Guardian goroutines, pruned `michaelTrail`, fixed `GetAngelWPM("michael", >4)` (`level = 4`), eliminated duplicate `"angel-michael"` companion spawning, and stopped Boss Raid start from hijacking Global Big Mike for free (`angel.go`, `main.go`).
  - Added atomic `nextWildDemonID`, `loopGen` fencing in `runWildDemonLoop`, `recordSlainDemonLocked` cap (500 entries), `SpawnWeight <= 100` cap, `DebuffStacks <= 10` cap, and `damage <= 0` / upper-bound guards in `demon.go`.
  - Dismissed guest `DemonBot` on login/register (`main.go`) and rate-limited + validated `interact_angel` against `HasGuardian`.

---

## Batch 4 — Gameplay Logic, Server-Authoritative Anti-Cheat & Correctness

### 4.1 Server-Authoritative Timing & Combat Anti-Cheat (`H3`, `M16`)

- **How it was found:** Reviewing `verifySubmissionTiming` (`challenge.go`) and combat handlers (`main.go`) showed `if clientWPM > 0 && clientWPM <= 250 { wpm = clientWPM }` blindly accepting client-claimed speed regardless of duration, while `wild_demon_strike`, `wild_demon_rebuke`, `demon_mistake_backlash`, `guardian_sync_tick`, `sync_offline_progress`, and `msg.BurstDamage` accepted unbounded client numbers without rate limits or verse-presence checks. In addition, `start_review` allowed replaying completed book reviews to earn +250 Guardian XP and Summon Tokens repeatedly because `!wasReviewCompleted` was not checked.
- **Why it is an issue:** Any player sending crafted WebSocket packets could claim 250 WPM on a 30-second verse, one-shot every wild demon, farm unlimited Guardian XP and Summon Tokens by replaying a review, inject `NaN`/`+Inf` durations into Postgres intervals via `sync_offline_progress`, or earn uppercase typing bonuses while in case-insensitive `voice_mode`.
- **What NOT to do:**
  - Never accept a client-calculated score/WPM/damage number when the server already has the inputs to compute or clamp it.
  - Never grant one-time completion rewards (tokens, book XP, unlock toasts) without gating on `!wasAlreadyCompleted`.
  - Never pass raw `float64` values from JSON (`NaN`, `+Inf`) directly into database duration/interval expressions.
- **What TO do:**
  - Derive WPM server-side from the verified duration (`words / (duration / 60)`), enforce `math.IsNaN`/`math.IsInf` guards and finite bounds on all client numeric inputs, rate-limit every combat/sync endpoint, verify verse location on backlash actions, and gate one-time rewards on `!wasReviewCompleted`.
- **Fix applied:**
  - Rewrote `verifySubmissionTiming` (`challenge.go`) to compute WPM authoritatively from verified duration and validate against `serverStartTime` and `maxHumanWPM`.
  - Added rate limits, bounds, and location checks to `wild_demon_strike`, `wild_demon_rebuke`, `demon_mistake_backlash`, `guardian_sync_tick`, `sync_offline_progress` (with max 100 items and finite duration clamp), and clamped `msg.BurstDamage` in `main.go`.
  - Gated book-review tokens/XP on `!wasReviewCompleted`, disabled uppercase bonuses during `VoiceMode`, computed actual `oldBooksComp`/`newBooksComp` for unlock toasts, and reset `allowTemporaryVerseJump = false` on `select_book`.

### 4.2 Subtle Logic, String-Prefix & Loop-Control Bugs (`M14`, `M13`, `M18`, `M21`, `M23`, `M25`, `L26`, `L27`)

- **How it was found:** Reading translation routing (`main.go:93-96`), streak initialization (`store_local.go`, `store_pg.go`), bot typing loops (`angel.go`, `demon.go`), and demon relocation/evolution (`demon.go`) uncovered classic edge-case bugs:
  1. `isSpanishTranslation` checked `strings.HasPrefix(t, "es")`, which matched **`"esv"`** (English Standard Version), serving Spanish book intros and reviews to ESV readers.
  2. `GetStreak` initialized new users with `LastActiveDate = today, CurrentStreak = 0`; when they finished a verse on Day 1, `RecordVerseCompleted` hit `if streak.LastActiveDate == today` and never incremented `CurrentStreak` to `1`.
  3. Inside `for i := 0; i <= totalChars; i++`, pausing an angel bot executed `continue`, which still ran the loop post-statement `i++`—slowly advancing the "paused" bot 1 char per sleep!
  4. Dividing `float64(time.Minute) / float64(wpm*5)` when `wpm == 0` produced `time.Duration(+Inf)` (`math.MinInt64`, negative!), which was clamped to `25ms` (**480 WPM**!) instead of a safe default.
  5. `SetGuardianWPMLock` fell back to `m.companions[uid]` without checking `IsGuardian`, mutating non-guardian companions.
  6. `shiftWildDemonLocation` only knew the 7 initial demon IDs (no-op for periodic/ambush/admin demons), `EvolveLivingDemons` stacked title prefixes (`"Dread Festering Ancient Awakened..."`), and `titleCaseASCII` / `uid[:4]` sliced UTF-8 strings by byte index rather than runes.
- **What NOT to do:**
  - Never use loose prefix checks (`HasPrefix(t, "es")`) on short language/translation codes (`es` vs `esv`, `en` vs `eng`).
  - Never use `continue` inside a `for i := 0; i <= n; i++` loop to "wait/pause" without accounting for the `i++` post-statement.
  - Never divide by a numeric config/stat (`wpm`) before asserting `wpm > 0`—in Go, converting `+Inf` to `time.Duration` overflows to `math.MinInt64` (negative), defeating minimum-delay clamps!
  - Never slice arbitrary user strings by byte index (`s[:4]`)—use `[]rune`.
- **What TO do:**
  - Match exact codes or separator-delimited prefixes (`t == "es" || strings.HasPrefix(t, "es-")`).
  - Leave `LastActiveDate = ""` for brand-new users with 0 verses, AND ensure `if streak.CurrentStreak == 0` promotes to `1` on first completion.
  - Decrement `i--` before `continue` (or use a `while`-style loop) when pausing, guard `wpm <= 0` before dividing, strip old prefixes before prepending evolution titles, and slice via `[]rune` (`truncateRunes`).
- **Fix applied:**
  - Fixed `isSpanishTranslation`, Day-1 streaks (in both `store_local.go` and `store_pg.go`), angel pause loops (`i--`), `wpm <= 0` guards, `SetGuardianWPMLock` `IsGuardian` check, `shiftWildDemonLocation` canonical-verse fallback, `EvolveLivingDemons` prefix stripping, and rune-safe truncation across `main.go`, `store.go`, `angel.go`, and `demon.go`.
  - Added `TestBatch3And4LogicAndAntiCheatRegressions` in `main_test.go`.

---

## Batch 5 — Frontend UX, Mobile Typing, PWA (`sw.js`) & Performance

### 5.1 Offline Sync `ReferenceError`, Premature Queue Deletion & Modal Live-Refresh Bug (`H10`, `H11`)

- **How it was found:** Tracing `sync_complete` in `index.html` showed it calling `updateStreakUI()`, which was never defined anywhere in the file, while `flushOfflineQueue()` deleted `localStorage.offline_queue` immediately upon `ws.send()` before the server acknowledged receipt. Searching for `classList.contains("active")` across `index.html` revealed 15 modal refresh checks testing `"active"` even though `openModal()` adds `"open"`.
- **Why it is an issue:** Every offline sync crashed `ws.onmessage` with a `ReferenceError` before merging book progress, and a dropped socket lost queued offline progress permanently. All 15 live-refresh hooks for the Angels, Sanctuary, and Demon Tracker modals were dead code—open modals never updated when tokens, unlocks, or demon spawns arrived.
- **What NOT to do:**
  - Never delete client-side durable queues (`localStorage` / `IndexedDB`) on send—only delete on explicit server acknowledgment (`sync_complete`).
  - Never duplicate magic CSS state class names (`"open"` vs `"active"`) across 15 manual checks.
- **What TO do:**
  - Use an explicit helper (`isModalOpen(modal)`) or consistent state class (`"open"`), and keep offline queues durable until the server confirms persistence.
- **Fix applied:**
  - Defined `updateStreakUI()`, moved `localStorage.removeItem("offline_queue")` into `sync_complete`, and changed all 15 modal live-refresh checks from `"active"` to `"open"` in `index.html`.

### 5.2 Mobile Virtual Keyboards, Double-Letter Keystroke Drops & "Watch Big Mike" Jump (`H12`, `M12`, `M13`)

- **How it was found:** Auditing `#hiddenInput` handlers in `index.html` showed only `keydown` (skipping `keyCode === 229`) and `compositionend` with **no `input` listener**, plus a 45ms same-key debounce (`e.key === lastProcessedChar && now - lastProcessedTime < 45`). Inspecting `btnWatchGlobalAngel` showed a hardcoded 300ms `setTimeout` sending a chapter-local verse number to `jump_verse` (which expects a 1-based book-global index and rejects uncompleted books). Inspecting `connect()`, `clearDemonEffects()`, and `admin.html`'s 5s `setInterval` revealed unguarded `JSON.parse`, leaked demon shroud timers, overlapping dashboard polls, and a `<select>` reset every 5s.
- **Why it is an issue:** Android virtual keyboards emit `key: "Unidentified"` / `keyCode: 229`, making typing completely unusable on mobile; fast desktop typists (>110 WPM) dropped consecutive identical letters (`ee`, `ll`, `tt`); "Watch Big Mike" always jumped to Chapter 1 or got rejected; malformed `localStorage` bricked app startup; and `admin.html`'s 5s refresh closed the Spawn Rank dropdown mid-selection.
- **What NOT to do:**
  - Never build a web typing input solely on `keydown` without an `input` event fallback for mobile soft keyboards, and never debounce consecutive identical characters by wall-clock time (use `e.repeat` instead).
  - Never chain two stateful WebSocket messages via `setTimeout(..., 300)` or pass chapter-local verse numbers to an endpoint expecting book-global indices.
  - Never call `JSON.parse(localStorage.getItem(...))` at top-level startup without `try/catch`, or fire `setInterval` async fetches without an in-flight guard and `document.hidden` check.
- **What TO do:**
  - Handle `e.repeat` on `keydown` and add an `input` listener for mobile keyboards; create an atomic server message (`watch_global_angel`) for cross-book jumps; wrap all storage/WS JSON parsing in `try/catch`; track and cancel `setTimeout` handles when switching state; guard polling loops with `inFlight` + `document.hidden`; and skip rebuilding `<select>` elements while focused or unchanged.
- **Fix applied:**
  - Added `#hiddenInput` `input` event support, replaced the 45ms same-char debounce with `if (e.repeat) return;`, added `watch_global_angel` in `main.go` + `index.html`, wrapped startup/WS `JSON.parse` in `try/catch`, added `safeWsSend()`, `Escape`-to-close modals, `spectator_state` handling, and tracked/cleared `demonEffectTimers` in `index.html`.
  - Added `dashboardInFlight` + `document.hidden` polling guard and focus/signature check in `populateSpawnRankDropdown` in `admin.html`.

### 5.3 Service Worker Hardening (`sw.js`) & O(1) Canonical Verse Indexing (`M11`, `Arch`)

- **How it was found:** Reviewing `sw.js` showed missing `url.origin === self.location.origin` and HTTP(S) scheme checks, unawaited/uncaught `cache.put`, duplicate precaching of `"/"` and `"/index.html"`, and a navigation fallback that could resolve to `undefined`. Profiling `store.go:getNextCanonicalVerse` showed an O(31,102) linear scan on every bot verse transition.
- **Why it is an issue:** Intercepting `chrome-extension://` or cross-origin requests causes `cache.put` unhandled rejections; returning `undefined` from `event.respondWith` throws a browser network error; and linear scanning 31,102 verses for Big Mike, Guardians, and up to 666 wild demons wastes substantial CPU.
- **What NOT to do:**
  - Never intercept all `fetch` events in a Service Worker without checking same-origin + `http:`/`https:` + skipping `/sw.js`, and never leave `cache.put` outside `event.waitUntil` without `.catch`.
  - Never linearly scan a static 31,102-element slice in a hot loop when an index map can be built once at startup.
- **What TO do:**
  - Filter Service Worker fetches strictly to same-origin `http(s):` GET requests, wrap `cache.put` in `event.waitUntil(...catch(() => {}))`, bump cache versions on deploys, and always return a valid `Response` fallback.
  - Precompute immutable lookup maps (`TranslationData.VerseIndex`) once at startup for O(1) lookups.
- **Fix applied:**
  - Hardened `sw.js` (`CACHE_NAME = "elespe-v2"`, same-origin/scheme/sw.js filter, `event.waitUntil` + `.catch`, guaranteed `Response` fallback, deduplicated precache).
  - Added precomputed `TranslationData.VerseIndex` in `store.go` / `main.go`, reducing `getNextCanonicalVerse` from O(31,102) to O(1).
  - Added `TestBatch5FrontendAndPerfRegressions` in `main_test.go`.

---

## Batch 6 — UI/UX Polish, Multi-Tenant Isolation, Multi-Translation Parity & Offline Resilience

After stabilizing security and correctness in Batches 1–5, a product & UX audit surfaced architectural bottlenecks affecting user feel, multi-user isolation, non-KJV players, PostgreSQL scale, and offline playability.

### 6.1 Multi-User Boss Raid Pointer Collision & Store Correctness (`store.go`, `store_local.go`, `store_pg.go`, `main.go`)

- **How it was found:** Tracing concurrent Boss Raid strikes in `main.go` revealed `activeStore.RecordBossStrike(ctx, ...)` had no `raidID` parameter and instead mutated a single global pointer (`s.data.BossRaid` in `localStore`, `s.activeBossRaidID` in `postgresStore`) overwritten every time any other user called `GetBossRaidForLevel`. Auditing `localStore` and `postgresStore` also caught `AddFavorite` assigning `ID: len(list) + 1` (ID collisions after deletions) and `GetRecentChat` matching `channel == "global"` against every book channel (`OR $1 = 'global'`).
- **Why it is an issue:** If User A was fighting Apollyon (Level 4) while User B opened Big Mike (Level 1), User A's next strike secretly hit Big Mike instead of Apollyon. Duplicate favorite IDs broke UI deletion/keying, and opening Global Chat leaked book-specific conversations into the global room.
- **What NOT to do:**
  - Never track per-session or per-tier state in a single mutable global "last active ID" pointer on a shared `Store`.
  - Never synthesize unique IDs from `len(slice) + 1` when elements can be deleted.
  - Never use `OR $1 = 'global'` in a channel filter unless you intentionally want a firehose of every private/book room.
- **What TO do:**
  - Always pass the explicit entity ID (`raidID`) from the caller (`RecordBossStrikeForRaid`) while preserving legacy signatures only as thin compatibility shims.
  - Compute `maxID + 1` (or use a database sequence / UUID) for list item IDs, and filter chat strictly by exact channel equality.
- **Fix applied:**
  - Added `RecordBossStrikeForRaid(ctx, raidID, ...)` to `Store`, `localStore`, and `postgresStore`, and updated `main.go` to pass `activeBossRaid.ID`.
  - Switched `localStore.AddFavorite` to `maxID + 1`, tightened `GetRecentChat` channel matching in both `localStore` and `postgresStore`, added `LIMIT 100` to `GetDailyRaceResults`, and replaced correlated full-table `COUNT(*)` subqueries in `postgresStore.GetUserAnalytics` with a bounded 2,000-row CTE + `truncateRunes`.

### 6.2 Multi-Translation Wild Demon Parity (`demon.go`)

- **How it was found:** Reviewing `DemonManager.GetWildDemonAt` and `CheckOrSpawnWildDemonForUser` showed strict `d.Translation == trans` matching, while all default and periodic wild demons spawned exclusively on `"kjv"`.
- **Why it is an issue:** Players reading ESV, NIV, NLT, HCSB, ASV, BBE, or Spanish RVR1909 almost never encountered world demons or unlocked the Demon Tracker despite playing the exact same Bible verses.
- **What NOT to do:** Never lock world-wide canonical encounters to a single default translation key when the underlying entity is keyed by `(BookName, Chapter, Verse)`.
- **What TO do:** Match by exact `(Translation, BookName, Chapter, Verse)` first, fall back to matching canonical `(BookName, Chapter, Verse)` across translations, and localize the returned encounter's `Translation` and `Text` to the player's active translation.
- **Fix applied:** Updated `GetWildDemonAt` and `CheckOrSpawnWildDemonForUser` in `demon.go` to support cross-translation encounters with localized verse text, verified by `TestBossRaidIsolationFavoritesChatAndCrossTranslationDemons`.

### 6.3 Focal Typing Canvas, Simple/Quest Mode, Light Mode Contrast & True Offline Typing (`index.html`, `admin.go`)

- **How it was found:** Auditing `index.html` showed excessive visual clutter around the typing stage (nested borders, neon gradients, low-contrast pale-grey light mode), layout-thrashing `left`/`top` ghost cursors, 1,000+ unbatched DOM appends in `#jumpModal`, broken `Escape` modal dismissal (querying `.modal-overlay.active` instead of `.modal-backdrop.open`), and an offline flow that queued completions without caching verses so users got stuck on the same verse once disconnected. In `admin.go`, PostgreSQL mode returned empty analytics arrays (`[]`) instead of querying `typing_sessions` and `users`.
- **Why it is an issue:** The core value of a Bible typing trainer is calm, legible Scripture typing; heavy RPG chrome alienates readers who just want distraction-free Scripture typing, and an offline PWA that cannot advance to the next cached verse breaks offline utility.
- **What NOT to do:**
  - Never animate cursors with `left`/`top` when GPU-composited `transform: translate3d(...)` avoids layout reflow.
  - Never append thousands of modal buttons directly to the live DOM without a `DocumentFragment`, or diverge CSS class names between markup and keyboard handlers.
  - Never wipe the active verse reference to `"Reconnecting..."` on transient socket disconnects.
- **What TO do:**
  - Center the UI on a clean focal typing stage with readable typography (`A-/A+` controls), warm accessible light-mode contrast, and an explicit **Simple / Quest mode toggle** (`#btnExperienceMode`, `body.simple-mode`).
  - Cache loaded verses locally in `localStorage` (`saveOfflineVerseCache` / `renderOfflineCachedVerse`) so offline users can keep completing and navigating cached Scripture while seeing live queued sync counts.
- **Fix applied:**
  - Flattened and refined the typing canvas, light-mode parchment palette, calm bottom dock, `A-/A+` sizing, `translate3d` ghost cursors, `DocumentFragment` + quick-jump input in `#jumpModal`, fixed `Escape` modal dismissal, added `#btnExperienceMode` (Simple vs. Quest mode), and implemented local offline Scripture caching with queued sync status in `index.html`.
  - Completed PostgreSQL admin analytics (`GetAdminAnalytics`) in `admin.go` and expanded regression suites in `concurrency_store_test.go` and `frontend_assets_test.go`.

---

## Golden Rules Checklist for Future Projects

Use this quick checklist during design and PR review to avoid repeating any of these bug classes:

1. **Auth & Sessions**
   - Hash passwords in **one** place only; verify `register -> login -> bad password` end-to-end.
   - Verify HMAC/JWT tokens on **every** reconnect (including guests), never rely on `!IsOnline` as ownership proof, and make every account/progress merge strictly **idempotent**.
   - Keep admin cookies `HttpOnly`, `SameSite=Strict`, `Secure`, tightly path-scoped (`/api/admin`), and never echo raw session tokens in JSON responses or debug exports.
2. **XSS & Web Security**
   - Use `textContent` (never `innerHTML`) for user-influenced strings; validate CSS colors with a strict hex regex instead of HTML escaping.
   - Serve explicit `Content-Security-Policy`, `X-Content-Type-Options`, and `X-Frame-Options` headers on every HTML route, and block internal assets from static file servers.
   - Wrap all HTTP JSON bodies in `http.MaxBytesReader`, parse proxy IPs from the rightmost trusted hop, and never run `bcrypt` or I/O while holding a shared mutex.
3. **Concurrency & Persistence**
   - Run `go test -race -count=1 ./...` in CI on every commit.
   - Route all mutations/reads of shared objects (`Client`, `Bot.Info`) through their owning manager's lock, and return deep copies across lock boundaries.
   - Always implement graceful `SIGINT`/`SIGTERM` shutdown with HTTP timeouts and flush serialization (`flushMu`), re-queue failed write-behind batches, and distinguish `pgx.ErrNoRows` from transient DB errors.
   - Never perform synchronous blocking socket writes inside a central Hub event loop; use per-client bounded channels and writer goroutines.
   - Bound every in-memory cache, history map, and background goroutine pool, and use atomic counters + generation fencing (`loopGen`) instead of timestamp modulo IDs.
4. **Game Logic & Client-Server Contracts**
   - Keep scoring, WPM, combat damage, feature flags, and unlock checks **server-authoritative** with rate limits and finite numeric bounds (`NaN`/`Inf` safe).
   - Use pointer types (`*int`, `*bool`) for optional partial-update fields, rune-safe slicing for UTF-8, and exact/delimited matching for language/translation codes (`es` vs `esv`).
   - Parse embedded JS (`node` / `vm.Script`) in CI, test mobile `input` events alongside `keydown`, keep offline queues until server ack, and always guard `JSON.parse` and `setInterval` fetches.
