package bot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/SnakebiteEF2000/incident-bot/internal/ai"
	"github.com/SnakebiteEF2000/incident-bot/internal/incident"
)

const (
	aiTimeout    = 5 * time.Minute
	maxSummary   = 900
	maxSummaries = 3 // per incident, so that one that keeps coming back does not use up the day's money
	maxQuestions = 5 // earlier questions of an incident that Claude gets to see

	askOpen = `Explain this incident. Answer in exactly three short lines and at most 90 words in total:
**What:** what is happening, in plain words, and what it affects
**Cause:** the likely cause, and how sure you are
**Do:** what to do now, or "Nothing, ..." with the reason`
	askClosed = `This incident is over. Your summary from when it was open is in "summary". Rewrite it now that the end is known. Answer in exactly two short lines and at most 60 words in total:
**What:** what happened, and how long it affected what
**Cause:** the likely cause and what ended it, and how sure you are`
	askQuestion = `Answer the question at the end about this incident, in at most 200 words.`
	askGeneral  = `Answer the question at the end, in at most 200 words. It is not about one particular incident.`
)

// Analyst answers questions about incidents and says what the answer cost in USD, also if it failed.
type Analyst interface {
	Ask(ctx context.Context, prompt string, budget float64) (answer string, cost float64, err error)
}

// UseAI turns on summaries and questions. Call it before Run.
func (b *Bot) UseAI(a Analyst) { b.analyst = a }

// HasAI says whether questions can be answered.
func (b *Bot) HasAI() bool { return b.analyst != nil }

type exchange struct {
	Question string `json:"question"`
	Answer   string `json:"answer"`
}

// Ask answers a question about an incident, or a general one if incidentID is 0.
func (b *Bot) Ask(ctx context.Context, incidentID int, question string) (string, error) {
	if b.analyst == nil {
		return "", userErrorf("The AI is not set up.")
	}
	b.mu.Lock()
	if incidentID != 0 && b.state.Incidents[incidentID] == nil {
		b.mu.Unlock()
		return "", userErrorf("Incident #%d is no longer stored.", incidentID)
	}
	task := askQuestion
	if incidentID == 0 {
		task = askGeneral
	}
	prompt := b.prompt(task, incidentID) + "\n\nQuestion: " + question
	b.mu.Unlock()

	answer, err := b.think(ctx, "question", incidentID, prompt)
	if errors.Is(err, ai.ErrBudget) {
		return "", userErrorf("The daily AI limit of %.2f USD is reached. It starts again at midnight UTC.", b.config.AI.DailyLimitUSD)
	}
	if err != nil {
		return "", err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.asked[incidentID] = append(b.asked[incidentID], exchange{question, answer})
	if extra := len(b.asked[incidentID]) - maxQuestions; extra > 0 {
		b.asked[incidentID] = b.asked[incidentID][extra:]
	}
	return answer, nil
}

// summarize writes the summaries that are due, one after the other.
func (b *Bot) summarize(ctx context.Context) {
	for {
		id, prompt := b.nextSummary()
		if id == 0 {
			return
		}
		answer, err := b.think(ctx, "summary", id, prompt)
		b.mu.Lock()
		switch inc := b.state.Incidents[id]; {
		case errors.Is(err, ai.ErrBudget):
			slog.Warn("no summary: the daily AI limit is reached", "incident", id)
		case err != nil:
			b.failed("ai", err)
		case inc != nil:
			inc.Summary = incident.Cut(answer, maxSummary)
			inc.Dirty = true
		}
		if err := b.save(ctx); err != nil {
			b.failed("store", err)
		}
		b.mu.Unlock()
	}
}

func (b *Bot) nextSummary() (id int, prompt string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, inc := range b.engine.DueSummaries(b.now()) {
		inc.SummaryDue = time.Time{} // one try: an incident without a summary is still an incident
		if b.state.AIPaused || inc.Summaries == maxSummaries {
			continue
		}
		inc.Summaries++
		task := askOpen
		if !inc.Open() {
			task = askClosed
		}
		return inc.ID, b.prompt(task, inc.ID)
	}
	return 0, ""
}

// think asks one question at a time, so that the daily limit holds.
func (b *Bot) think(ctx context.Context, kind string, incidentID int, prompt string) (string, error) {
	b.thinking.Lock()
	defer b.thinking.Unlock()
	ctx, cancel := context.WithTimeout(ctx, aiTimeout)
	defer cancel()

	log := slog.With("kind", kind, "incident", incidentID)
	log.Info("asking Claude")
	answer, cost, err := b.analyst.Ask(ctx, prompt, b.config.AI.DailyLimitUSD-b.spentToday())

	b.mu.Lock()
	defer b.mu.Unlock()
	spent := incident.Spent{USD: cost}
	switch {
	case err != nil: // costs money, but is no answer
	case kind == "summary":
		spent.Summaries++
	default:
		spent.Questions++
	}
	b.state.Spent.Add(spent)
	b.spentTotal += cost
	log.Info("asked Claude", "cost_usd", fmt.Sprintf("%.4f", cost), "today_usd", fmt.Sprintf("%.4f", b.state.Spent.USD), "ok", err == nil)
	// A shutdown must not lose what was spent.
	if saveErr := b.save(context.WithoutCancel(ctx)); saveErr != nil {
		b.failed("store", saveErr)
	}
	return answer, err
}

func (b *Bot) spentToday() float64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.startDay()
	return b.state.Spent.USD
}

// prompt puts what the bot knows into the question. The lock is held.
func (b *Bot) prompt(task string, incidentID int) string {
	facts := map[string]any{"now": b.now().UTC().Format(time.RFC3339)}
	var others []string
	for _, inc := range b.engine.OpenIncidents() {
		if inc.ID != incidentID {
			others = append(others, fmt.Sprintf("#%d since %s: %s", inc.ID, inc.OpenedAt.UTC().Format(time.RFC3339), b.engine.Lead(inc).Summary))
		}
	}
	facts["other_open_incidents"] = others
	if inc := b.state.Incidents[incidentID]; inc != nil {
		facts["incident"] = b.engine.Facts(inc)
	}
	if asked := b.asked[incidentID]; len(asked) > 0 {
		facts["earlier_questions"] = asked
	}
	if m := b.state.Maintenance; m != nil {
		facts["maintenance"] = m.Reason
	}
	encoded, err := json.MarshalIndent(facts, "", " ")
	if err != nil {
		panic(err) // plain data always encodes
	}
	return strings.Join([]string{task, "<facts>", string(encoded), "</facts>"}, "\n")
}
