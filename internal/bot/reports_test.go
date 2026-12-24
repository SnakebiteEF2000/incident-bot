package bot

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/SnakebiteEF2000/incident-bot/internal/config"
	"github.com/SnakebiteEF2000/incident-bot/internal/incident"
	"github.com/SnakebiteEF2000/incident-bot/internal/metrics"
	"github.com/SnakebiteEF2000/incident-bot/internal/testutil"
)

type fakeMetrics map[string]float64

func (f fakeMetrics) Value(_ context.Context, query string) (float64, error) {
	if query == "broken" {
		return 0, errors.New("HTTP 500")
	}
	value, ok := f[query]
	if !ok {
		return 0, metrics.ErrNoData
	}
	return value, nil
}

func TestStatus(t *testing.T) {
	f := setup(t)
	one, two := 1.0, 2.0
	f.config.Status.Checks = []config.Check{
		{Name: "ok", Query: "one", Min: &one, Text: "{value} up"},
		{Name: "low", Query: "one", Min: &two, Text: "{value} of 2"},
		{Name: "high", Query: "half", Max: &one, Text: "{value} %"},
		{Name: "show", Query: "one", Min: &one, Show: "half", Text: "{value} %"},
		{Name: "tiny", Query: "tiny", Max: &one, Text: "{value}"},
		{Name: "nan", Query: "nan", Max: &one, Text: "{value}"},
		{Name: "none", Query: "nothing", Min: &one, Text: "x"},
		{Name: "broken", Query: "broken", Min: &one, Text: "x"},
		{Name: "half broken", Query: "one", Min: &one, Show: "broken", Text: "{value} %"},
	}
	f.UseMetrics(fakeMetrics{"one": 1, "half": 49.96, "tiny": -0.01, "nan": math.NaN()})
	s := f.Status(t.Context())
	want := []CheckResult{
		{"ok", CheckOK, "1 up"}, {"low", CheckBad, "1 of 2"}, {"high", CheckBad, "50 %"}, {"show", CheckOK, "50 %"},
		{"tiny", CheckOK, "0"}, {"nan", CheckBad, "NaN"}, {"none", CheckUnknown, "no data"},
		{"broken", CheckUnknown, "the query failed"}, {"half broken", CheckOK, "? %"},
	}
	for i, w := range want {
		if s.Checks[i] != w {
			t.Errorf("got %+v, want %+v", s.Checks[i], w)
		}
	}
	if s.Critical != 1 || s.Warning != 0 || s.Silences != 0 || !s.MaintenanceUntil.IsZero() {
		t.Errorf("%+v", s)
	}
}

func TestHistoryOutlivesTheIncident(t *testing.T) {
	f := setup(t)
	f.time = f.time.Add(time.Hour)
	f.resolve()
	f.publishChanges(t.Context())
	check := func(length time.Duration, want int) {
		t.Helper()
		got := f.History(length).Incidents
		if len(got) != want {
			t.Fatalf("%d incidents, want %d", len(got), want)
		}
		if want == 1 && (got[0].ID != 1 || !got[0].Critical || got[0].Alerts[0] != "LinkDown" || got[0].ResolvedAt.Sub(got[0].OpenedAt) != time.Hour || got[0].MessageID != 5) {
			t.Errorf("%+v", got[0])
		}
	}
	check(7*24*time.Hour, 1)
	f.time = f.time.Add(48 * time.Hour)
	f.housekeep(t.Context())
	if len(f.state.Incidents) != 0 {
		t.Fatal("the incident is still stored")
	}
	check(7*24*time.Hour, 1)
	check(24*time.Hour, 0)
	f.time = f.time.Add(incident.KeepHistory)
	f.housekeep(t.Context())
	if len(f.state.History) != 0 {
		t.Error("the history grows for ever")
	}
}

func TestHistoryFitsInAConfigMap(t *testing.T) {
	f := setup(t)
	for i := range 2000 {
		f.state.History = append(f.state.History, incident.Past{
			ID: i, Title: string(make([]byte, 100)), OpenedAt: f.time, ResolvedAt: f.time, Alerts: []string{"SomeRatherLongAlertName", "AnotherRatherLongAlertName"}, MessageID: math.MaxUint64,
		})
	}
	f.housekeep(t.Context())
	h := f.state.History
	encoded, _ := json.Marshal(h)
	if len(h) != 1000 || h[999].ID != 1999 || len(encoded) > 900_000 {
		t.Errorf("%d incidents, %d bytes", len(h), len(encoded))
	}
}

func TestCosts(t *testing.T) {
	f, a := withAI(t)
	f.config.AI.DailyLimitUSD = 9
	ask := func() {
		_, err := f.Ask(t.Context(), 0, "why?")
		f.ok(err)
	}
	f.wait(time.Hour) // one summary
	ask()
	f.time = f.time.AddDate(0, 0, 6)
	ask()
	f.time = f.time.AddDate(0, 0, 1)
	ask()
	a.err = errors.New("overloaded")
	_, _ = f.Ask(t.Context(), 0, "why?")
	c, err := f.Costs()
	f.ok(err)
	near := func(name string, got incident.Spent, usd float64, summaries, questions int) {
		t.Helper()
		if math.Abs(got.USD-usd) > 1e-9 || got.Summaries != summaries || got.Questions != questions {
			t.Errorf("%s: %+v", name, got)
		}
	}
	near("today", c.Today, 0.8, 0, 1) // the failure costs money, but is no answer
	near("week", c.Week, 1.2, 0, 2)
	near("month", c.Month, 2.0, 1, 3)
	if !c.Resets.Equal(time.Date(2026, 1, 9, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("%s", c.Resets)
	}
	f.time = f.time.AddDate(0, 2, 0)
	c, err = f.Costs()
	f.ok(err)
	near("after two months", c.Month, 0, 0, 0)
	if len(f.state.SpentBefore) != 0 {
		t.Errorf("%+v", f.state.SpentBefore)
	}

	_, err = setup(t).Costs()
	f.wantUserError(err)
}

func TestPausedAIWritesNoSummaries(t *testing.T) {
	f, a := withAI(t)
	_, err := f.PauseAI(t.Context(), true)
	f.ok(err)
	f.wait(time.Hour)
	if len(a.prompts) != 0 {
		t.Fatal("wrote a summary")
	}
	_, err = f.Ask(t.Context(), 1, "why?")
	f.ok(err)
	_, err = f.PauseAI(t.Context(), false)
	f.ok(err)
	f.wait(time.Hour) // not for old incidents: that could be many at once
	if len(a.prompts) != 1 {
		t.Fatalf("%d prompts", len(a.prompts))
	}
	f.ok(f.Receive(t.Context(), "storage", []*incident.Alert{testutil.Alert("DiskFull", "warning", f.time)}, nil))
	f.wait(time.Hour)
	if len(a.prompts) != 2 {
		t.Errorf("%d prompts", len(a.prompts))
	}
}
