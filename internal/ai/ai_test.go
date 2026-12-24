package ai

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2/option"

	"github.com/SnakebiteEF2000/incident-bot/internal/config"
)

const usage = `"usage": {"input_tokens": 1000, "output_tokens": 100, "cache_read_input_tokens": 10000, "cache_creation_input_tokens": 2000}`

// costPerCall is what usage costs with the default prices.
const costPerCall = 0.004 + 0.002 + 0.002 + 0.01

func message(model, stop, content string) string {
	return fmt.Sprintf(`{"id": "msg_1", "type": "message", "role": "assistant", "model": %q, "stop_reason": %q, "content": [%s], %s}`,
		model, stop, content, usage)
}

func lookup(tool, input string) string {
	return fmt.Sprintf(`{"type": "tool_use", "id": "toolu_1", "name": %q, "input": %s}`, tool, input)
}

const done = `{"type": "text", "text": "**What:** nothing"}`

// setup returns a Claude that gets these answers one after the other (the last one again and again), and the requests
// it makes.
func setup(t *testing.T, answers ...string) (*Claude, *[]map[string]any) {
	t.Helper()
	var requests []map[string]any
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		body["beta"] = strings.Join(r.Header.Values("Anthropic-Beta"), ",")
		requests = append(requests, body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, answers[min(len(requests), len(answers))-1])
	}))
	t.Cleanup(api.Close)
	data := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/query" {
			_, _ = io.WriteString(w, `{"data": {"resultType": "vector", "result": [{"metric": {"host": "a"}, "value": [1, "42"]}]}}`)
			return
		}
		http.Error(w, "parse error", http.StatusBadRequest)
	}))
	t.Cleanup(data.Close)
	c := config.AI{
		Model: "claude-opus-5-6", Prices: config.Prices{Input: 4, Output: 20, CacheRead: 0.2, CacheWrite: 5},
		MetricsURL: data.URL, LogsURL: data.URL, Context: "The router is called bob.",
	}
	return New("key", c, option.WithBaseURL(api.URL), option.WithMaxRetries(0)), &requests
}

func wantCost(t *testing.T, got float64, calls float64) {
	t.Helper()
	if math.Abs(got-calls*costPerCall) > 1e-9 {
		t.Errorf("cost %f, want %f", got, calls*costPerCall)
	}
}

func TestLooksThingsUpThenAnswers(t *testing.T) {
	c, requests := setup(t, message("claude-opus-5-6", "tool_use", lookup("query_metrics", `{"query": "up"}`)),
		message("claude-opus-5-6", "end_turn", done))
	answer, cost, err := c.Ask(t.Context(), "why?", 1)
	if err != nil || answer != "**What:** nothing" {
		t.Fatalf("%q, %v", answer, err)
	}
	wantCost(t, cost, 2)
	first, second := (*requests)[0], fmt.Sprint((*requests)[1]["messages"])
	if !strings.Contains(second, `{host="a"}: 42`) {
		t.Errorf("Claude did not get the result: %s", second)
	}
	if first["fallbacks"] != "default" || !strings.Contains(fmt.Sprint(first["beta"]), "server-side-fallback-2026-07-01") {
		t.Errorf("fallbacks %v, beta %v", first["fallbacks"], first["beta"])
	}
	if first["cache_control"] == nil || first["thread"] != nil {
		t.Errorf("cache_control %v, thread %v", first["cache_control"], first["thread"])
	}
	if !strings.Contains(fmt.Sprint(first["system"]), "The router is called bob.") {
		t.Error("the owner's notes are missing")
	}
	if n := len(first["tools"].([]any)); n != 2 {
		t.Errorf("%d tools", n)
	}
}

func TestAFailedLookupIsReportedToClaude(t *testing.T) {
	c, requests := setup(t, message("claude-opus-5-6", "tool_use", lookup("query_logs", `{"query": "((", "minutes": 5}`)),
		message("claude-opus-5-6", "end_turn", done))
	if _, _, err := c.Ask(t.Context(), "why?", 1); err != nil {
		t.Fatal(err)
	}
	if second := fmt.Sprint((*requests)[1]["messages"]); !strings.Contains(second, "HTTP 400: parse error") {
		t.Errorf("%s", second)
	}
}

func TestStopsAtTheBudget(t *testing.T) {
	c, requests := setup(t, message("claude-opus-5-6", "tool_use", lookup("query_metrics", `{"query": "up"}`)))
	_, cost, err := c.Ask(t.Context(), "why?", 2.5*costPerCall)
	if !errors.Is(err, ErrBudget) || len(*requests) != 3 {
		t.Errorf("%d requests, %v", len(*requests), err)
	}
	wantCost(t, cost, 3)
	if _, cost, err := c.Ask(t.Context(), "why?", 0); !errors.Is(err, ErrBudget) || cost != 0 || len(*requests) != 3 {
		t.Errorf("asked without money: %d requests, %v", len(*requests), err)
	}
}

func TestEndlessLookupsEnd(t *testing.T) {
	c, requests := setup(t, message("claude-opus-5-6", "tool_use", lookup("query_metrics", `{"query": "up"}`)))
	if _, _, err := c.Ask(t.Context(), "why?", 100); err == nil || len(*requests) != maxTurns {
		t.Errorf("%d requests, %v", len(*requests), err)
	}
}

func TestOnlyACompleteAnswerCounts(t *testing.T) {
	for _, stop := range []string{"refusal", "max_tokens"} {
		c, _ := setup(t, message("claude-opus-5-6", stop, done))
		if answer, cost, err := c.Ask(t.Context(), "why?", 1); err == nil || answer != "" || cost == 0 {
			t.Errorf("%s: %q, %f, %v", stop, answer, cost, err)
		}
	}
}

func TestAFallbackModelCostsMore(t *testing.T) {
	c, _ := setup(t, message("claude-opus-4-8", "end_turn", done))
	_, cost, err := c.Ask(t.Context(), "why?", 1)
	if err != nil {
		t.Fatal(err)
	}
	wantCost(t, cost, fallbackFactor)
}

func TestSource(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	var form map[string][]string
	reply := ""
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		form = r.Form
		form["path"] = []string{r.URL.Path}
		_, _ = io.WriteString(w, reply)
	}))
	defer server.Close()
	s := newSource(server.URL, server.URL)
	s.now = func() time.Time { return now }

	reply = `{"data": {"resultType": "matrix", "result": [{"metric": {}, "values": [[1767268800, "1"], [1767268860, "2.5"]]}]}}`
	got, err := s.metrics(t.Context(), metricsInput{Query: "x", Minutes: 60})
	if err != nil || got != "{}: 12:00=1 12:01=2.5\n" || form["step"][0] != "90" || form["path"][0] != "/api/v1/query_range" {
		t.Errorf("%q, %v, %v", got, form, err)
	}
	reply = `{"data": {"resultType": "vector", "result": []}}`
	if got, _ := s.metrics(t.Context(), metricsInput{Query: "x"}); got != "No data." {
		t.Errorf("%q", got)
	}

	reply = `{"_time": "2", "_stream": "{app=\"b\"}", "_msg": "login with password=hunter2 failed"}` + "\n" +
		`{"_time": "1", "_stream": "{app=\"a\"}", "_msg": "start"}` + "\n"
	got, err = s.logs(t.Context(), logsInput{Query: "x", Minutes: 1e6, Limit: 1e6})
	want := "1 {app=\"a\"} start\n2 {app=\"b\"} login with password=[removed] failed"
	if err != nil || got != want {
		t.Errorf("%q, %v", got, err)
	}
	if form["limit"][0] != "50" || form["start"][0] != "2025-12-31T12:00:00Z" {
		t.Errorf("not capped: %v", form)
	}
	reply = `{"n": "7"}`
	if got, _ := s.logs(t.Context(), logsInput{Query: "* | count() n"}); got != `{n="7"}` {
		t.Errorf("%q", got)
	}
}

func TestSecretsAreRemoved(t *testing.T) {
	for _, line := range []string{
		`token: SECRET`, `"api_key":"SECRET"`, `Authorization: Bearer SECRETSECRET`, `postgres://bob:SECRET@db/x`,
		`https://discord.com/api/webhooks/123/SECRET`, `key sk-ant-api03-SECRET`, `DB_PASSWORD=SECRET`,
	} {
		if got := clean(line); strings.Contains(got, "SECRET") || !strings.Contains(got, "[removed]") {
			t.Errorf("%s -> %s", line, got)
		}
	}
	if line := `volume pvc-1 on node a:9100 is degraded`; clean(line) != line {
		t.Errorf("changed: %s", clean(line))
	}
}
