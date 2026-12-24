package bot

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/SnakebiteEF2000/incident-bot/internal/config"
	"github.com/SnakebiteEF2000/incident-bot/internal/incident"
	"github.com/SnakebiteEF2000/incident-bot/internal/metrics"
)

// Metrics answers the queries of the status checks.
type Metrics interface {
	Value(ctx context.Context, query string) (float64, error)
}

// UseMetrics turns on the status checks. Call it before Run.
func (b *Bot) UseMetrics(m Metrics) { b.metrics = m }

// CheckState is the result of a status check.
type CheckState int

// The results of a check.
const (
	CheckUnknown CheckState = iota // no data, or the query failed
	CheckOK
	CheckBad
)

// CheckResult is one line of the status.
type CheckResult struct {
	Name  string
	State CheckState
	Text  string
}

// Status is the state of everything at a glance.
type Status struct {
	Checks            []CheckResult
	Critical, Warning int
	Silences          int
	MaintenanceUntil  time.Time // zero: none
}

// Status runs the checks.
func (b *Bot) Status(ctx context.Context) Status {
	checks := b.config.Status.Checks
	s := Status{Checks: make([]CheckResult, len(checks))}
	var wg sync.WaitGroup
	for i, check := range checks {
		wg.Go(func() { s.Checks[i] = b.check(ctx, check) })
	}
	wg.Wait()

	b.mu.Lock()
	defer b.mu.Unlock()
	for _, inc := range b.engine.OpenIncidents() {
		if inc.Critical() {
			s.Critical++
		} else {
			s.Warning++
		}
	}
	s.Silences = len(b.state.Silences)
	if m := b.state.Maintenance; m != nil {
		s.MaintenanceUntil = m.EndsAt
	}
	return s
}

func (b *Bot) check(ctx context.Context, c config.Check) CheckResult {
	result := CheckResult{Name: c.Name}
	value, err := b.metrics.Value(ctx, c.Query)
	if err != nil {
		result.Text = "the query failed"
		if errors.Is(err, metrics.ErrNoData) {
			result.Text = "no data"
		} else {
			slog.Warn("status check failed", "check", c.Name, "err", err)
		}
		return result
	}
	result.State = CheckOK
	if (c.Min != nil && value < *c.Min) || (c.Max != nil && value > *c.Max) || math.IsNaN(value) {
		result.State = CheckBad
	}
	if c.Show != "" {
		value, err = b.metrics.Value(ctx, c.Show)
	}
	shown := strings.TrimSuffix(strconv.FormatFloat(math.Round(value*10)/10+0, 'f', 1, 64), ".0")
	if err != nil {
		slog.Warn("status check failed", "check", c.Name, "err", err)
		shown = "?"
	}
	result.Text = strings.ReplaceAll(c.Text, "{value}", shown)
	return result
}

// History is what happened since a time.
type History struct {
	Incidents     []incident.Past // newest first, including the open ones
	RecordedSince time.Time
}

// History returns the incidents of the last days.
func (b *Bot) History(length time.Duration) History {
	b.mu.Lock()
	defer b.mu.Unlock()
	return History{b.engine.History(b.now().Add(-length)), b.state.Since}
}

// Costs is what the AI cost.
type Costs struct {
	Today, Week, Month incident.Spent // Week and Month include today
	LimitUSD           float64
	Resets             time.Time
	RecordedSince      time.Time
	KeyExpires         time.Time // zero: not known
	Paused             bool
}

// Costs adds up what the AI cost.
func (b *Bot) Costs() (Costs, error) {
	if b.analyst == nil {
		return Costs{}, userErrorf("The AI is not set up.")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.startDay()
	today := b.now().UTC().Truncate(24 * time.Hour)
	c := Costs{
		Today: b.state.Spent, LimitUSD: b.config.AI.DailyLimitUSD, Resets: today.Add(24 * time.Hour),
		RecordedSince: b.state.Since, KeyExpires: b.config.AI.KeyExpires, Paused: b.state.AIPaused,
	}
	week, month := today.AddDate(0, 0, -6).Format(time.DateOnly), today.AddDate(0, 0, -29).Format(time.DateOnly)
	for _, day := range append(slices.Clone(b.state.SpentBefore), b.state.Spent) {
		if day.Day >= week {
			c.Week.Add(day)
		}
		if day.Day >= month {
			c.Month.Add(day)
		}
	}
	return c, nil
}

// PauseAI stops the automatic summaries, or starts them again. Questions are still answered.
func (b *Bot) PauseAI(ctx context.Context, pause bool) (string, error) {
	if b.analyst == nil {
		return "", userErrorf("The AI is not set up.")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.state.AIPaused = pause
	if pause {
		return "Automatic summaries are off until you use `/ai on`. Claude still answers your questions.", b.save(ctx)
	}
	return "Automatic summaries are on for new incidents.", b.save(ctx)
}

// startDay moves what was spent to the past days when a new day has begun. The lock is held.
func (b *Bot) startDay() {
	now := b.now().UTC()
	today := now.Format(time.DateOnly)
	if b.state.Spent.Day == today {
		return
	}
	if b.state.Spent.USD > 0 {
		b.state.SpentBefore = append(b.state.SpentBefore, b.state.Spent)
	}
	oldest := now.Add(-incident.KeepHistory).Format(time.DateOnly)
	b.state.SpentBefore = slices.DeleteFunc(b.state.SpentBefore, func(s incident.Spent) bool { return s.Day < oldest })
	b.state.Spent = incident.Spent{Day: today}
}
