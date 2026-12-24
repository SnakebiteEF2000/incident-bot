package bot

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/SnakebiteEF2000/incident-bot/internal/incident"
	"github.com/SnakebiteEF2000/incident-bot/internal/testutil"
)

type silence struct {
	incident.Silence
	expired bool
}

type fakeAlertmanager struct {
	silences map[string]*silence
	count    int
	known    map[string]bool
}

func (f *fakeAlertmanager) Fingerprints(context.Context) (map[string]bool, error) {
	return f.known, nil
}

func (f *fakeAlertmanager) Silences(context.Context) (map[string]string, error) {
	states := map[string]string{}
	for id, s := range f.silences {
		states[id] = "active"
		if s.expired {
			states[id] = expired
		}
	}
	return states, nil
}

func (f *fakeAlertmanager) PutSilence(_ context.Context, s incident.Silence, _ time.Time) (string, error) {
	if f.silences[s.ID] == nil {
		f.count++
		s.ID = fmt.Sprintf("s%d", f.count)
	}
	f.silences[s.ID] = &silence{Silence: s}
	return s.ID, nil
}

func (f *fakeAlertmanager) ExpireSilence(_ context.Context, id string) error {
	if s := f.silences[id]; s != nil {
		s.expired = true
	}
	return nil
}

func (f *fakeAlertmanager) active() []*silence {
	var active []*silence
	for _, s := range f.silences {
		if !s.expired {
			active = append(active, s)
		}
	}
	return active
}

type fakeDiscord struct {
	down, offline bool
	updates       []Update
	notices       []string
	during        func() // runs while an update is being published
}

func (f *fakeDiscord) Ready() bool { return !f.offline }

func (f *fakeDiscord) Publish(_ context.Context, u Update) (Published, error) {
	if f.during != nil {
		f.during()
	}
	if f.down {
		return Published{MessageID: u.MessageID, ThreadID: u.ThreadID}, errors.New("Discord is down")
	}
	f.updates = append(f.updates, u)
	return Published{MessageID: 5, ThreadID: 6, Lines: len(u.Timeline), Pinged: u.Ping}, nil
}

func (f *fakeDiscord) PublishNotice(_ context.Context, _ uint64, c incident.Card) (uint64, error) {
	if f.down {
		return 0, errors.New("Discord is down")
	}
	f.notices = append(f.notices, c.Body)
	return 7, nil
}

type fakeStore struct{ fail bool }

func (f *fakeStore) Save(context.Context, []byte) error {
	if f.fail {
		return errors.New("disk full")
	}
	return nil
}

type fixture struct {
	*Bot
	t       *testing.T
	am      *fakeAlertmanager
	discord *fakeDiscord
	disk    *fakeStore
	time    time.Time
	alert   *incident.Alert
}

// setup returns a bot with one open incident, #1.
func setup(t *testing.T) *fixture {
	f := &fixture{
		t: t, am: &fakeAlertmanager{silences: map[string]*silence{}}, discord: &fakeDiscord{}, disk: &fakeStore{},
		time: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
	}
	f.Bot = New(testutil.Config(t), incident.NewState(), f.disk, f.am, f.discord)
	f.now = func() time.Time { return f.time }
	f.alert = testutil.Alert("LinkDown", "critical", f.time, "port", "1", "pod", "exporter-1")
	f.am.known = map[string]bool{f.alert.Fingerprint: true}
	f.ok(f.Receive(t.Context(), "network", []*incident.Alert{f.alert}, nil))
	return f
}

func (f *fixture) ok(err error) {
	f.t.Helper()
	if err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) do(a Action) error {
	_, err := f.Do(f.t.Context(), a, 1, "me")
	return err
}

func (f *fixture) resolve() {
	f.ok(f.Receive(f.t.Context(), "network", nil, []string{f.alert.Fingerprint}))
}

func (f *fixture) wantUserError(err error) {
	f.t.Helper()
	if _, ok := errors.AsType[UserError](err); !ok {
		f.t.Errorf("got %v, want an error for the user", err)
	}
}

func (f *fixture) wantActive(n int) {
	f.t.Helper()
	if got := len(f.am.active()); got != n {
		f.t.Errorf("%d active silences, want %d", got, n)
	}
}

func TestFailedPublishIsRetried(t *testing.T) {
	f := setup(t)
	f.discord.down = true
	f.publishChanges(t.Context())
	if s := f.Stats(); s.Unpublished != 1 || s.DiscordErrors != 1 {
		t.Errorf("%+v", s)
	}
	f.discord.down = false
	f.publishChanges(t.Context())
	f.publishChanges(t.Context())
	if len(f.discord.updates) != 1 || !f.discord.updates[0].Ping || len(f.discord.updates[0].Timeline) != 1 {
		t.Errorf("%+v", f.discord.updates)
	}
	if inc := f.state.Incidents[1]; inc.MessageID != 5 || inc.ThreadID != 6 || len(inc.Timeline) != 0 {
		t.Errorf("%+v", inc)
	}
}

func TestNothingIsLostWhileDiscordIsDisconnected(t *testing.T) {
	f := setup(t)
	f.discord.offline = true
	f.publishChanges(t.Context())
	f.discord.offline = false
	f.publishChanges(t.Context())
	if len(f.discord.updates) != 1 {
		t.Errorf("%d updates, want 1", len(f.discord.updates))
	}
}

func TestAlertsGetInWhileDiscordIsSlow(t *testing.T) {
	f := setup(t)
	other := testutil.Alert("Other", "critical", f.time)
	f.discord.during = func() {
		f.discord.during = nil
		f.ok(f.Receive(t.Context(), "network", []*incident.Alert{other}, nil)) // would hang if the lock were held
	}
	f.publishChanges(t.Context())
	f.publishChanges(t.Context())
	if n := len(f.discord.updates); n != 2 {
		t.Fatalf("%d updates, want 2", n)
	}
	if news := f.discord.updates[1].Timeline; !slices.Equal(news, []string{"🔴 Other summary"}) {
		t.Errorf("the second update says %v", news)
	}
}

func TestAWebhookThatCannotBeStoredFails(t *testing.T) {
	f := setup(t)
	f.disk.fail = true
	if err := f.Receive(t.Context(), "network", []*incident.Alert{testutil.Alert("B", "warning", f.time)}, nil); err == nil {
		t.Error("no error, so Alertmanager would not try again")
	}
}

func TestSilenceAndUnsilence(t *testing.T) {
	f := setup(t)
	f.ok(f.do(SilenceOneHour))
	f.wantActive(1)
	s := f.am.active()[0]
	if !s.EndsAt.Equal(f.time.Add(time.Hour)) || len(s.Matchers) != 3 {
		t.Errorf("%+v", s)
	}
	f.ok(f.do(SilenceFourHours)) // replaces the first one
	f.wantActive(1)
	f.ok(f.do(Unsilence))
	f.wantActive(0)
	f.wantUserError(f.do(Unsilence))
}

func TestUntilResolvedIsRenewedThenRemoved(t *testing.T) {
	f := setup(t)
	f.ok(f.do(SilenceResolved))
	f.time = f.time.Add(renewFor - 10*time.Minute)
	f.housekeep(t.Context())
	f.wantActive(1)
	if end := f.am.active()[0].EndsAt; !end.Equal(f.time.Add(renewFor)) {
		t.Errorf("ends at %v", end)
	}
	f.resolve()
	f.housekeep(t.Context())
	f.wantActive(0)
}

func TestUntilResolvedStillEndsOneDay(t *testing.T) {
	f := setup(t)
	f.ok(f.do(SilenceResolved))
	for range 8 * 24 {
		f.time = f.time.Add(time.Hour)
		f.housekeep(t.Context())
	}
	if s := f.Silences(); len(s) != 0 {
		t.Errorf("still silenced after 8 days: %+v", s)
	}
}

func TestSilencesAreRestoredAfterAlertmanagerLostThem(t *testing.T) {
	f := setup(t)
	f.ok(f.do(SilenceFourHours))
	_, err := f.StartMaintenance(t.Context(), time.Hour, "me", "upgrade")
	f.ok(err)
	clear(f.am.silences)
	f.time = f.time.Add(time.Minute)
	f.housekeep(t.Context())
	f.wantActive(2)
	if f.am.silences[f.Silences()[0].ID] == nil {
		t.Error("the bot does not know the new ID")
	}
}

func TestSilenceRemovedInAlertmanagerIsNotRestored(t *testing.T) {
	f := setup(t)
	f.ok(f.do(SilenceResolved))
	f.ok(f.am.ExpireSilence(t.Context(), f.Silences()[0].ID))
	f.housekeep(t.Context())
	f.wantActive(0)
	if len(f.Silences()) != 0 {
		t.Error("still listed")
	}
}

func TestMaintenanceSilencesWarningsOnlyAndEndsByItself(t *testing.T) {
	f := setup(t)
	_, err := f.StartMaintenance(t.Context(), time.Hour, "me", "upgrade")
	f.ok(err)
	want := []incident.Matcher{{Name: "severity", Value: "warning", IsEqual: true}}
	if got := f.am.active()[0].Matchers; !slices.Equal(got, want) {
		t.Errorf("silences %+v", got)
	}
	f.time = f.time.Add(time.Hour)
	f.housekeep(t.Context())
	if f.state.Maintenance != nil || len(f.discord.notices) != 2 {
		t.Errorf("maintenance %+v, notices %q", f.state.Maintenance, f.discord.notices)
	}
}

func TestMaintenanceCanBeExtendedButIsCapped(t *testing.T) {
	f := setup(t)
	for _, length := range []time.Duration{time.Hour, 2 * time.Hour} {
		_, err := f.StartMaintenance(t.Context(), length, "me", "")
		f.ok(err)
	}
	f.wantActive(1)
	_, err := f.StartMaintenance(t.Context(), 5*time.Hour, "me", "")
	f.wantUserError(err)
}

func TestMaintenanceWorksWithoutDiscord(t *testing.T) {
	f := setup(t)
	f.discord.down = true
	_, err := f.StartMaintenance(t.Context(), time.Hour, "me", "")
	f.ok(err)
	f.wantActive(1)
	_, err = f.EndMaintenance(t.Context(), "me")
	f.ok(err)
	f.wantActive(0)
	_, err = f.EndMaintenance(t.Context(), "me")
	f.wantUserError(err)
}

func TestResolvedIncidentsTakeNoActions(t *testing.T) {
	f := setup(t)
	f.resolve()
	for _, a := range []Action{Acknowledge, SilenceOneHour, SilenceResolved, Unsilence, "nonsense"} {
		f.wantUserError(f.do(a))
	}
}

func TestSilenceByNameIsCapped(t *testing.T) {
	f := setup(t)
	_, err := f.SilenceAlert(t.Context(), "LinkDown", 8*24*time.Hour, "me", "")
	f.wantUserError(err)
	_, err = f.SilenceAlert(t.Context(), "LinkDown", time.Hour, "me", "")
	f.ok(err)
	f.wantActive(1)
	_, err = f.RemoveSilence(t.Context(), f.Silences()[0].ID)
	f.ok(err)
	f.wantActive(0)
}

func TestButtonsFollowTheIncident(t *testing.T) {
	f := setup(t)
	check := func(want ...Action) {
		t.Helper()
		if got := f.actions(f.state.Incidents[1]); !slices.Equal(got, want) {
			t.Errorf("%v, want %v", got, want)
		}
	}
	check(Acknowledge, SilenceOneHour, SilenceFourHours, SilenceResolved)
	f.ok(f.do(Acknowledge))
	f.ok(f.do(SilenceOneHour))
	check(Unsilence)
	f.resolve()
	check()
}

// Only useful with -race.
func TestConcurrentUse(t *testing.T) {
	f := setup(t)
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			a := testutil.Alert(fmt.Sprint("A", i), "warning", f.time)
			_ = f.Receive(t.Context(), "network", []*incident.Alert{a}, nil)
			_ = f.do(Acknowledge)
			f.Stats()
			f.Incidents()
			f.FiringNames()
		})
	}
	for range 5 {
		f.publishChanges(t.Context())
	}
	wg.Wait()
}
