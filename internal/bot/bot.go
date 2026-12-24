// Package bot holds everything the bot can do. Discord, the HTTP API and the background work all go through Bot, which
// guards the state with one lock.
package bot

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/SnakebiteEF2000/incident-bot/internal/config"
	"github.com/SnakebiteEF2000/incident-bot/internal/incident"
)

const (
	// "Until resolved" is a short silence that is renewed, so it ends by itself if the bot dies.
	renewFor    = 4 * time.Hour
	renewBefore = time.Hour

	retryPublish = 30 * time.Second
	housekeeping = time.Minute
	summaryCheck = 10 * time.Second

	noticeTimeout = 10 * time.Second
	expired       = "expired" // Alertmanager's state of a silence that is over
)

// UserError is a mistake that the person who asked can fix. It is shown to them as is.
type UserError string

func (e UserError) Error() string { return string(e) }

func userErrorf(format string, args ...any) error { return UserError(fmt.Sprintf(format, args...)) }

// Alertmanager is what the bot needs from Alertmanager.
type Alertmanager interface {
	Fingerprints(ctx context.Context) (map[string]bool, error)
	Silences(ctx context.Context) (map[string]string, error)
	PutSilence(ctx context.Context, s incident.Silence, start time.Time) (string, error)
	ExpireSilence(ctx context.Context, id string) error
}

// Store keeps the state.
type Store interface {
	Save(ctx context.Context, state []byte) error
}

// Update is an incident as Discord should show it.
type Update struct {
	IncidentID int
	MessageID  uint64 // 0: not posted yet
	ThreadID   uint64
	ThreadName string
	Card       incident.Card
	Actions    []Action
	Timeline   []string
	Ping       bool
}

// Published says what Discord accepted, also if the rest failed.
type Published struct {
	MessageID uint64
	ThreadID  uint64
	Lines     int // of the timeline
	Pinged    bool
}

// Publisher is the Discord side.
type Publisher interface {
	Ready() bool
	Publish(ctx context.Context, u Update) (Published, error)
	PublishNotice(ctx context.Context, messageID uint64, card incident.Card) (uint64, error)
}

// Action is something a button does.
type Action string

// The buttons of an incident.
const (
	Acknowledge      Action = "ack"
	SilenceOneHour   Action = "1h"
	SilenceFourHours Action = "4h"
	SilenceResolved  Action = "resolved"
	Unsilence        Action = "unsilence"
	AskAI            Action = "ask" // opens a dialog; see Bot.Ask
)

// Bot is safe for concurrent use.
type Bot struct {
	config    *config.Config
	am        Alertmanager
	store     Store
	publisher Publisher
	now       func() time.Time
	wake      chan struct{}
	metrics   Metrics    // nil: no status checks
	analyst   Analyst    // nil: no AI
	thinking  sync.Mutex // held while the AI works

	mu       sync.Mutex
	state    *incident.State
	engine   *incident.Engine
	webhooks int
	errors   map[string]int
	asked    map[int][]exchange // by incident; forgotten on a restart

	spentTotal float64 // since the start
}

// New returns a bot that continues from this state.
func New(c *config.Config, state *incident.State, store Store, am Alertmanager, p Publisher) *Bot {
	if state.Since.IsZero() {
		state.Since = time.Now()
	}
	return &Bot{
		config: c, state: state, engine: incident.NewEngine(c, state), store: store, am: am, publisher: p,
		now: time.Now, wake: make(chan struct{}, 1), errors: map[string]int{}, asked: map[int][]exchange{},
	}
}

// Receive handles a notification from Alertmanager. If the result can't be stored it fails, and Alertmanager tries again.
func (b *Bot) Receive(ctx context.Context, area string, firing []*incident.Alert, resolved []string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.webhooks++
	b.engine.Apply(area, firing, resolved, b.now())
	return b.save(ctx)
}

// Do runs the action of a button and returns the answer for the person who pressed it.
func (b *Bot) Do(ctx context.Context, action Action, incidentID int, by string) (string, error) {
	switch action {
	case Acknowledge:
		return b.acknowledge(ctx, incidentID, by)
	case SilenceOneHour:
		return b.silenceIncident(ctx, incidentID, time.Hour, by)
	case SilenceFourHours:
		return b.silenceIncident(ctx, incidentID, 4*time.Hour, by)
	case SilenceResolved:
		return b.silenceIncident(ctx, incidentID, 0, by)
	case Unsilence:
		return b.unsilenceIncident(ctx, incidentID, by)
	default:
		return "", userErrorf("Unknown button.")
	}
}

func (b *Bot) acknowledge(ctx context.Context, id int, by string) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	inc, err := b.openIncident(id)
	if err != nil {
		return "", err
	}
	inc.AckedBy, inc.Ping = by, false
	inc.Note("👀 Acknowledged by " + by)
	return fmt.Sprintf("Acknowledged #%d. No more reminders unless something critical is added.", id), b.save(ctx)
}

// silenceIncident silences for this long, or until the incident is resolved if it is 0.
func (b *Bot) silenceIncident(ctx context.Context, id int, length time.Duration, by string) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	inc, err := b.openIncident(id)
	if err != nil {
		return "", err
	}
	if err := b.dropSilences(ctx, b.engine.Silences(inc)); err != nil {
		return "", err
	}
	end, until := b.now().Add(renewFor), "until resolved"
	if length > 0 {
		end = b.now().Add(length)
		until = "until " + incident.Clock(end)
	}
	for _, matchers := range b.engine.Matchers(inc) {
		err := b.addSilence(ctx, &incident.Silence{
			Matchers: matchers, EndsAt: end, CreatedBy: by, Comment: fmt.Sprintf("incident #%d", id),
			IncidentID: id, UntilResolved: length == 0,
		})
		if err != nil {
			return "", errors.Join(err, b.save(ctx)) // keep those that were made
		}
	}
	inc.Note(fmt.Sprintf("🔕 Silenced %s by %s", until, by))
	return fmt.Sprintf("Silenced #%d %s. Only the alerts that fire now; anything new still gets through.", id, until), b.save(ctx)
}

func (b *Bot) unsilenceIncident(ctx context.Context, id int, by string) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	inc, err := b.openIncident(id)
	if err != nil {
		return "", err
	}
	silences := b.engine.Silences(inc)
	if len(silences) == 0 {
		return "", userErrorf("Incident #%d is not silenced.", id)
	}
	if err := b.dropSilences(ctx, silences); err != nil {
		return "", err
	}
	inc.Note("🔔 Silence removed by " + by)
	return fmt.Sprintf("Removed the silence of #%d.", id), b.save(ctx)
}

// SilenceAlert silences every alert with this name.
func (b *Bot) SilenceAlert(ctx context.Context, name string, length time.Duration, by, reason string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", userErrorf("Which alert?")
	}
	if limit := time.Duration(b.config.Silences.Max); length > limit {
		return "", userErrorf("The longest silence is %s.", incident.FormatDuration(limit))
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	end := b.now().Add(length)
	err := b.addSilence(ctx, &incident.Silence{
		Matchers: []incident.Matcher{incident.NewMatcher("alertname", name)},
		EndsAt:   end, CreatedBy: by, Comment: cmp.Or(reason, "no reason given"),
	})
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("Silenced every `%s`. Ends %s.", name, incident.Ago(end)), b.save(ctx)
}

// RemoveSilence ends the silence with this ID.
func (b *Bot) RemoveSilence(ctx context.Context, id string) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	i := slices.IndexFunc(b.state.Silences, func(s *incident.Silence) bool { return s.ID == id })
	if i < 0 {
		return "", userErrorf("That silence does not exist any more.")
	}
	s := b.state.Silences[i]
	if err := b.dropSilences(ctx, []*incident.Silence{s}); err != nil {
		return "", err
	}
	if inc := b.state.Incidents[s.IncidentID]; inc != nil {
		inc.Dirty = true
	}
	return "Removed the silence.", b.save(ctx)
}

// StartMaintenance silences all warnings, or changes the running maintenance.
func (b *Bot) StartMaintenance(ctx context.Context, length time.Duration, by, reason string) (string, error) {
	if limit := time.Duration(b.config.Maintenance.Max); length > limit {
		return "", userErrorf("The longest maintenance is %s.", incident.FormatDuration(limit))
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	m := &incident.Maintenance{EndsAt: b.now().Add(length), By: by, Reason: reason}
	if running := b.state.Maintenance; running != nil {
		m.SilenceID, m.MessageID = running.SilenceID, running.MessageID
	}
	if err := b.putMaintenance(ctx, m); err != nil {
		return "", err
	}
	b.state.Maintenance = m
	b.showMaintenance(ctx, "")
	return fmt.Sprintf("Maintenance until %s. Warnings are silent, critical alerts are not.", incident.Clock(m.EndsAt)), b.save(ctx)
}

// EndMaintenance ends it early.
func (b *Bot) EndMaintenance(ctx context.Context, by string) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.state.Maintenance == nil {
		return "", userErrorf("No maintenance is running.")
	}
	if err := b.am.ExpireSilence(ctx, b.state.Maintenance.SilenceID); err != nil {
		return "", err
	}
	b.finishMaintenance(ctx, "Ended by "+by)
	return "Maintenance ended. Whatever is still broken is reported in a few minutes.", b.save(ctx)
}

func (b *Bot) putMaintenance(ctx context.Context, m *incident.Maintenance) error {
	id, err := b.am.PutSilence(ctx, incident.Silence{
		ID: m.SilenceID, Matchers: []incident.Matcher{incident.NewMatcher("severity", "warning")},
		EndsAt: m.EndsAt, CreatedBy: m.By, Comment: "maintenance: " + m.Reason,
	}, b.now())
	if err == nil {
		m.SilenceID = id
	}
	return err
}

func (b *Bot) finishMaintenance(ctx context.Context, note string) {
	b.showMaintenance(ctx, note)
	b.state.Maintenance = nil
}

// showMaintenance only logs errors: the maintenance itself must work without Discord.
func (b *Bot) showMaintenance(ctx context.Context, note string) {
	ctx, cancel := context.WithTimeout(ctx, noticeTimeout) // the lock is held
	defer cancel()
	m := b.state.Maintenance
	id, err := b.publisher.PublishNotice(ctx, m.MessageID, m.Card(note))
	if err != nil {
		b.failed("discord", err)
		return
	}
	m.MessageID = id
}

// Run publishes changes and does the housekeeping until the context ends.
func (b *Bot) Run(ctx context.Context) {
	retry, tick := time.NewTicker(retryPublish), time.NewTicker(housekeeping)
	defer retry.Stop()
	defer tick.Stop()
	if b.analyst != nil {
		var wg sync.WaitGroup
		defer wg.Wait()
		wg.Go(func() { b.runSummaries(ctx) })
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			b.housekeep(ctx)
		case <-b.wake:
		case <-retry.C:
		}
		b.publishChanges(ctx)
	}
}

func (b *Bot) runSummaries(ctx context.Context) {
	tick := time.NewTicker(summaryCheck)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			b.summarize(ctx)
		}
	}
}

// publishChanges talks to Discord without holding the lock: Discord can be slow, and alerts must still get in.
func (b *Bot) publishChanges(ctx context.Context) {
	if !b.publisher.Ready() {
		return
	}
	for _, u := range b.takeUpdates() {
		done, err := b.publisher.Publish(ctx, u)
		b.published(ctx, u, done, err)
	}
}

func (b *Bot) takeUpdates() []Update {
	b.mu.Lock()
	defer b.mu.Unlock()
	var updates []Update
	for _, id := range slices.Sorted(maps.Keys(b.state.Incidents)) {
		inc := b.state.Incidents[id]
		if !inc.Dirty {
			continue
		}
		updates = append(updates, Update{
			IncidentID: id, MessageID: inc.MessageID, ThreadID: inc.ThreadID,
			ThreadName: incident.Cut(fmt.Sprintf("#%d %s", id, b.engine.Lead(inc).Summary), 100),
			Card:       b.engine.Card(inc), Actions: b.actions(inc),
			Timeline: slices.Clone(inc.Timeline), Ping: inc.Ping,
		})
		inc.Dirty, inc.Ping = false, false // set again by whatever happens meanwhile
	}
	return updates
}

func (b *Bot) published(ctx context.Context, u Update, done Published, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	inc := b.state.Incidents[u.IncidentID]
	if inc == nil {
		return
	}
	inc.MessageID, inc.ThreadID = done.MessageID, done.ThreadID
	inc.Timeline = inc.Timeline[done.Lines:]
	if err != nil {
		inc.Dirty = true
		inc.Ping = inc.Ping || (u.Ping && !done.Pinged)
		b.failed("discord", err)
	}
	if err := b.store.Save(ctx, b.encoded()); err != nil {
		b.failed("store", err)
	}
}

func (b *Bot) actions(inc *incident.Incident) []Action {
	var actions []Action
	if !inc.Open() {
		return nil
	}
	if inc.AckedBy == "" {
		actions = append(actions, Acknowledge)
	}
	if len(b.engine.Silences(inc)) > 0 {
		actions = append(actions, Unsilence)
	} else {
		actions = append(actions, SilenceOneHour, SilenceFourHours, SilenceResolved)
	}
	if b.HasAI() {
		actions = append(actions, AskAI)
	}
	return actions
}

func (b *Bot) housekeep(ctx context.Context) {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	known, err := b.am.Fingerprints(ctx)
	if err != nil {
		known = nil
		b.failed("alertmanager", err)
	}
	b.engine.Tick(now, known)
	if err := b.checkSilences(ctx, now); err != nil {
		b.failed("alertmanager", err)
	}
	if m := b.state.Maintenance; m != nil && !now.Before(m.EndsAt) {
		b.finishMaintenance(ctx, "Ended: time is up")
	}
	if err := b.save(ctx); err != nil {
		b.failed("store", err)
	}
}

// checkSilences ends, renews and restores silences. Without a volume, Alertmanager loses them on a restart.
func (b *Bot) checkSilences(ctx context.Context, now time.Time) error {
	remote, err := b.am.Silences(ctx)
	if err != nil {
		return err
	}
	for _, s := range slices.Clone(b.state.Silences) {
		if err := b.checkSilence(ctx, now, s, remote); err != nil {
			return err
		}
	}
	if m := b.state.Maintenance; m != nil && now.Before(m.EndsAt) && remote[m.SilenceID] == "" {
		m.SilenceID = ""
		return b.putMaintenance(ctx, m)
	}
	return nil
}

func (b *Bot) checkSilence(ctx context.Context, now time.Time, s *incident.Silence, remote map[string]string) error {
	inc := b.state.Incidents[s.IncidentID]
	if s.IncidentID != 0 && (inc == nil || !inc.Open()) {
		return b.dropSilences(ctx, []*incident.Silence{s})
	}
	limit := s.CreatedAt.Add(time.Duration(b.config.Silences.Max))
	removedElsewhere := remote[s.ID] == expired && now.Before(s.EndsAt)
	renew := s.UntilResolved && now.Before(limit) && s.EndsAt.Sub(now) < renewBefore && s.EndsAt.Before(limit)
	switch {
	case renew && !removedElsewhere:
		renewed := *s
		renewed.EndsAt = earlier(now.Add(renewFor), limit)
		if remote[s.ID] == "" {
			renewed.ID = ""
		}
		id, err := b.am.PutSilence(ctx, renewed, now)
		if err != nil {
			return err
		}
		s.ID, s.EndsAt = id, renewed.EndsAt
	case removedElsewhere || !now.Before(s.EndsAt):
		b.forgetSilence(s)
		if inc != nil && len(b.engine.Silences(inc)) == 0 {
			inc.Note("🔔 The silence ended, still firing")
		}
	case remote[s.ID] == "":
		lost := *s
		lost.ID = ""
		id, err := b.am.PutSilence(ctx, lost, now)
		if err != nil {
			return err
		}
		s.ID = id
	}
	return nil
}

// Summary is one line of a list.
type Summary struct {
	ID        int
	Critical  bool
	Title     string
	OpenedAt  time.Time
	MessageID uint64
}

// Incidents lists the open incidents, newest first.
func (b *Bot) Incidents() []Summary {
	b.mu.Lock()
	defer b.mu.Unlock()
	var list []Summary
	for _, inc := range b.engine.OpenIncidents() {
		list = append(list, Summary{inc.ID, inc.Critical(), b.engine.Lead(inc).Summary, inc.OpenedAt, inc.MessageID})
	}
	return list
}

// Thread returns the thread of an incident.
func (b *Bot) Thread(incidentID int) (threadID uint64, ok bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	inc := b.state.Incidents[incidentID]
	if inc == nil {
		return 0, false
	}
	return inc.ThreadID, inc.ThreadID != 0
}

// InThread returns the incident that this thread belongs to.
func (b *Bot) InThread(threadID uint64) (incidentID int, ok bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for id, inc := range b.state.Incidents {
		if inc.ThreadID == threadID {
			return id, true
		}
	}
	return 0, false
}

// FiringNames lists the names of all alerts in open incidents.
func (b *Bot) FiringNames() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	names := map[string]bool{}
	for _, inc := range b.engine.OpenIncidents() {
		for _, a := range inc.Active() {
			names[a.Name] = true
		}
	}
	return slices.Sorted(maps.Keys(names))
}

// Silences lists the silences made with the bot.
func (b *Bot) Silences() []incident.Silence {
	b.mu.Lock()
	defer b.mu.Unlock()
	list := make([]incident.Silence, 0, len(b.state.Silences))
	for _, s := range b.state.Silences {
		list = append(list, *s)
	}
	return list
}

// Stats are the numbers for the metrics.
type Stats struct {
	Connected                         bool
	Critical, Warning, Unpublished    int
	Webhooks                          int
	DiscordErrors, AlertmanagerErrors int
	StoreErrors, AIErrors             int
	SpentUSD                          float64
}

// Stats returns the current numbers.
func (b *Bot) Stats() Stats {
	connected := b.publisher.Ready()
	b.mu.Lock()
	defer b.mu.Unlock()
	s := Stats{
		Connected: connected, Webhooks: b.webhooks, DiscordErrors: b.errors["discord"],
		AlertmanagerErrors: b.errors["alertmanager"], StoreErrors: b.errors["store"],
		AIErrors: b.errors["ai"], SpentUSD: b.spentTotal,
	}
	for _, inc := range b.state.Incidents {
		if inc.Dirty {
			s.Unpublished++
		}
		switch {
		case !inc.Open():
		case inc.Critical():
			s.Critical++
		default:
			s.Warning++
		}
	}
	return s
}

// --- helpers; the lock is held ---

func (b *Bot) openIncident(id int) (*incident.Incident, error) {
	inc := b.state.Incidents[id]
	switch {
	case inc == nil:
		return nil, userErrorf("Incident #%d is no longer stored.", id)
	case !inc.Open():
		return nil, userErrorf("Incident #%d is already resolved.", id)
	}
	return inc, nil
}

func (b *Bot) addSilence(ctx context.Context, s *incident.Silence) error {
	s.CreatedAt = b.now()
	id, err := b.am.PutSilence(ctx, *s, s.CreatedAt)
	if err != nil {
		return err
	}
	s.ID = id
	b.state.Silences = append(b.state.Silences, s)
	return nil
}

func (b *Bot) dropSilences(ctx context.Context, silences []*incident.Silence) error {
	for _, s := range silences {
		if err := b.am.ExpireSilence(ctx, s.ID); err != nil {
			return err
		}
		b.forgetSilence(s)
	}
	return nil
}

func (b *Bot) forgetSilence(s *incident.Silence) {
	b.state.Silences = slices.DeleteFunc(b.state.Silences, func(other *incident.Silence) bool { return other == s })
}

// save stores the state and has the changes published.
func (b *Bot) save(ctx context.Context) error {
	select {
	case b.wake <- struct{}{}:
	default: // already going to
	}
	return b.store.Save(ctx, b.encoded())
}

func (b *Bot) encoded() []byte {
	encoded, err := json.Marshal(b.state)
	if err != nil {
		panic(err) // plain data always encodes
	}
	return encoded
}

func (b *Bot) failed(what string, err error) {
	b.errors[what]++
	slog.Error(what+" failed", "err", err)
}

func earlier(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}
