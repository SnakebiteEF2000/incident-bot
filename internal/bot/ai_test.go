package bot

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/SnakebiteEF2000/incident-bot/internal/ai"
	"github.com/SnakebiteEF2000/incident-bot/internal/incident"
	"github.com/SnakebiteEF2000/incident-bot/internal/testutil"
)

type fakeAnalyst struct {
	prompts []string
	cost    float64
	err     error
}

func (f *fakeAnalyst) Ask(_ context.Context, prompt string, budget float64) (string, float64, error) {
	if budget <= 0 {
		return "", 0, ai.ErrBudget
	}
	f.prompts = append(f.prompts, prompt)
	return "because", f.cost, f.err
}

func withAI(t *testing.T) (*fixture, *fakeAnalyst) {
	f, a := setup(t), &fakeAnalyst{cost: 0.4}
	f.config.AI.DailyLimitUSD = 1
	f.UseAI(a)
	return f, a
}

func (f *fixture) wait(d time.Duration) {
	f.time = f.time.Add(d)
	f.summarize(f.t.Context())
}

func TestSummaryAfterTwoMinutesAndAgainAtTheEnd(t *testing.T) {
	f, a := withAI(t)
	f.wait(time.Minute)
	if len(a.prompts) != 0 {
		t.Fatal("too early")
	}
	f.wait(time.Minute)
	f.wait(time.Hour)
	inc := f.state.Incidents[1]
	if len(a.prompts) != 1 || !strings.Contains(a.prompts[0], "LinkDown description") || inc.Summary != "because" || !inc.Dirty {
		t.Fatalf("%d prompts, %+v", len(a.prompts), inc)
	}
	if body := f.engine.Card(inc).Body; !strings.HasPrefix(body, "🤖 because") {
		t.Errorf("%q", body)
	}
	f.resolve()
	f.wait(0)
	f.wait(time.Hour)
	if len(a.prompts) != 2 || !strings.HasPrefix(a.prompts[1], "This incident is over") {
		t.Errorf("%d prompts", len(a.prompts))
	}
}

func TestShortIncidentsCostNothing(t *testing.T) {
	f, a := withAI(t)
	f.wait(time.Minute)
	f.resolve()
	f.wait(time.Hour)
	if len(a.prompts) != 0 {
		t.Error("asked about an incident that ended by itself")
	}
}

func TestFlappingDoesNotUseUpTheBudget(t *testing.T) {
	f, a := withAI(t)
	a.cost = 0
	for range 10 {
		f.wait(3 * time.Minute)
		f.resolve()
		f.wait(time.Minute)
		f.ok(f.Receive(t.Context(), "network", []*incident.Alert{testutil.Alert("LinkDown", "critical", f.time, "port", "1")}, nil))
	}
	if len(a.prompts) != maxSummaries || len(f.state.Incidents) != 1 {
		t.Errorf("%d summaries of %d incidents", len(a.prompts), len(f.state.Incidents))
	}
}

func TestDailyLimit(t *testing.T) {
	f, a := withAI(t)
	for range 3 { // 0.4 each: the third one starts at 0.8 and goes over
		_, err := f.Ask(t.Context(), 1, "why?")
		f.ok(err)
	}
	_, err := f.Ask(t.Context(), 1, "why?")
	f.wantUserError(err)
	f.wait(time.Hour) // a summary is due, but there is no money left
	if len(a.prompts) != 3 || f.state.Incidents[1].Summary != "" {
		t.Errorf("%d prompts", len(a.prompts))
	}
	if s := f.Stats(); s.AIErrors != 0 || s.SpentUSD < 1.19 || s.SpentUSD > 1.21 {
		t.Errorf("%+v", s)
	}
	f.time = f.time.Add(24 * time.Hour)
	_, err = f.Ask(t.Context(), 1, "why?")
	f.ok(err)
	if f.state.Spent.USD != 0.4 {
		t.Errorf("spent %f on the new day", f.state.Spent.USD)
	}
}

func TestAFailureCostsMoneyButNotTheIncident(t *testing.T) {
	f, a := withAI(t)
	a.err = errors.New("overloaded")
	f.wait(time.Hour)
	f.wait(time.Hour)
	if len(a.prompts) != 1 || f.state.Spent.USD != 0.4 || f.Stats().AIErrors != 1 || f.state.Incidents[1].Summary != "" {
		t.Errorf("%d prompts, %+v, %+v", len(a.prompts), f.state.Spent, f.Stats())
	}
}

func TestQuestions(t *testing.T) {
	f, a := withAI(t)
	a.cost = 0
	for range 2 {
		_, err := f.Ask(t.Context(), 1, "did it happen before?")
		f.ok(err)
	}
	if strings.Contains(a.prompts[0], "earlier_questions") || !strings.Contains(a.prompts[1], `"answer": "because"`) {
		t.Error("the second question does not know the first one")
	}
	if !strings.HasSuffix(a.prompts[0], "Question: did it happen before?") {
		t.Errorf("%s", a.prompts[0])
	}
	_, err := f.Ask(t.Context(), 0, "all fine?")
	f.ok(err)
	if !strings.Contains(a.prompts[2], "#1 since") {
		t.Error("a general question does not list the open incidents")
	}
	_, err = f.Ask(t.Context(), 9, "why?")
	f.wantUserError(err)
}

func TestWithoutAI(t *testing.T) {
	f := setup(t)
	_, err := f.Ask(t.Context(), 1, "why?")
	f.wantUserError(err)
	for _, action := range f.actions(f.state.Incidents[1]) {
		if action == AskAI {
			t.Error("there is an Ask button")
		}
	}
}
