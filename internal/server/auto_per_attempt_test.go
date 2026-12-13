package server

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/sanhaji182/lintasan-go/internal/config"
)

// ─────────────────────────────────────────────────────────────────────────────
// Task 6 — every attempt sends ITS OWN candidate's model id.
//
// WHY THIS FILE EXISTS SEPARATELY FROM auto_candidates_test.go:
// auto_candidates_test.go proves the candidate LIST is wide (many models per
// connection). That is only half the fix. The retry loop used to carry a single
// request-wide `resolvedModel` and send it to every connection, so widening the
// list without fixing attribution would have sprayed connection A's model name at
// connection B — a silent wrong-model regression, strictly worse than the original
// bug because the caller gets an answer from a model they did not pick.
//
// These tests drive a REAL HTTP handler against mock upstreams that RECORD the
// model they were asked for, so the assertion is on observed wire traffic rather
// than on internal bookkeeping.
// ─────────────────────────────────────────────────────────────────────────────

// modelRecorder is an upstream that records the `model` field of every chat
// request and answers with a fixed status.
type modelRecorder struct {
	*httptest.Server

	mu     sync.Mutex
	models []string
	paths  []string
}

func newModelRecorder(t *testing.T, status int) *modelRecorder {
	t.Helper()
	mr := &modelRecorder{}
	mr.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body struct {
			Model string `json:"model"`
		}
		_ = json.Unmarshal(raw, &body)

		mr.mu.Lock()
		mr.models = append(mr.models, body.Model)
		mr.paths = append(mr.paths, r.URL.Path)
		mr.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if status == http.StatusOK {
			json.NewEncoder(w).Encode(map[string]any{
				"id":    "chatcmpl-rec",
				"model": body.Model,
				"choices": []map[string]any{
					{"index": 0, "message": map[string]string{"role": "assistant", "content": "ok"}, "finish_reason": "stop"},
				},
				"usage": map[string]int{"prompt_tokens": 1, "completion_tokens": 1, "total_tokens": 2},
			})
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"message": "upstream failure"}})
	}))
	t.Cleanup(mr.Close)
	return mr
}

// chatModels returns the models this upstream was asked for, or nil for none.
func (mr *modelRecorder) chatModels() []string {
	mr.mu.Lock()
	defer mr.mu.Unlock()
	out := make([]string, 0, len(mr.models))
	for i, m := range mr.models {
		// A /models probe or a health check would land on the same server; only
		// chat requests carry the model we care about, and both are logged, so
		// filter by the path we recorded alongside.
		if i < len(mr.paths) && strings.Contains(mr.paths[i], "chat") {
			out = append(out, m)
		}
	}
	return out
}

// addAutoConnection seeds one active connection pointing at baseURL.
func addAutoConnection(t *testing.T, s *Server, id, baseURL string, priority int) {
	t.Helper()
	if _, err := s.db.Conn().Exec(`
		INSERT INTO connections (id, name, base_url, api_key, format, chat_path, auth_header, auth_prefix, is_active, priority)
		VALUES (?, ?, ?, ?, 'openai', '/v1/chat/completions', 'Authorization', 'Bearer ', 1, ?)`,
		id, id, baseURL, "sk-"+id, priority,
	); err != nil {
		t.Fatalf("seed connection %s: %v", id, err)
	}
}

// autoChat drives one non-streaming chat request through the real handler with
// auto-routing machinery neutralised except the parts under test.
func autoChat(t *testing.T, p *ProxyHandler, model string) *httptest.ResponseRecorder {
	t.Helper()
	body := fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"hi"}],"stream":false}`, model)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Lintasan-Direct", "true") // no cache, no hedge
	rec := httptest.NewRecorder()
	p.HandleChatCompletions(rec, req)
	return rec
}

// TestAutoFallback_UsesEachCandidatesOwnModel is the Task 6 contract.
//
// Setup: connection A serves ONLY "gpt-6.2-sol" and always answers 500.
//
//	connection B serves "glm-5.4" and answers 200.
//
// A is seeded with the higher priority so it is tried first. The request asks for
// `auto`. B must receive "glm-5.4" — its OWN model — never "gpt-6.2-sol", which A
// owns. Sending A's model to B would be the silent wrong-model regression this
// task exists to prevent.
func TestAutoFallback_UsesEachCandidatesOwnModel(t *testing.T) {
	deadA := newModelRecorder(t, http.StatusInternalServerError)
	liveB := newModelRecorder(t, http.StatusOK)

	s, _ := newTestServer(t, &config.Config{MasterKey: autoCandidatesMasterKey})
	addAutoConnection(t, s, "conn-a", deadA.URL, 100)
	addAutoConnection(t, s, "conn-b", liveB.URL, 10)
	seedModel(t, s, "conn-a", "gpt-6.2-sol")
	seedModel(t, s, "conn-b", "glm-5.4")

	rec := autoChat(t, s.proxy, "auto")

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 after failing over A→B; body=%s", rec.Code, rec.Body.String())
	}

	gotA := deadA.chatModels()
	gotB := liveB.chatModels()
	if len(gotA) == 0 {
		t.Fatal("connection A (higher priority) never received a chat request; " +
			"the failover under test did not happen")
	}
	if len(gotB) != 1 {
		t.Fatalf("connection B received %d chat requests %v, want exactly 1", len(gotB), gotB)
	}

	for _, m := range gotA {
		if m != "gpt-6.2-sol" {
			t.Fatalf("connection A was sent %q, but A only serves gpt-6.2-sol", m)
		}
	}
	if gotB[0] != "glm-5.4" {
		t.Fatalf("connection B was sent %q, want glm-5.4 (B's OWN model). "+
			"Sending A's model id to B is the wrong-model regression Task 6 removes. A got %v, B got %v",
			gotB[0], gotA, gotB)
	}
}

// TestAutoFallback_SameConnectionTriesItsOwnModelsInOrder proves the other half:
// within ONE connection, the second attempt uses the SECOND-ranked model, not a
// repeat of the first.
//
// Both models live on the same upstream server, which fails the first model and
// succeeds the second. That is only observable if the loop advances the model —
// repeating the same model would just be a retry of a known failure.
func TestAutoFallback_SameConnectionTriesItsOwnModelsInOrder(t *testing.T) {
	var (
		mu       sync.Mutex
		received []string
	)
	// The upstream fails every model except its LAST-seen distinct one. Keyed on
	// the model name so the test does not depend on rank order beyond "different".
	failUntilSecond := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body struct {
			Model string `json:"model"`
		}
		_ = json.Unmarshal(raw, &body)

		mu.Lock()
		seenBefore := false
		for _, m := range received {
			if m == body.Model {
				seenBefore = true
			}
		}
		received = append(received, body.Model)
		first := len(received) == 1
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		if first || seenBefore {
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"message": "nope"}})
			return
		}
		json.NewEncoder(w).Encode(map[string]any{
			"id":    "chatcmpl-multi",
			"model": body.Model,
			"choices": []map[string]any{
				{"index": 0, "message": map[string]string{"role": "assistant", "content": "ok"}, "finish_reason": "stop"},
			},
			"usage": map[string]int{"prompt_tokens": 1, "completion_tokens": 1, "total_tokens": 2},
		})
	}))
	defer failUntilSecond.Close()

	s, _ := newTestServer(t, &config.Config{MasterKey: autoCandidatesMasterKey})
	addAutoConnection(t, s, "conn-multi", failUntilSecond.URL, 100)
	seedModel(t, s, "conn-multi", "deepseek-4.1-flash-1m")
	seedModel(t, s, "conn-multi", "gpt-6.2-sol")
	seedModel(t, s, "conn-multi", "glm-5.4")

	rec := autoChat(t, s.proxy, "auto")

	mu.Lock()
	got := append([]string(nil), received...)
	mu.Unlock()

	if len(got) < 2 {
		t.Fatalf("upstream saw %d attempt(s) %v; auto must try the connection's other models, "+
			"not give up after one", len(got), got)
	}
	if got[0] == got[1] {
		t.Fatalf("attempt 1 and attempt 2 both sent %q — the loop is repeating the same model "+
			"instead of advancing to the next ranked candidate (all attempts: %v)", got[0], got)
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 once a later model succeeded; attempts=%v body=%s",
			rec.Code, got, rec.Body.String())
	}
}

// ─── RED-target guard: an empty selection must never empty a healthy provider ─

// TestAutoSuccessIsAttributedToTheModelThatServed proves the LOG ROW for a
// successful attempt names the model that actually answered, not the
// request-wide resolvedModel.
//
// WHY THIS IS SEPARATE FROM THE FAILOVER TESTS: those assert what goes on the
// wire. This asserts what lands in request_logs. modelHealth reads request_logs
// per (connection, model) and is what decides the NEXT request's ranking, so
// mis-attributing a success keeps a broken model looking healthy — the fix would
// be self-defeating. Observed on the E2E run: attempt 1 (gpt-6.2-sol) failed 500,
// attempt 2 (deepseek-4.1-flash-1m) succeeded, and the success was logged against
// the FAILED model.
func TestAutoSuccessIsAttributedToTheModelThatServed(t *testing.T) {
	var (
		mu   sync.Mutex
		seen int
	)
	// First request fails, second succeeds — same shape as the failover test, so
	// the succeeding attempt is the SECOND candidate's model.
	flaky := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body struct {
			Model string `json:"model"`
		}
		_ = json.Unmarshal(raw, &body)

		mu.Lock()
		seen++
		n := seen
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"message": "nope"}})
			return
		}
		json.NewEncoder(w).Encode(map[string]any{
			"id":    "chatcmpl-attr",
			"model": body.Model,
			"choices": []map[string]any{
				{"index": 0, "message": map[string]string{"role": "assistant", "content": "ok"}, "finish_reason": "stop"},
			},
			"usage": map[string]int{"prompt_tokens": 1, "completion_tokens": 1, "total_tokens": 2},
		})
	}))
	defer flaky.Close()

	s, _ := newTestServer(t, &config.Config{MasterKey: autoCandidatesMasterKey})
	addAutoConnection(t, s, "conn-attr", flaky.URL, 100)
	seedModel(t, s, "conn-attr", "deepseek-4.1-flash-1m")
	seedModel(t, s, "conn-attr", "gpt-6.2-sol")

	rec := autoChat(t, s.proxy, "auto")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}

	rows, err := s.db.Conn().Query(
		`SELECT model, status FROM request_logs WHERE connection_id = 'conn-attr' ORDER BY rowid`)
	if err != nil {
		t.Fatalf("query request_logs: %v", err)
	}
	defer rows.Close()

	type logRow struct {
		model  string
		status int
	}
	var got []logRow
	for rows.Next() {
		var lr logRow
		if rows.Scan(&lr.model, &lr.status) != nil {
			continue
		}
		got = append(got, lr)
	}
	if len(got) < 2 {
		t.Fatalf("got %d request_logs rows %+v, want one per attempt", len(got), got)
	}

	// The failure and the success must be attributed to DIFFERENT models, and the
	// successful row must NOT be the model that failed.
	if got[0].status == got[1].status {
		t.Fatalf("both attempts logged status %d; expected one failure then one success: %+v", got[0].status, got)
	}
	if got[0].model == got[1].model {
		t.Fatalf("both attempts logged model %q — the loop is attributing attempts to a single "+
			"request-wide model instead of each candidate's own (rows: %+v)", got[0].model, got)
	}
	successModel := got[0].model
	if got[1].status == http.StatusOK {
		successModel = got[1].model
	}
	failedModel := got[0].model
	if got[0].status == http.StatusOK {
		failedModel = got[1].model
	}

	// The succeeding model must look healthy in the derived per-model health,
	// and the failing one must not inherit that success.
	if h := s.proxy.modelHealth("conn-attr", successModel); h.SuccessRate <= 0 {
		t.Fatalf("model %q served the request but modelHealth reports success rate %.2f (rows: %+v)",
			successModel, h.SuccessRate, got)
	}
	if h := s.proxy.modelHealth("conn-attr", failedModel); h.Attempts == 0 {
		t.Fatalf("model %q failed but has no health samples — its 500 was logged against another model (rows: %+v)",
			failedModel, got)
	}
}

// TestAutoSuccessIsAttributedToTheModelThatServed_Stream is the streaming twin of
// the test above, and it is NOT redundant.
//
// The streaming success path writes its own request_logs row, separately from the
// non-stream path. That row was still using the request-wide resolvedModel after
// the loop had been fixed, so a stream that failed over from model A to model B
// logged the SUCCESS against A — inflating the health of the model that had just
// failed. The non-stream assertion cannot see that row, which is exactly why this
// test exists. Verified by reverting the streaming line to resolvedModel: this
// test goes RED, the non-stream one stays GREEN.
func TestAutoSuccessIsAttributedToTheModelThatServed_Stream(t *testing.T) {
	var (
		mu   sync.Mutex
		seen int
	)
	flaky := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body struct {
			Model  string `json:"model"`
			Stream bool   `json:"stream"`
		}
		_ = json.Unmarshal(raw, &body)

		mu.Lock()
		seen++
		n := seen
		mu.Unlock()

		if n == 1 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"message": "nope"}})
			return
		}

		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		chunk := map[string]any{
			"id":      "chatcmpl-stream-attr",
			"object":  "chat.completion.chunk",
			"model":   body.Model,
			"choices": []map[string]any{{"index": 0, "delta": map[string]string{"content": "ok"}, "finish_reason": "stop"}},
		}
		b, _ := json.Marshal(chunk)
		fmt.Fprintf(w, "data: %s\n\n", b)
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer flaky.Close()

	s, _ := newTestServer(t, &config.Config{MasterKey: autoCandidatesMasterKey})
	addAutoConnection(t, s, "conn-sattr", flaky.URL, 100)
	seedModel(t, s, "conn-sattr", "deepseek-4.1-flash-1m")
	seedModel(t, s, "conn-sattr", "gpt-6.2-sol")

	body := `{"model":"auto","messages":[{"role":"user","content":"hi"}],"stream":true}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Lintasan-Direct", "true")
	rec := httptest.NewRecorder()
	s.proxy.HandleChatCompletions(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 after streaming failover; body=%s", rec.Code, rec.Body.String())
	}

	rows, err := s.db.Conn().Query(
		`SELECT model, status FROM request_logs WHERE connection_id = 'conn-sattr' ORDER BY rowid`)
	if err != nil {
		t.Fatalf("query request_logs: %v", err)
	}
	defer rows.Close()

	type logRow struct {
		model  string
		status int
	}
	var got []logRow
	for rows.Next() {
		var lr logRow
		if rows.Scan(&lr.model, &lr.status) != nil {
			continue
		}
		got = append(got, lr)
	}
	if len(got) < 2 {
		t.Fatalf("got %d request_logs rows %+v, want one per attempt", len(got), got)
	}

	models := map[string]bool{}
	for _, r := range got {
		models[r.model] = true
	}
	if len(models) < 2 {
		t.Fatalf("every streaming attempt was logged against the same model (%v) — the streaming "+
			"success row is still using the request-wide model instead of the candidate's (rows: %+v)",
			models, got)
	}

	// The model that actually served the stream must carry the 200.
	var servedModel string
	for _, r := range got {
		if r.status == http.StatusOK {
			servedModel = r.model
		}
	}
	if servedModel == "" {
		t.Fatalf("no 200 row in request_logs: %+v", got)
	}
	if h := s.proxy.modelHealth("conn-sattr", servedModel); h.SuccessRate <= 0 {
		t.Fatalf("streaming model %q served the request but modelHealth success rate is %.2f (rows: %+v)",
			servedModel, h.SuccessRate, got)
	}
}

// TestAutoCandidates_NeverEmptiesAHealthyProvider pins the hard rule from the
// plan: if a connection is active and advertises models, it must contribute
// candidates. A preference table that somehow disabled everything must fall back
// to the full active set rather than blackhole the provider.
//
// The supported API path cannot produce "all rows disabled" (ReplaceEnabledModelPrefs
// with an empty list DELETES the rows), so this writes the rows directly — that is
// precisely the corrupt state the safety valve defends against.
func TestAutoCandidates_NeverEmptiesAHealthyProvider(t *testing.T) {
	s, _ := newTestServer(t, &config.Config{MasterKey: autoCandidatesMasterKey})
	seedAutoConn(t, s, "conn-baruna", "gpt-6.2-sol", "glm-5.4")

	// Every discovered model is disabled by preference: the selection resolves
	// to nothing.
	if _, err := s.db.Conn().Exec(
		`INSERT INTO connection_model_prefs (connection_id, model_id, enabled) VALUES
		 ('conn-baruna','gpt-6.2-sol',0), ('conn-baruna','glm-5.4',0)`); err != nil {
		t.Fatalf("seed disabled prefs: %v", err)
	}

	if got := s.proxy.selectedModelsFor("conn-baruna"); len(got) != 0 {
		t.Fatalf("precondition broken: selectedModelsFor returned %d models, want 0", len(got))
	}

	cands := s.proxy.buildAutoCandidates()
	if len(cands) != 2 {
		t.Fatalf("got %d candidates, want 2 — a healthy connection whose prefs are all disabled "+
			"must fall back to its active models instead of contributing nothing (blackhole)", len(cands))
	}
}
