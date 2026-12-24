// Package incident groups alerts into incidents. It is pure logic: no network, no Discord, and the time is passed in.
package incident

import "time"

const critical = "critical"

// Alert is one alert as Alertmanager reports it.
type Alert struct {
	Fingerprint  string            `json:"fingerprint"`
	Name         string            `json:"name"`
	Severity     string            `json:"severity"`
	Area         string            `json:"area"`
	Labels       map[string]string `json:"labels"`
	Summary      string            `json:"summary"`
	Description  string            `json:"description"`
	StartsAt     time.Time         `json:"starts_at"`
	EndedAt      time.Time         `json:"ended_at,omitzero"`
	MissingSince time.Time         `json:"missing_since,omitzero"`
}

// Active says whether the alert still fires.
func (a *Alert) Active() bool { return a.EndedAt.IsZero() }

// Incident is one or more related alerts: one message and one thread in Discord.
type Incident struct {
	ID         int               `json:"id"`
	Area       string            `json:"area"`
	OpenedAt   time.Time         `json:"opened_at"`
	JoinedAt   time.Time         `json:"joined_at"` // the last new alert; the correlation window starts here
	NotifiedAt time.Time         `json:"notified_at"`
	ResolvedAt time.Time         `json:"resolved_at,omitzero"`
	AckedBy    string            `json:"acked_by,omitempty"`
	Alerts     map[string]*Alert `json:"alerts"`
	MessageID  uint64            `json:"message_id,omitempty"`
	ThreadID   uint64            `json:"thread_id,omitempty"`
	Summary    string            `json:"summary,omitempty"`    // by the AI
	SummaryDue time.Time         `json:"summary_due,omitzero"` // when to write it, or to write it again
	Summaries  int               `json:"summaries,omitempty"`  // how often it was written

	// What Discord does not show yet:
	Dirty    bool     `json:"dirty,omitempty"`
	Ping     bool     `json:"ping,omitempty"`
	Timeline []string `json:"timeline,omitempty"`
}

// Open says whether something still fires.
func (i *Incident) Open() bool { return i.ResolvedAt.IsZero() }

// Active returns the alerts that still fire, in no particular order.
func (i *Incident) Active() []*Alert {
	var active []*Alert
	for _, a := range i.Alerts {
		if a.Active() {
			active = append(active, a)
		}
	}
	return active
}

// Critical says whether a critical alert fires.
func (i *Incident) Critical() bool {
	for _, a := range i.Active() {
		if a.Severity == critical {
			return true
		}
	}
	return false
}

// Note adds a line to the thread.
func (i *Incident) Note(text string) {
	i.Timeline = append(i.Timeline, text)
	i.Dirty = true
}

// Matcher is a silence matcher in Alertmanager's format.
type Matcher struct {
	Name    string `json:"name"`
	Value   string `json:"value"`
	IsRegex bool   `json:"isRegex"`
	IsEqual bool   `json:"isEqual"`
}

// Silence is a silence that the bot made in Alertmanager.
type Silence struct {
	ID            string    `json:"id"`
	Matchers      []Matcher `json:"matchers"`
	CreatedAt     time.Time `json:"created_at"`
	EndsAt        time.Time `json:"ends_at"`
	CreatedBy     string    `json:"created_by"`
	Comment       string    `json:"comment"`
	IncidentID    int       `json:"incident_id,omitempty"` // 0: made by alert name
	UntilResolved bool      `json:"until_resolved,omitempty"`
}

// AlertName returns the alert that is silenced.
func (s *Silence) AlertName() string {
	for _, m := range s.Matchers {
		if m.Name == "alertname" {
			return m.Value
		}
	}
	return "?"
}

// Maintenance silences all warnings for a while.
type Maintenance struct {
	SilenceID string    `json:"silence_id"`
	EndsAt    time.Time `json:"ends_at"`
	By        string    `json:"by"`
	Reason    string    `json:"reason"`
	MessageID uint64    `json:"message_id,omitempty"`
}

// State is everything the bot remembers.
type State struct {
	LastID      int               `json:"last_id"`
	Incidents   map[int]*Incident `json:"incidents"`
	Silences    []*Silence        `json:"silences"`
	Maintenance *Maintenance      `json:"maintenance,omitempty"`
	Spent       Spent             `json:"spent,omitzero"` // today
	SpentBefore []Spent           `json:"spent_before,omitempty"`
	AIPaused    bool              `json:"ai_paused,omitempty"`
	History     []Past            `json:"history,omitempty"` // oldest first
	Since       time.Time         `json:"since,omitzero"`    // when the records of History and SpentBefore start
}

// Spent is what the AI cost on one day.
type Spent struct {
	Day       string  `json:"day"` // in UTC
	USD       float64 `json:"usd"`
	Summaries int     `json:"summaries,omitempty"`
	Questions int     `json:"questions,omitempty"`
}

// Add adds what was spent on another day.
func (s *Spent) Add(other Spent) {
	s.USD += other.USD
	s.Summaries += other.Summaries
	s.Questions += other.Questions
}

// NewState returns an empty state.
func NewState() *State { return &State{Incidents: map[int]*Incident{}} }
