package web

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/SnakebiteEF2000/incident-bot/internal/alertmanager"
	"github.com/SnakebiteEF2000/incident-bot/internal/bot"
	"github.com/SnakebiteEF2000/incident-bot/internal/incident"
	"github.com/SnakebiteEF2000/incident-bot/internal/store"
	"github.com/SnakebiteEF2000/incident-bot/internal/testutil"
)

const payload = `{"version": "4", "status": "firing", "receiver": "network", "alerts": [
	{"status": "firing", "fingerprint": "f1", "startsAt": "2026-01-01T00:00:00.123Z", "endsAt": "0001-01-01T00:00:00Z",
	 "labels": {"alertname": "LinkDown", "severity": "critical"}, "annotations": {"summary": "Link 1 is down"}},
	{"status": "resolved", "fingerprint": "f2", "startsAt": "2026-01-01T00:00:00Z", "endsAt": "2026-01-01T00:01:00Z",
	 "labels": {"alertname": "LinkDown"}, "annotations": {}}]}`

type offline struct{}

func (offline) Ready() bool { return false }

func (offline) Publish(context.Context, bot.Update) (bot.Published, error) {
	return bot.Published{}, nil
}

func (offline) PublishNotice(context.Context, uint64, incident.Card) (uint64, error) { return 1, nil }

func setup(t *testing.T) (func(method, path, token, body string) (int, string), *bot.Bot) {
	am := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"silenceID": "s1"}`))
	}))
	t.Cleanup(am.Close)
	b := bot.New(testutil.Config(t), incident.NewState(), store.File(t.TempDir()+"/s.json"), alertmanager.New(am.URL), offline{})
	handler := Handler(b, "secret")
	return func(method, path, token, body string) (int, string) {
		r := httptest.NewRequestWithContext(t.Context(), method, path, strings.NewReader(body))
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w.Code, w.Body.String()
	}, b
}

func TestWebhookOpensAnIncident(t *testing.T) {
	request, b := setup(t)
	if code, body := request("POST", "/alerts/network", "secret", payload); code != 200 {
		t.Fatalf("%d %s", code, body)
	}
	if list := b.Incidents(); len(list) != 1 || list[0].Title != "Link 1 is down" || !list[0].Critical {
		t.Errorf("%+v", list)
	}
	_, metrics := request("GET", "/metrics", "", "")
	for _, line := range []string{"incident_bot_discord_connected 0\n", `incident_bot_open_incidents{severity="critical"} 1` + "\n"} {
		if !strings.Contains(metrics, line) {
			t.Errorf("%q is missing in\n%s", line, metrics)
		}
	}
}

func TestEverythingThatChangesSomethingNeedsTheToken(t *testing.T) {
	request, b := setup(t)
	for _, path := range []string{"/alerts/network", "/maintenance/start", "/maintenance/end"} {
		for _, token := range []string{"", "wrong"} {
			if code, _ := request("POST", path, token, payload); code != http.StatusUnauthorized {
				t.Errorf("%s with token %q: %d", path, token, code)
			}
		}
	}
	if len(b.Incidents()) != 0 {
		t.Error("an incident was opened without the token")
	}
}

func TestGarbageIsAClientError(t *testing.T) {
	request, _ := setup(t)
	for _, body := range []string{"nonsense", "[]", "{}", `{"alerts": [{}]}`, `{"alerts": [{"fingerprint": "x", "status": "odd"}]}`} {
		if code, _ := request("POST", "/alerts/x", "secret", body); code != http.StatusBadRequest {
			t.Errorf("%s: %d", body, code)
		}
	}
}

func TestMaintenance(t *testing.T) {
	request, _ := setup(t)
	for _, step := range []struct {
		path, body string
		code       int
	}{
		{"start", `{"length": "1h", "reason": "upgrade"}`, 200},
		{"end", `{}`, 200},
		{"end", `{}`, 400},
		{"start", `{}`, 400},
		{"start", `{"length": "5h"}`, 400},
		{"start", ``, 400},
	} {
		if code, body := request("POST", "/maintenance/"+step.path, "secret", step.body); code != step.code {
			t.Errorf("%s %s: %d %s", step.path, step.body, code, body)
		}
	}
}
