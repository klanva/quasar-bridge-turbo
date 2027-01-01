# Unbreakable Dialogue Memory Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Give the speaker a large, resilient live conversation memory (`3600s / 40 turns / 16 384 chars`) that survives `fastpath` replies, playback/action commands, and bridge restarts without extra flash writes or disabling `StreamingTTS`.

**Architecture:** Extend `internal/dialogue` with larger validated turn bounds (`1..100`) and startup hydration (`Hydrate` / `HydrateDefault`), add an anonymous speaker hash plus bounded 256 KiB tail reader to `internal/journal`, preserve active `llm` dialogue across non-topical `fastpath`/`speaker_playback`/`yandex_actions`/`playback`/`airplay` turns in `internal/bridge`, and wire startup hydration + updated Turbo profile defaults in `cmd/quasar-bridge`.

**Tech Stack:** Go 1.27 (`encoding/json/v2`, stdlib only), existing `internal/dialogue`, `internal/journal`, `internal/bridge`, `cmd/quasar-bridge`.

**Spec:** `docs/superpowers/specs/2027-01-01-dialogue-memory-design.md`

## Global Constraints

- Zero extra NAND flash writes on Mini 2: hydrate exclusively by reading the tail (`<= 256 KiB`) of the existing `conversations.jsonl` once at startup.
- Keep `assistant_tools.enabled = false` and `StreamingTTS` + `SpeculativeASR` fully intact; zero extra latency on the hot voice path.
- Never log raw device IDs: `journal.Event.Speaker` must store only the anonymous SHA-256 `dialogue.SpeakerKey` hash.
- Preserve 100% upstream test compatibility, including `TestExplicitNewRouteEndsLocalDialogue` and `TestExplicitRouteOverridesHomeFollowup`.
- Keep `python scripts/check-public-tree.py` at 0 issues (no private IPs, personal city literals, or broken Markdown links).

## Review Focus

1. **Mid-line seek in `conversations.jsonl` > 256 KiB:** seeking `size - maxBytes` lands inside a JSON line — must discard bytes up to the first `\n` and cleanly parse all subsequent complete lines (tested in Task 2).
2. **Truncated/corrupt JSONL line after sudden power cut:** malformed lines in the tail must be skipped silently without failing hydration or blocking startup (tested in Task 2).
3. **Reset phrase inside journal tail:** turns preceding `"Начни новый разговор"` (any `dialogue.IsReset` phrase) must be discarded during hydration so old topics do not resurrect after restart (tested in Task 1).
4. **Fastpath calculation followed by continuation:** *«Сколько будет 15 плюс 27»* → *«Прибавь ещё 8»* must preserve and commit the fastpath turn into `llm` dialogue and bypass `AnswerCache` on continuation markers (tested in Task 3).
5. **Topical cloud switch vs side-commands:** *«Какая погода сегодня»* (`yandex_services`) must still clear local dialogue, while *«Спасибо»* (`fastpath`), *«Громче»* / *«Следующую»* (`speaker_playback`), and *«Поставь таймер»* (`yandex_actions`) must preserve it (tested in Task 3).

---

### Task 1: Dialogue Bounds and Startup Hydration API

**Files:**
- Modify: `internal/dialogue/dialogue.go:25-170`
- Test: `internal/dialogue/dialogue_test.go`

**Interfaces:**
- Consumes: existing `Store`, `Config`, `IsReset`, `WithSpeaker`, `SpeakerKey`.
- Produces:
  - `type RestoredTurn struct { User, Answer string; At time.Time }`
  - `func (s *Store) Hydrate(speakerKey string, turns []RestoredTurn) int`
  - `func (s *Store) HydrateDefault(turns []RestoredTurn) int`
  - Updated `Config.Validate()` allowing `MaxTurns` `1..100`.

- [ ] **Step 1: Write failing tests in `internal/dialogue/dialogue_test.go`**

Add `TestConfigValidationAllowsUpTo100Turns` (asserting `MaxTurns: 40` and `MaxTurns: 100` pass while `101` fails) and `TestStoreHydrateRespectsTTLResetBoundsAndDefaultClaim` asserting:
- Expired tail (last turn older than `TTLSeconds`) is ignored (`Hydrate` returns `0`).
- Turns before a `dialogue.IsReset` user utterance (*«Начни новый разговор»*) are dropped, keeping only post-reset turns.
- Turns are trimmed to `MaxTurns` and `MaxChars`.
- `HydrateDefault` populates the first speaker calling `View`/`Begin` when that speaker has no live entry, is consumed once (a second speaker does not inherit it), and never overwrites a speaker that already has live turns.

- [ ] **Step 2: Run tests to verify failure**

Run: `go test -count=1 -run 'TestConfigValidation|TestStoreHydrate' ./internal/dialogue`
Expected: FAIL (compile error: `RestoredTurn` / `Hydrate` / `HydrateDefault` undefined).

- [ ] **Step 3: Implement bounds and hydration in `internal/dialogue/dialogue.go`**

- Update `Config.Validate()` upper bound on `MaxTurns` from `20` to `100`.
- Add `defaultTurns []turn` and `defaultAt time.Time` fields on `Store`.
- Implement `Hydrate(speakerKey string, turns []RestoredTurn) int` and `HydrateDefault(turns []RestoredTurn) int` sharing a private `normalizeRestored(turns []RestoredTurn) ([]turn, time.Time)` helper that:
  - discards turns with empty `User` or `Answer`;
  - cuts off everything at and before any `IsReset(t.User)`;
  - returns empty if the final turn is older than `s.cfg.TTLSeconds`;
  - trims from the front to satisfy `s.cfg.MaxTurns` and `s.cfg.MaxChars`;
  - stores resulting `[]turn` with `route: "llm"`.
- In `View` and `Begin`, if `s.entries[k] == nil` and `len(s.defaultTurns) > 0` and not expired (`s.now().Sub(s.defaultAt) < TTL`), claim `s.defaultTurns` into `s.entries[k]` (setting `e.at = s.defaultAt`) and clear `s.defaultTurns` so it is claimed at most once.

- [ ] **Step 4: Run dialogue tests**

Run: `go test -count=1 ./internal/dialogue`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add internal/dialogue/dialogue.go internal/dialogue/dialogue_test.go
git commit -m "feat(dialogue): support 100-turn bounds and startup hydration"
```

---

### Task 2: Journal Speaker Tag and Bounded 256 KiB Tail Reader

**Files:**
- Create: `internal/journal/hydrate.go`
- Create: `internal/journal/hydrate_test.go`
- Modify: `internal/journal/journal.go:34-46`
- Modify: `internal/bridge/conversation.go:13-112`
- Test: `internal/bridge/conversation_test.go`

**Interfaces:**
- Consumes: `dialogue.WithSpeaker`, `dialogue.SpeakerKey` (in `internal/bridge/conversation.go`).
- Produces:
  - `journal.Event.Speaker string` (`json:"speaker,omitempty"`).
  - `type RecentTurn struct { User, Answer string; At time.Time }` in `internal/journal`.
  - `func ReadRecentTurns(path string, maxBytes int64, maxAge time.Duration) (map[string][]RecentTurn, error)` in `internal/journal`.

- [ ] **Step 1: Write failing tests**

- In `internal/journal/hydrate_test.go`, add `TestReadRecentTurnsTailSeekCorruptLinesAndIsolation` covering:
  - File larger than `maxBytes` where seeking lands mid-line (verifies partial first line is skipped cleanly and later turns parse).
  - Malformed/truncated JSON line in the tail (skipped without error).
  - Pairs `transcript` + final `response` (ignoring `progress` events and `route != "llm"`).
  - Groups turns by `speaker` key (empty `speaker` grouped under `""`).
  - Drops turns whose timestamp is older than `now - maxAge`.
  - Non-existent file returns `(nil, nil)`.
- In `internal/bridge/conversation_test.go`, add assertion that `conversation.clientFrame` records anonymous `Speaker` hash (not raw device ID) when `Application.DeviceId` is present.

- [ ] **Step 2: Run tests to verify failure**

Run: `go test -count=1 ./internal/journal ./internal/bridge -run 'TestReadRecentTurns|TestConversation'`
Expected: FAIL (`ReadRecentTurns` and `Event.Speaker` undefined).

- [ ] **Step 3: Implement `Event.Speaker`, `conversation` tagging, and `internal/journal/hydrate.go`**

- Add `Speaker string` (`json:"speaker,omitempty"`) to `journal.Event`.
- In `internal/bridge/conversation.go`, compute `scope` from `req.GetApplication().GetDeviceId()` / `GetUuid()` (matching `native.go:702`), hash via `dialogue.SpeakerKey(dialogue.WithSpeaker(context.Background(), scope))`, store on `turn`, and attach to `e.Speaker` in `emit()`.
- Implement `ReadRecentTurns(path string, maxBytes int64, maxAge time.Duration) (map[string][]RecentTurn, error)` in `internal/journal/hydrate.go`:
  - `os.ErrNotExist` -> `(nil, nil)`.
  - If `fileSize > maxBytes`, `Seek(fileSize-maxBytes, io.SeekStart)` and drop bytes up to the first `\n`.
  - Scan line-by-line (skipping malformed lines), collect per-`request` `{user, answer, route, speaker, at}` preserving chronological order of completion, emit completed `route == "llm"` pairs with non-empty `user` and `answer` within `maxAge` (including `response` turns whose `route` was logged on the `route` event for the same `request`, as well as `fastpath` responses).

- [ ] **Step 4: Run tests**

Run: `go test -count=1 ./internal/journal` and `go test -count=1 -run 'TestConversation' ./internal/bridge`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add internal/journal/journal.go internal/journal/hydrate.go internal/journal/hydrate_test.go internal/bridge/conversation.go internal/bridge/conversation_test.go
git commit -m "feat(journal): tag anonymous speaker hash and read recent dialogue tail"
```

---

### Task 3: Unbreakable Dialogue Preservation, Fastpath Commit, and Continuation Protection

**Files:**
- Modify: `internal/bridge/engine.go:214-225,320-342`
- Modify: `internal/bridge/fastpath.go:128-150`
- Test: `internal/bridge/dialogue_test.go`

**Interfaces:**
- Consumes: `dialogue.Store.Commit`, `dialogue.Snapshot`, `RouteDecision`.
- Produces:
  - `preservesDialogue(decision RouteDecision, snapshot dialogue.Snapshot) bool` in `internal/bridge/engine.go`.
  - Updated `hasRussianAnaphora(text string) bool` in `internal/bridge/fastpath.go`.

- [ ] **Step 1: Write failing tests in `internal/bridge/dialogue_test.go`**

Add `TestSideCommandsAndFastpathPreserveDialogue` asserting:
1. LLM turn → `fastpath` (*«Спасибо»*) → follow-up LLM turn STILL receives prior LLM history.
2. LLM turn → `speaker_playback` (*«Громче»*, *«Следующую»*) → follow-up LLM turn STILL receives prior LLM history.
3. LLM turn → `yandex_actions` (*«Поставь таймер на 5 минут»*) → follow-up LLM turn STILL receives prior LLM history.
4. `fastpath` calculation (*«Сколько будет 15 плюс 27»* → *«42.»*) → *«Прибавь ещё 8»* receives the fastpath question/answer in `messages` and does NOT hit `AnswerCache`.
5. Existing `TestExplicitNewRouteEndsLocalDialogue` (*«какая погода сегодня»* via `yandex_services`) and `TestExplicitRouteOverridesHomeFollowup` continue to PASS unchanged.

- [ ] **Step 2: Run tests to verify failure**

Run: `go test -count=1 -run 'TestSideCommandsAndFastpathPreserveDialogue|TestExplicitNewRouteEndsLocalDialogue|TestExplicitRouteOverridesHomeFollowup' ./internal/bridge`
Expected: FAIL (`TestSideCommandsAndFastpathPreserveDialogue` loses history on `fastpath` and `speaker_playback`).

- [ ] **Step 3: Implement `preservesDialogue`, fastpath commit, and expanded continuation cues**

- In `internal/bridge/engine.go`:
  - Define `preservesDialogue(decision RouteDecision, snapshot dialogue.Snapshot) bool`: returns `true` when `snapshot.Route == "llm"` and (`decision.Route == "fastpath"` || `decision.Route == "playback"` || `decision.Route == "airplay"` || `decision.Rule == "speaker_playback"` || `decision.Rule == "yandex_actions"`).
  - Gate `e.dialogue().Clear(ctx, ticket)` at line 215 with `&& !preservesDialogue(decision, snapshot)` (and also skip clearing when `route == "fastpath"` and `snapshot.Route == ""`).
  - In `case "fastpath":` (and the `TryFastPath` branch inside `case "llm":`), when `!isSpeculativeRun(ctx)` and `(snapshot.Route == "" || snapshot.Route == "llm")`, call `e.dialogue().Commit(ctx, ticket, text, ans, false)` before returning `Resolution{Route: "llm", Answer: ans, fastPath: true}`.
- In `internal/bridge/fastpath.go`:
  - Expand `hasRussianAnaphora` with prefixes `"а если"`, `"короче"`, `"проще"`, `"повтори"`, `"прибавь"`, `"вычти"`, `"умножь"`, `"раздели"` and tokens `"короче"`, `"проще"`, `"по-другому"`, `"другой"`, `"другую"`, `"другие"`, `"вариант"`, `"варианты"`, `"прибавь"`, `"вычти"`, `"умножь"`, `"раздели"`, `"перефразируй"`, `"уточни"`.

- [ ] **Step 4: Run full bridge test suite**

Run: `go test -count=1 ./internal/bridge`
Expected: PASS (all existing + new tests green).

- [ ] **Step 5: Commit**

```bash
git add internal/bridge/engine.go internal/bridge/fastpath.go internal/bridge/dialogue_test.go
git commit -m "fix(dialogue): preserve context across fastpath and speaker side-commands"
```

---

### Task 4: Startup Hydration Wiring, Calibrated Turbo Profile, Docs, and Live Mini 2 Deploy

**Files:**
- Modify: `cmd/quasar-bridge/main.go:315-360` (and locate `logs.Configure` call)
- Modify: `cmd/quasar-bridge/tune.go:326-332`
- Modify: `cmd/quasar-bridge/config_tools.go:47-50`
- Modify: `cmd/quasar-bridge/tune_test.go:120-128`
- Modify: `docs/openapi-v0.8.0.yaml:1455-1460`

**Interfaces:**
- Consumes: `journal.ReadRecentTurns`, `dialogue.Store.Hydrate`, `dialogue.Store.HydrateDefault`, `dialogue.RestoredTurn`.
- Produces: `hydrateDialogueFromJournal(store *dialogue.Store, logCfg journal.Config, dlgCfg dialogue.Config) int` in `cmd/quasar-bridge/main.go`.

- [ ] **Step 1: Write failing test in `cmd/quasar-bridge/tune_test.go`**

- Update `TestTuneBridgeConfig` to assert `TTLSeconds == 3600`, `MaxTurns == 40`, `MaxChars == 16384`.
- Add `TestHydrateDialogueFromJournal` writing a temp JSONL file with 2 fresh `llm` turns (1 tagged speaker, 1 legacy untagged) + 1 expired turn, calling `hydrateDialogueFromJournal`, and verifying both tagged and legacy turns are available immediately in `dialogue.Store`.

- [ ] **Step 2: Run tests to verify failure**

Run: `go test -count=1 -run 'TestTuneBridgeConfig|TestHydrateDialogueFromJournal' ./cmd/quasar-bridge`
Expected: FAIL.

- [ ] **Step 3: Implement wiring, defaults, and metadata**

- In `cmd/quasar-bridge/main.go`: add `hydrateDialogueFromJournal` reading up to `256 << 10` bytes with `maxAge = time.Duration(dlgCfg.TTLSeconds) * time.Second`, calling `store.Hydrate` for non-empty speaker keys and `store.HydrateDefault` for `""`, logging `slog.Info("dialogue_context_hydrated", "turns", restored)` when `restored > 0`. Invoke once on startup when `cfg.DialogueContext.Enabled && cfg.ConversationLog.Enabled`.
- In `cmd/quasar-bridge/tune.go`: update `dialogue_context` in `patchBridgeConfigTurbo` to `ttl_seconds: 3600`, `max_turns: 40`, `max_chars: 16384`.
- In `cmd/quasar-bridge/config_tools.go` and `docs/openapi-v0.8.0.yaml`: update `dialogue_context.max_turns` description to `1..100`.

- [ ] **Step 4: Run verification suite, build ARM64 binary, commit, and push**

- Run `python scripts/check-public-tree.py` (expect 0 issues).
- Run `go test -count=1 ./internal/dialogue ./internal/journal ./internal/bridge ./internal/wire ./internal/fastpath` and `go test -count=1 -run 'TestTune|TestHydrateDialogueFromJournal' ./cmd/quasar-bridge`.
- Cross-compile `GOOS=linux GOARCH=arm64 CGO_ENABLED=0` `go vet ./...` and `go build -trimpath -ldflags '-s -w -X github.com/skrashevich/quasar-bridge/internal/update.Version=0.8.2' -o dist/quasar-bridge-slim-linux-arm64 ./cmd/quasar-bridge`.
- Commit spec, plan, and Task 4 changes; push to `origin/main` and monitor GitHub CI.

- [ ] **Step 5: Deploy to idle Mini 2 and verify live identity**

- Verify `ALSA: closed` before touching the speaker.
- Upload new ARM64 binary atomically, run `-tune bridge-config -tune-city "Санкт-Петербург"`, restart via `control.sh`, and confirm live `PID`, matching `SHA-256` on `/proc/$PID/exe`, `dialogue_context` (`3600 / 40 / 16384`), `nice = -5`, and `status = ok`.
