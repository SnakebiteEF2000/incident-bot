package incident

import (
	"cmp"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/SnakebiteEF2000/incident-bot/internal/config"
)

const (
	// MissingGrace is how long Alertmanager may not know an alert before it counts as resolved. It forgets everything
	// on a restart, until Prometheus or vmalert send the alerts again.
	MissingGrace = 5 * time.Minute
	keepResolved = 24 * time.Hour

	// SummaryDelay gives related alerts time to arrive, and spares incidents that end by themselves.
	SummaryDelay = 2 * time.Minute
)

// Engine applies events to the state. It is not safe for concurrent use.
type Engine struct {
	config   *config.Config
	state    *State
	volatile map[string]bool
}

// NewEngine returns an engine that works on this state.
func NewEngine(c *config.Config, s *State) *Engine {
	volatile := map[string]bool{}
	for _, label := range c.Correlation.VolatileLabels {
		volatile[label] = true
	}
	return &Engine{config: c, state: s, volatile: volatile}
}

// Apply handles one notification: the alerts that fire, and the fingerprints of those that ended.
func (e *Engine) Apply(area string, firing []*Alert, resolved []string, now time.Time) {
	// Critical first, so that a new incident starts with what matters.
	slices.SortStableFunc(firing, bySeverityThenAge)
	for _, alert := range firing {
		alert.Area = area
		e.fire(alert, now)
	}
	for _, fingerprint := range resolved {
		for _, inc := range e.OpenIncidents() {
			if alert := inc.Alerts[fingerprint]; alert != nil && alert.Active() {
				e.end(inc, alert, now)
			}
		}
	}
	e.closeFinished(now)
}

func (e *Engine) fire(alert *Alert, now time.Time) {
	inc := e.findKnown(alert, now)
	if inc == nil {
		inc = e.findRelated(alert, now)
	}
	if inc == nil {
		inc = e.open(alert.Area, now)
	}
	wasCritical := inc.Critical()
	moved := e.twinActive(inc, alert)
	old := inc.Alerts[alert.Fingerprint]
	inc.Alerts[alert.Fingerprint] = alert

	if old != nil && old.Active() {
		if old.Summary != alert.Summary || old.Description != alert.Description {
			inc.Dirty = true
		}
		return
	}
	if moved { // the same problem under a new pod name is not news
		inc.Dirty = true
		return
	}
	if !inc.Open() {
		inc.ResolvedAt = time.Time{}
		inc.AckedBy = ""
		inc.Note("🔁 Back again: the incident is open again")
	}
	inc.JoinedAt = now
	inc.Note(icon(alert.Severity) + " " + alert.Summary)
	if alert.Severity == critical && !wasCritical {
		inc.Ping = true
		inc.AckedBy = "" // acknowledging a warning says nothing about a critical alert
		inc.NotifiedAt = now
		inc.SummaryDue = now.Add(SummaryDelay) // a new situation
	}
}

// findKnown returns an incident that already has this alert, also under another pod name.
func (e *Engine) findKnown(alert *Alert, now time.Time) *Incident {
	identity := e.identity(alert)
	for _, inc := range e.newestFirst() {
		if !inc.Open() && now.Sub(inc.ResolvedAt) > e.window() {
			continue
		}
		for fingerprint, known := range inc.Alerts {
			if fingerprint == alert.Fingerprint || e.identity(known) == identity {
				return inc
			}
		}
	}
	return nil
}

func (e *Engine) findRelated(alert *Alert, now time.Time) *Incident {
	if e.standalone(alert) {
		return nil
	}
	var candidates []*Incident
	for _, inc := range e.OpenIncidents() {
		for _, a := range inc.Alerts {
			if !e.standalone(a) {
				candidates = append(candidates, inc)
				break
			}
		}
	}
	causes := e.config.Correlation.Causes
	for _, cause := range causes {
		for _, inc := range candidates {
			isCause := func(a *Alert) bool { return a.Name == cause.Alert }
			if slices.Contains(cause.Areas, alert.Area) && slices.ContainsFunc(inc.Active(), isCause) {
				return inc
			}
		}
	}
	for _, inc := range candidates {
		if now.Sub(inc.JoinedAt) > e.window() {
			continue
		}
		// The cause can also arrive after its side effects.
		lateCause := func(c config.Cause) bool { return c.Alert == alert.Name && slices.Contains(c.Areas, inc.Area) }
		if inc.Area == alert.Area || slices.ContainsFunc(causes, lateCause) {
			return inc
		}
	}
	return nil
}

func (e *Engine) open(area string, now time.Time) *Incident {
	e.state.LastID++
	inc := &Incident{
		ID: e.state.LastID, Area: area, OpenedAt: now, JoinedAt: now, NotifiedAt: now, Alerts: map[string]*Alert{},
		SummaryDue: now.Add(SummaryDelay),
	}
	e.state.Incidents[inc.ID] = inc
	return inc
}

func (e *Engine) end(inc *Incident, alert *Alert, now time.Time) {
	alert.EndedAt = now
	if e.twinActive(inc, alert) {
		inc.Dirty = true
		return
	}
	inc.Note("✅ " + alert.Summary)
}

func (e *Engine) closeFinished(now time.Time) {
	for _, inc := range e.OpenIncidents() {
		if len(inc.Active()) == 0 {
			inc.ResolvedAt = now
			inc.Note("🟢 Everything is resolved")
			inc.SummaryDue = time.Time{}
			if inc.Summary != "" { // it would keep describing a problem that is over
				inc.SummaryDue = now
			}
		}
	}
}

// Tick does what depends only on time. known holds the fingerprints that Alertmanager has right now, or is nil if it
// could not be asked.
func (e *Engine) Tick(now time.Time, known map[string]bool) {
	if known != nil {
		e.endMissing(now, known)
	}
	for _, inc := range e.OpenIncidents() {
		wait := e.config.Reminders.Warning
		if inc.Critical() {
			wait = e.config.Reminders.Critical
		}
		if now.Sub(inc.NotifiedAt) < time.Duration(wait) {
			continue
		}
		inc.NotifiedAt = now
		if inc.AckedBy == "" && len(e.Silences(inc)) == 0 {
			inc.Note("⏰ Still open and not acknowledged")
			inc.Ping = inc.Critical()
		}
	}
	maps.DeleteFunc(e.state.Incidents, func(_ int, inc *Incident) bool {
		return !inc.Open() && !inc.Dirty && now.Sub(inc.ResolvedAt) > keepResolved
	})
}

// endMissing resolves alerts that Alertmanager no longer has: it sends no "resolved" for silenced ones.
func (e *Engine) endMissing(now time.Time, known map[string]bool) {
	for _, inc := range e.OpenIncidents() {
		for _, alert := range inc.Active() {
			switch {
			case known[alert.Fingerprint]:
				alert.MissingSince = time.Time{}
			case alert.MissingSince.IsZero():
				alert.MissingSince = now
			case now.Sub(alert.MissingSince) >= MissingGrace:
				e.end(inc, alert, now)
			}
		}
	}
	e.closeFinished(now)
}

// OpenIncidents returns the open incidents, newest first.
func (e *Engine) OpenIncidents() []*Incident {
	return slices.DeleteFunc(e.newestFirst(), func(i *Incident) bool { return !i.Open() })
}

// DueSummaries returns the incidents whose summary should be written now, oldest first.
func (e *Engine) DueSummaries(now time.Time) []*Incident {
	due := slices.DeleteFunc(e.newestFirst(), func(i *Incident) bool {
		return i.SummaryDue.IsZero() || now.Before(i.SummaryDue)
	})
	slices.Reverse(due)
	return due
}

// Facts describes the incident for the AI.
func (e *Engine) Facts(inc *Incident) map[string]any {
	const maxAlerts = 30
	var alerts []map[string]any
	all := slices.SortedFunc(maps.Values(inc.Alerts), func(a, b *Alert) int {
		return cmp.Or(first(a.Active(), b.Active()), bySeverityThenAge(a, b))
	})
	for _, a := range all[:min(len(all), maxAlerts)] {
		one := map[string]any{
			"summary": a.Summary, "description": a.Description, "labels": a.Labels, "started": a.StartsAt.UTC().Format(time.RFC3339),
		}
		if !a.Active() {
			one["ended"] = a.EndedAt.UTC().Format(time.RFC3339)
		}
		alerts = append(alerts, one)
	}
	facts := map[string]any{
		"id": inc.ID, "area": inc.Area, "opened": inc.OpenedAt.UTC().Format(time.RFC3339), "alert_count": len(all), "alerts": alerts,
	}
	if !inc.Open() {
		facts["resolved"] = inc.ResolvedAt.UTC().Format(time.RFC3339)
	}
	if inc.Summary != "" {
		facts["summary"] = inc.Summary
	}
	return facts
}

// Silences returns the silences of this incident.
func (e *Engine) Silences(inc *Incident) []*Silence {
	var found []*Silence
	for _, s := range e.state.Silences {
		if s.IncidentID == inc.ID {
			found = append(found, s)
		}
	}
	return found
}

// Lead returns the alert an incident is named after: critical, then a known cause, then the oldest.
func (e *Engine) Lead(inc *Incident) *Alert {
	alerts := e.shown(inc)
	return slices.MinFunc(alerts, func(a, b *Alert) int {
		return cmp.Or(
			first(a.Severity == critical, b.Severity == critical),
			first(e.isCause(a), e.isCause(b)),
			bySeverityThenAge(a, b),
		)
	})
}

// shown returns the alerts that describe the incident: the active ones, or all of them once it is resolved.
func (e *Engine) shown(inc *Incident) []*Alert {
	if active := inc.Active(); len(active) > 0 {
		return active
	}
	return slices.Collect(maps.Values(inc.Alerts))
}

// Matchers returns one set of silence matchers per alert name. Together they match exactly what fires now.
func (e *Engine) Matchers(inc *Incident) [][]Matcher {
	byName := map[string][]*Alert{}
	for _, a := range inc.Active() {
		byName[a.Name] = append(byName[a.Name], a)
	}
	var result [][]Matcher
	for _, name := range slices.Sorted(maps.Keys(byName)) {
		matchers := []Matcher{NewMatcher("alertname", name)}
		alerts := byName[name]
		for _, label := range slices.Sorted(maps.Keys(alerts[0].Labels)) {
			if label == "alertname" || e.volatile[label] {
				continue
			}
			values := map[string]bool{}
			everywhere := true
			for _, a := range alerts {
				value, ok := a.Labels[label]
				everywhere = everywhere && ok
				values[value] = true
			}
			if everywhere {
				matchers = append(matchers, NewMatcher(label, slices.Sorted(maps.Keys(values))...))
			}
		}
		result = append(result, matchers)
	}
	return result
}

// NewMatcher matches a label that has one of these values.
func NewMatcher(name string, values ...string) Matcher {
	if len(values) == 1 {
		return Matcher{Name: name, Value: values[0], IsEqual: true}
	}
	quoted := make([]string, len(values))
	for i, v := range values {
		quoted[i] = regexp.QuoteMeta(v)
	}
	return Matcher{Name: name, Value: strings.Join(quoted, "|"), IsRegex: true, IsEqual: true}
}

func (e *Engine) window() time.Duration { return time.Duration(e.config.Correlation.Window) }

func (e *Engine) newestFirst() []*Incident {
	return slices.SortedFunc(maps.Values(e.state.Incidents), func(a, b *Incident) int { return b.ID - a.ID })
}

// identity tells problems apart by their labels, without those that change when a pod restarts.
func (e *Engine) identity(a *Alert) string {
	var b strings.Builder
	for _, label := range slices.Sorted(maps.Keys(a.Labels)) {
		if !e.volatile[label] {
			b.WriteString(label + "\x00" + a.Labels[label] + "\x00")
		}
	}
	return b.String()
}

// twinActive says whether the same problem also fires under another fingerprint.
func (e *Engine) twinActive(inc *Incident, alert *Alert) bool {
	identity := e.identity(alert)
	return slices.ContainsFunc(inc.Active(), func(a *Alert) bool {
		return a.Fingerprint != alert.Fingerprint && e.identity(a) == identity
	})
}

func (e *Engine) standalone(a *Alert) bool {
	for label, value := range e.config.Correlation.Standalone {
		if a.Labels[label] == value {
			return true
		}
	}
	return false
}

func (e *Engine) isCause(a *Alert) bool {
	return slices.ContainsFunc(e.config.Correlation.Causes, func(c config.Cause) bool { return c.Alert == a.Name })
}

func bySeverityThenAge(a, b *Alert) int {
	return cmp.Or(
		first(a.Severity == critical, b.Severity == critical),
		a.StartsAt.Compare(b.StartsAt),
		strings.Compare(a.Fingerprint, b.Fingerprint),
	)
}

// first sorts true before false.
func first(a, b bool) int {
	switch {
	case a == b:
		return 0
	case a:
		return -1
	default:
		return 1
	}
}
