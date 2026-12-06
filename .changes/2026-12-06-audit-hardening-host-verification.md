# 2026-12-06 — Audit-hardening branch: verification & regression repair

Branch: `agent/audit-p0-hardening` (+10 commits over `main` `171a45e`)
Follow-up to `.changes/2026-11-22-audit-hardening-and-modernization.md`, which
ended with "Must run on host before merging: `CGO_ENABLED=1 go test -race ./...`,
`npm run check && npx vitest run && npm run build`". This document is the result
of running exactly those commands, and of repairing what they found.

## 1. Host verification (all executed, not assumed)

| Command | Result |
|---|---|
| `go build ./...` | exit 0 |
| `go vet ./...` | no issues |
| `CGO_ENABLED=1 go test -race -count=1 ./...` | **1893 passed, 0 failed**, 58 packages |
| `npm run check` (svelte-check) | 0 errors, 1 warning |
| `npm test` (node TAP + vitest) | **118/118 passed**, 14 files |
| `npm run build` (adapter-static) | exit 0 |

The branch did NOT pass on the first run. `go test -race` reported 8 failures
and `vitest` 1 failure; every one was reproduced on the branch and re-run on
`main`, where all of them pass. So they were new regressions introduced by the
hardening commits, not pre-existing flakiness. They are fixed here.

## 2. Regressions found and fixed

**2.1 `FOREIGN KEY constraint failed` while seeding `discovered_models`**
(`bugfix_audit_test.go`). The branch enabled `_foreign_keys=ON` (a real P0 fix —
`discovered_models.connection_id` references `connections(id)`), so a test that
inserted the child row without a parent now fails. Fixed by seeding the parent
connection first. The constraint is correct; the test fixture was not.

**2.2 `TestWebhookCreate_NoActionField` 400** (`handlers_rest_test.go`). The test
posted `http://127.0.0.1:9/hook`, which the new SSRF guard correctly rejects.
Fixed by pointing the fixture at a public URL: the test is about persisting a
webhook posted without an `action` field, not about SSRF.

**2.3 Auth-prefix coercion sent `Bearer sk-…` on custom headers**
(`handlers_parity.go`, `default_provider.go`, `proxy_provider_parity_test.go`).
This is a real user-visible bug, not just a test disagreement. The branch fixed
`proxy.go` and `DefaultProvider.Prepare` to only default an empty `AuthPrefix` to
`"Bearer "` when the header is `Authorization`, but two places were missed:

- `testModelOnce` (the dashboard **Test** button) still sent `x-api-key: Bearer sk-…`,
  which Anthropic/Gemini reject — the button reported a false auth failure while
  the lane worked in real traffic.
- `TestT2_Parity_CustomAuthHeader` still asserted the old "faithful quirk"
  (`Bearer sk-test-key`), i.e. it locked the bug in.

Both fixed. Live data agrees with the new behaviour: all 51 connections in the
prod snapshot store `auth_header='Authorization'`, so no existing connection
changes how it authenticates — only the ones with a custom header, which were
broken before.

**2.4 `TestHandleStreamFailureDoesNotRetryUnclassifiedError` /
`TestClassifyStreamFailureKeepsQoderTaxonomy`** (`stream_commit_test.go`). The
branch deliberately made generic transport errors retryable pre-commit
(`classifyStreamFailure` returns `stream_error`/retryable for a non-Qoder
error), because a raw 429/EOF used to stop the candidate loop. Two older tests
asserted the opposite and began contradicting the branch's own new test
(`reliability_p0_test.go: TestClassifyStreamFailure_GenericErrorIsRetryable`).
Rewritten to test both policies without contradicting: a genuinely non-retryable
taxonomy entry (`context.DeadlineExceeded`) must not consume the pool, an
unclassified transport error before the commit must fail over, and the Qoder
taxonomy (`upstream_queue` retryable, `credit_limit` not) is preserved verbatim.

**2.5 Frontend: `Copy Full Key` test** (`connections-workflow.test.ts`). The
branch removed the misleading copy action for masked keys (correct) but left the
vitest assertion demanding it. Flipped to assert the button is absent.

**2.6 Data races in the failover test harness** (`proxy_auth_failover_test.go`,
`webhook_test.go`). `-race` flagged the tests, not the product: stub handlers ran
`*hits++` / `append(*paths, …)` on HTTP goroutines while the test goroutine read
them. Fixed with a `stubMu` and accessor helpers (`stubBump`/`stubHits`/
`stubPath`/`stubPaths`). These races also exist on `main` but never fire there
because those tests fail earlier on the branch-only assertions.

**2.7 TTFT reported `count 0` for the busiest lane** (`stream_commit.go`,
`proxy.go`). The branch added TTFT metrics + `X-Lintasan-TTFT-Ms`. On
CommandCode Alpha — the `core` lane on this deployment — the 200 is written
*before* the first token (it must be: CC reports failures inside a 200), so
`WriteFrame` never saw `!statusWritten` and never recorded a sample. The
histogram therefore claimed "no data" for the lane that carries the traffic.
Fixed by extracting `noteFirstContentFrame()`, calling it from the CC pump on the
first text/reasoning/tool delta, and keeping the header on the gated lanes only
(a late header would be a lie: the response status already left). Pinned by
`TestTTFTRecordedOnGatedLaneKeepsHeader`.

## 3. End-to-end evidence on an isolated instance

Prod binary path `./lintasan` was never touched. The candidate ran on `:20991`
against a `sqlite3 .backup` snapshot of the prod DB (`chmod 700/600`), which is
the procedure in the `lintasan-development` skill.

P0 gates — all PASS (`/tmp/p0-gate-check.py`, re-runnable):

| Check | Observed |
|---|---|
| `/health` public, `/api/{keys,settings,backup}`, `/metrics` 401 without credentials | 401 each |
| `/v1/chat/completions` 401 without credentials | 401 |
| master key works on the data plane | 200 + real completion |
| dashboard-issued key reaches `/v1/*` but 403 on every admin route | 403 ×5, 200 on `/v1/models` |
| `X-Lintasan-Reflect-Verify: pytest:…` | **403**, no file written |
| webhook to `169.254.169.254`, `127.0.0.1`, `localhost` | 400 each (SSRF guard) |
| shadow mirroring / MCP federation empty by default | `{"data":[]}` |

Feature evidence, all against real upstreams on the snapshot:

- **Shadow mirroring**: enabled via `/api/settings`, one streamed request →
  `/api/shadow/comparisons` recorded 1 row (primary 3386 ms, projected savings 0).
- **Virtual API keys**: created key works on `/v1/*`, 403 on `/api/settings`.
- **MCP 2025-03-26**: `initialize` negotiated `protocolVersion: 2025-03-26`,
  `resources/list` → `{"resources":[]}`, `DELETE /mcp` → 204.
- **Prompt optimizer** really rewrites: `"I would like you to In order to fix
  this, please make sure to run the tests."` → `"To fix this, run the tests."`
  (76 → 27 chars).
- **TTFT**: after the fix, streaming one CC request moved
  `lintasan_llm_ttft_seconds_count` from 0 to 1 (sum 2.06 s).

## 4. State

- **Code fixed**: yes — build, vet, 1893 Go tests with `-race`, 118 frontend
  tests, static build all green on the host.
- **Proven in isolation**: yes — the table above, on a prod snapshot, prod
  untouched (`/health` still `v0.29.3-299-g7d624eb` throughout).
- **Live in prod**: **not yet**. Deploying is a separate, approval-gated step
  (`make deploy`), and the branch is still unmerged. Nothing has been restarted.

## 5. Not done (deliberately)

- 17 unmerged branches besides this one (`agent/cliproxy-*`, `agent/antigravity-tools`,
  `agent/lintasan-chat`, …) — several are 99 commits behind `main` and are stale
  rather than pending. Triage belongs in its own task; silently folding them into
  this merge would be wrong.
- `agent/audit-p0-hardening` is 10 commits over `main` with no merge commits, so
  it merges fast-forward. Not done in this run to keep the diff reviewable.
