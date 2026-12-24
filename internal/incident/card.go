package incident

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
)

// Colors of a card.
const (
	Red    = 0xD83C3E
	Orange = 0xE67E22
	Green  = 0x2ECC71
	Blue   = 0x3498DB
)

const maxShown = 8

// Card is what a message looks like, independent of Discord.
type Card struct {
	Title  string
	Body   string
	Footer string
	Color  int
}

// Card describes the incident.
func (e *Engine) Card(inc *Incident) Card {
	area := e.config.Area(inc.Area)
	lead := e.Lead(inc)
	alerts := e.shown(inc)
	title := area.Title + ": " + lead.Summary
	if more := len(alerts) - 1; more > 0 {
		title += fmt.Sprintf(" (+%d more)", more)
	}
	color := Orange
	var lines []string
	switch {
	case !inc.Open():
		title, color = "✅ "+title, Green
		lines = append(lines, fmt.Sprintf("Resolved %s after %s.", Ago(inc.ResolvedAt),
			FormatDuration(inc.ResolvedAt.Sub(inc.OpenedAt))), "")
	case inc.Critical():
		title, color = "🔴 CRITICAL "+title, Red
	default:
		title = "🟠 " + title
	}
	if inc.Summary != "" {
		lines = append(lines, "🤖 "+inc.Summary, "")
	}
	if inc.Open() {
		lines = append(lines, e.details(inc, lead, alerts)...)
	}
	if area.URL != "" {
		lines = append(lines, "[Dashboard]("+area.URL+")")
	}
	names := map[string]bool{}
	for _, a := range inc.Alerts {
		names[a.Name] = true
	}
	return Card{
		Title:  Cut(title, 256),
		Body:   Cut(strings.TrimSpace(strings.Join(lines, "\n")), 4000),
		Footer: Cut(fmt.Sprintf("#%d · %s", inc.ID, strings.Join(slices.Sorted(maps.Keys(names)), ", ")), 200),
		Color:  color,
	}
}

func (e *Engine) details(inc *Incident, lead *Alert, alerts []*Alert) []string {
	var lines []string
	if lead.Description != "" && inc.Summary == "" { // the summary says it better
		lines = append(lines, lead.Description, "")
	}
	slices.SortFunc(alerts, func(a, b *Alert) int {
		return cmp.Or(first(a == lead, b == lead), bySeverityThenAge(a, b))
	})
	for i, a := range alerts {
		if i == maxShown {
			lines = append(lines, fmt.Sprintf("… and %d more", len(alerts)-maxShown))
			break
		}
		lines = append(lines, fmt.Sprintf("%s %s · %s", icon(a.Severity), a.Summary, Ago(a.StartsAt)))
	}
	if ended := len(inc.Alerts) - len(alerts); ended > 0 {
		lines = append(lines, fmt.Sprintf("✅ %d already resolved", ended))
	}
	lines = append(lines, "")
	if silences := e.Silences(inc); len(silences) > 0 {
		soonest := slices.MinFunc(silences, func(a, b *Silence) int { return a.EndsAt.Compare(b.EndsAt) })
		if soonest.UntilResolved {
			lines = append(lines, "🔕 Silenced until resolved")
		} else {
			lines = append(lines, "🔕 Silenced until "+Clock(soonest.EndsAt))
		}
	}
	if inc.AckedBy != "" {
		lines = append(lines, "👀 Acknowledged by "+inc.AckedBy)
	}
	return lines
}

// Card describes the maintenance. note says how it ended; empty while it runs.
func (m *Maintenance) Card(note string) Card {
	reason := cmp.Or(m.Reason, "no reason given")
	if note != "" {
		return Card{Title: Cut("🛠️ Maintenance over: "+reason, 256), Body: note + ". Alerts are back to normal.", Color: Green}
	}
	return Card{
		Title: Cut("🛠️ Maintenance: "+reason, 256),
		Body: fmt.Sprintf("Until %s (%s), started by %s.\nWarnings are silent, critical alerts are not.",
			Clock(m.EndsAt), Ago(m.EndsAt), m.By),
		Color: Blue,
	}
}

// Ago is shown by Discord as "5 minutes ago" or "in 2 hours", and stays current.
func Ago(t time.Time) string { return fmt.Sprintf("<t:%d:R>", t.Unix()) }

// Clock is shown by Discord as a time of day in the reader's time zone.
func Clock(t time.Time) string { return fmt.Sprintf("<t:%d:t>", t.Unix()) }

// FormatDuration returns for example "2 h 5 min".
func FormatDuration(d time.Duration) string {
	minutes := int(d.Minutes())
	var parts []string
	for _, unit := range []struct {
		minutes int
		name    string
	}{{1440, "d"}, {60, "h"}, {1, "min"}} {
		if n := minutes / unit.minutes; n > 0 && len(parts) < 2 {
			parts = append(parts, fmt.Sprintf("%d %s", n, unit.name))
			minutes %= unit.minutes
		}
	}
	return cmp.Or(strings.Join(parts, " "), "under 1 min")
}

// Cut shortens a text to at most n characters.
func Cut(text string, n int) string {
	if runes := []rune(text); len(runes) > n {
		return string(runes[:n-1]) + "…"
	}
	return text
}

func icon(severity string) string {
	if severity == critical {
		return "🔴"
	}
	return "🟠"
}
