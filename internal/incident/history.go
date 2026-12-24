package incident

import (
	"cmp"
	"maps"
	"slices"
	"time"
)

const (
	// KeepHistory is how long past incidents and past days are remembered.
	KeepHistory = 30 * 24 * time.Hour
	maxHistory  = 1000 // the state has to fit in a ConfigMap
)

// Past is what is kept of an incident.
type Past struct {
	ID         int       `json:"id"`
	Title      string    `json:"title"`
	Critical   bool      `json:"critical,omitempty"` // at any time
	OpenedAt   time.Time `json:"opened_at"`
	ResolvedAt time.Time `json:"resolved_at,omitzero"`
	Alerts     []string  `json:"alerts"` // names, each once
	MessageID  uint64    `json:"message_id,omitempty"`
}

// Open says whether it is not past yet.
func (p Past) Open() bool { return p.ResolvedAt.IsZero() }

func (e *Engine) past(inc *Incident) Past {
	p := Past{
		ID: inc.ID, Title: Cut(e.Lead(inc).Summary, 100), OpenedAt: inc.OpenedAt, ResolvedAt: inc.ResolvedAt, MessageID: inc.MessageID,
	}
	names := map[string]bool{}
	for _, a := range inc.Alerts {
		names[a.Name] = true
		p.Critical = p.Critical || a.Severity == critical
	}
	p.Alerts = slices.Sorted(maps.Keys(names))
	return p
}

// forget drops incidents that are over for a while, and keeps a short record of them.
func (e *Engine) forget(now time.Time) {
	maps.DeleteFunc(e.state.Incidents, func(_ int, inc *Incident) bool {
		done := !inc.Open() && !inc.Dirty && now.Sub(inc.ResolvedAt) > keepResolved
		if done {
			e.state.History = append(e.state.History, e.past(inc))
		}
		return done
	})
	e.state.History = slices.DeleteFunc(e.state.History, func(p Past) bool { return now.Sub(p.OpenedAt) > KeepHistory })
	slices.SortFunc(e.state.History, func(a, b Past) int { return cmp.Compare(a.ID, b.ID) })
	if extra := len(e.state.History) - maxHistory; extra > 0 {
		e.state.History = slices.Delete(e.state.History, 0, extra)
	}
}

// History returns the incidents that opened after this time, newest first, including the open ones.
func (e *Engine) History(after time.Time) []Past {
	var all []Past
	for _, inc := range e.newestFirst() {
		all = append(all, e.past(inc))
	}
	all = append(all, e.state.History...)
	all = slices.DeleteFunc(all, func(p Past) bool { return p.OpenedAt.Before(after) })
	slices.SortFunc(all, func(a, b Past) int { return cmp.Compare(b.ID, a.ID) })
	return all
}
