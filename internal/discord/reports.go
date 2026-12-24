package discord

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"

	core "github.com/SnakebiteEF2000/incident-bot/internal/bot"
	"github.com/SnakebiteEF2000/incident-bot/internal/incident"
)

const (
	maxFrequent = 5
	maxLatest   = 5
	day         = 24 * time.Hour
)

func statusText(s core.Status) string {
	var lines []string
	for _, c := range s.Checks {
		icon := map[core.CheckState]string{core.CheckOK: "🟢", core.CheckBad: "🔴"}[c.State]
		lines = append(lines, fmt.Sprintf("%s **%s:** %s", cmp.Or(icon, "⚪"), c.Name, c.Text))
	}
	incidents := "🟢 No open incidents"
	switch {
	case s.Critical > 0:
		incidents = fmt.Sprintf("🔴 %s, %d critical", count(s.Critical+s.Warning, "open incident"), s.Critical)
	case s.Warning > 0:
		incidents = "🟠 " + count(s.Warning, "open incident")
	}
	lines = append(lines, "", incidents)
	if s.Silences > 0 {
		lines = append(lines, "🔕 "+count(s.Silences, "silence"))
	}
	if !s.MaintenanceUntil.IsZero() {
		lines = append(lines, "🛠️ Maintenance until "+incident.Clock(s.MaintenanceUntil))
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

func costText(c core.Costs) string {
	period := func(name string, s incident.Spent) string {
		line := fmt.Sprintf("**%s:** %.2f USD for %s and %s", name, s.USD, plural(s.Summaries, "summary", "summaries"), count(s.Questions, "question"))
		if n := s.Summaries + s.Questions; n > 0 {
			line += fmt.Sprintf(", %.1f cents each", 100*s.USD/float64(n))
		}
		return line
	}
	lines := []string{
		period("Today", c.Today),
		fmt.Sprintf("%.2f of %.2f USD left, starts again %s", max(0, c.LimitUSD-c.Today.USD), c.LimitUSD, incident.Ago(c.Resets)),
		"",
		period("7 days", c.Week),
		period("30 days", c.Month),
	}
	if c.Resets.Sub(c.RecordedSince) < incident.KeepHistory {
		lines = append(lines, "Recorded since "+date(c.RecordedSince))
	}
	lines = append(lines, "")
	if c.Paused {
		lines = append(lines, "⏸️ Automatic summaries are off (`/ai on`)")
	}
	if !c.KeyExpires.IsZero() {
		icon := "🔑"
		if c.KeyExpires.Sub(c.Resets) < 7*day {
			icon = "⚠️"
		}
		lines = append(lines, fmt.Sprintf("%s The API key expires on %s (%s)", icon, date(c.KeyExpires), incident.Ago(c.KeyExpires)))
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

func (d *Discord) historyText(h core.History, length time.Duration, now time.Time) string {
	var lines []string
	critical, open := 0, 0
	var total time.Duration
	var longest incident.Past
	frequent := map[string]int{}
	for _, p := range h.Incidents {
		if p.Critical {
			critical++
		}
		for _, name := range p.Alerts {
			frequent[name]++
		}
		if p.Open() {
			open++
			continue
		}
		total += duration(p, now)
		if longest.ID == 0 || duration(p, now) > duration(longest, now) {
			longest = p
		}
	}
	lines = append(lines, fmt.Sprintf("**Last %d days:** %s, %d critical, %d still open",
		int(length/day), count(len(h.Incidents), "incident"), critical, open))
	if past := len(h.Incidents) - open; past > 0 {
		lines = append(lines, fmt.Sprintf("They lasted %s on average, the longest %s (%s)",
			incident.FormatDuration(total/time.Duration(past)), incident.FormatDuration(duration(longest, now)), d.link(longest.ID, longest.MessageID)))
	}
	if now.Sub(h.RecordedSince) < length {
		lines = append(lines, "Recorded since "+date(h.RecordedSince))
	}
	if len(h.Incidents) == 0 {
		return strings.Join(lines, "\n")
	}

	lines = append(lines, "", "**Most frequent alerts**")
	names := make([]string, 0, len(frequent))
	for name := range frequent {
		names = append(names, name)
	}
	slices.SortFunc(names, func(a, b string) int { return cmp.Or(cmp.Compare(frequent[b], frequent[a]), cmp.Compare(a, b)) })
	for _, name := range names[:min(len(names), maxFrequent)] {
		lines = append(lines, fmt.Sprintf("`%s` in %s", incident.Cut(name, 60), count(frequent[name], "incident")))
	}

	lines = append(lines, "", "**Latest**")
	for _, p := range h.Incidents[:min(len(h.Incidents), maxLatest)] {
		icon, lasted := "🟠", "lasted "+incident.FormatDuration(duration(p, now))
		if p.Critical {
			icon = "🔴"
		}
		if p.Open() {
			lasted = "still open"
		}
		lines = append(lines, fmt.Sprintf("%s %s %s · %s, %s", icon, d.link(p.ID, p.MessageID), incident.Cut(p.Title, 60), incident.Ago(p.OpenedAt), lasted))
	}
	return strings.Join(lines, "\n")
}

func duration(p incident.Past, now time.Time) time.Duration {
	if p.Open() {
		return now.Sub(p.OpenedAt)
	}
	return p.ResolvedAt.Sub(p.OpenedAt)
}

// link returns the number of an incident, linked to its message.
func (d *Discord) link(id int, messageID uint64) string {
	if messageID == 0 {
		return fmt.Sprintf("#%d", id)
	}
	return fmt.Sprintf("[#%d](https://discord.com/channels/%s/%s/%d)", id, d.guild, d.channel, messageID)
}

func date(t time.Time) string { return fmt.Sprintf("<t:%d:D>", t.Unix()) }

func count(n int, one string) string { return plural(n, one, one+"s") }

func plural(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", n, many)
}
