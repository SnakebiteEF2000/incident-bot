package incident_test

import (
	"encoding/json"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	. "github.com/SnakebiteEF2000/incident-bot/internal/incident" //nolint:revive // the test is about nothing else
	"github.com/SnakebiteEF2000/incident-bot/internal/testutil"
)

var start = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

func at(seconds int) time.Time { return start.Add(time.Duration(seconds) * time.Second) }

func warning(name string, labels ...string) *Alert {
	return testutil.Alert(name, "warning", start, labels...)
}

func criticalAlert(name string) *Alert { return testutil.Alert(name, "critical", start) }

type fixture struct {
	*Engine
	t     *testing.T
	state *State
}

func setup(t *testing.T) fixture {
	state := NewState()
	return fixture{NewEngine(testutil.Config(t), state), t, state}
}

func (f fixture) fire(area string, seconds int, alerts ...*Alert) {
	f.Apply(area, alerts, nil, at(seconds))
}

func (f fixture) resolve(seconds int, alerts ...*Alert) {
	var ended []string
	for _, a := range alerts {
		ended = append(ended, a.Fingerprint)
	}
	f.Apply("network", nil, ended, at(seconds))
}

func (f fixture) wantOpen(want ...int) {
	f.t.Helper()
	var got []int
	for _, i := range f.OpenIncidents() {
		got = append(got, i.ID)
	}
	if !slices.Equal(got, want) {
		f.t.Errorf("open incidents: %v, want %v", got, want)
	}
}

func seen(i *Incident) { i.Dirty, i.Ping, i.Timeline = false, false, nil }

func TestSameAreaWithinTheWindowIsOneIncident(t *testing.T) {
	f := setup(t)
	f.fire("network", 0, warning("A"))
	f.fire("network", 599, warning("B"))
	f.fire("network", 1300, warning("C"))
	f.wantOpen(2, 1)
	if n := len(f.state.Incidents[1].Alerts); n != 2 {
		t.Errorf("%d alerts in the first incident, want 2", n)
	}
}

func TestAreasStayApartWithoutACause(t *testing.T) {
	f := setup(t)
	f.fire("network", 0, warning("A"))
	f.fire("storage", 10, warning("B"))
	f.wantOpen(2, 1)
}

func TestSideEffectsJoinTheirCauseEvenLate(t *testing.T) {
	f := setup(t)
	f.fire("cluster", 0, warning("NodeRestarting"))
	f.fire("storage", 1500, warning("VolumeDegraded"))
	f.fire("network", 1500, warning("LinkDown"))
	f.wantOpen(2, 1)
	if f.state.Incidents[2].Area != "network" {
		t.Error("the volume did not join the node's incident")
	}
}

func TestCauseCanArriveAfterItsSideEffects(t *testing.T) {
	f := setup(t)
	f.fire("storage", 0, warning("VolumeDegraded"))
	f.fire("cluster", 60, testutil.Alert("NodeRestarting", "warning", at(60)))
	f.wantOpen(1)
	if lead := f.Lead(f.state.Incidents[1]).Name; lead != "NodeRestarting" {
		t.Errorf("named after %s", lead)
	}
}

func TestStandaloneAlertsAttractNothing(t *testing.T) {
	f := setup(t)
	f.fire("network", 0, warning("ApOffline", "notify", "daily"))
	f.fire("network", 10, warning("LinkDown"))
	f.wantOpen(2, 1)
}

func TestRepeatedNotificationChangesNothing(t *testing.T) {
	f := setup(t)
	f.fire("network", 0, warning("A"))
	seen(f.state.Incidents[1])
	f.fire("network", 5000, warning("A"))
	f.wantOpen(1)
	if i := f.state.Incidents[1]; i.Dirty || i.Timeline != nil {
		t.Errorf("changed: %+v", i)
	}
}

func TestResolvesOnlyWhenEverythingIs(t *testing.T) {
	f := setup(t)
	a, b := warning("A"), warning("B")
	f.fire("network", 0, a, b)
	f.resolve(60, a)
	f.wantOpen(1)
	f.resolve(120, a, b)
	f.wantOpen()
	if !f.state.Incidents[1].ResolvedAt.Equal(at(120)) {
		t.Error("wrong time")
	}
}

func TestFlappingReopensButALaterReturnIsNew(t *testing.T) {
	f := setup(t)
	f.fire("network", 0, warning("A"))
	f.resolve(60, warning("A"))
	f.fire("network", 300, warning("A"))
	f.wantOpen(1)
	f.resolve(400, warning("A"))
	f.fire("network", 5000, warning("A"))
	f.wantOpen(2)
}

func TestNewPodNameIsTheSameProblem(t *testing.T) {
	f := setup(t)
	f.fire("network", 0, warning("A", "pod", "x-1"))
	seen(f.state.Incidents[1])
	f.fire("network", 5000, warning("A", "pod", "x-2"))
	f.resolve(5010, warning("A", "pod", "x-1"))
	f.wantOpen(1)
	if news := f.state.Incidents[1].Timeline; news != nil {
		t.Errorf("reported as news: %v", news)
	}
}

func TestCriticalPingsOnceAndUndoesAnAcknowledgement(t *testing.T) {
	f := setup(t)
	f.fire("network", 0, warning("A"))
	i := f.state.Incidents[1]
	if i.Ping {
		t.Error("a warning pings")
	}
	i.AckedBy = "someone"
	f.fire("network", 60, criticalAlert("B"))
	if !i.Ping || i.AckedBy != "" {
		t.Errorf("ping %v, acknowledged by %q", i.Ping, i.AckedBy)
	}
	i.Ping = false
	f.fire("network", 120, criticalAlert("C"))
	if i.Ping {
		t.Error("pings again")
	}
}

func TestAlertThatAlertmanagerForgotEndsAfterAGracePeriod(t *testing.T) {
	f := setup(t)
	a := warning("A")
	grace := int(MissingGrace.Seconds())
	f.fire("network", 0, a)
	f.Tick(at(60), map[string]bool{})
	f.Tick(at(60+2*grace), nil)                                  // not reachable: proves nothing
	f.Tick(at(61+2*grace), map[string]bool{a.Fingerprint: true}) // back after its restart
	f.Tick(at(1000), map[string]bool{})
	f.Tick(at(1000+grace-1), map[string]bool{})
	f.wantOpen(1)
	f.Tick(at(1000+grace), map[string]bool{})
	f.wantOpen()
}

func TestRemindersStopWhenAcknowledged(t *testing.T) {
	f := setup(t)
	f.fire("network", 0, criticalAlert("A"))
	i := f.state.Incidents[1]
	seen(i)
	f.Tick(at(4*3600), nil)
	if !i.Ping || len(i.Timeline) != 1 {
		t.Errorf("no reminder: %+v", i)
	}
	seen(i)
	i.AckedBy = "me"
	f.Tick(at(8*3600), nil)
	if i.Ping || i.Timeline != nil {
		t.Errorf("reminder after acknowledging: %+v", i)
	}
}

func TestOldIncidentsAreForgottenOncePublished(t *testing.T) {
	f := setup(t)
	f.fire("network", 0, warning("A"))
	f.resolve(10, warning("A"))
	f.Tick(at(2*86400), nil)
	if len(f.state.Incidents) != 1 {
		t.Error("forgotten before Discord showed the end")
	}
	seen(f.state.Incidents[1])
	f.Tick(at(2*86400), nil)
	if len(f.state.Incidents) != 0 {
		t.Error("kept forever")
	}
}

func TestSilenceCoversExactlyWhatFires(t *testing.T) {
	f := setup(t)
	f.fire("network", 0, warning("ApOffline", "name", "ap.1", "pod", "x"), warning("ApOffline", "name", "ap-2", "pod", "x"))
	sets := f.Matchers(f.state.Incidents[1])
	if len(sets) != 1 {
		t.Fatalf("%d sets, want 1", len(sets))
	}
	var names []string
	for _, m := range sets[0] {
		names = append(names, m.Name)
		if m.Name != "name" {
			continue
		}
		pattern := regexp.MustCompile("^(?:" + m.Value + ")$") // as Alertmanager does
		if !m.IsRegex || !pattern.MatchString("ap.1") || !pattern.MatchString("ap-2") || pattern.MatchString("apX1") {
			t.Errorf("wrong pattern: %+v", m)
		}
	}
	if !slices.Equal(names, []string{"alertname", "name", "severity"}) {
		t.Errorf("matches on %v", names)
	}
}

func TestStateSurvivesJSON(t *testing.T) {
	f := setup(t)
	f.fire("network", 5, criticalAlert("A"))
	encoded, err := json.Marshal(f.state)
	if err != nil {
		t.Fatal(err)
	}
	restored := NewState()
	if err := json.Unmarshal(encoded, restored); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(restored, f.state) {
		t.Errorf("got %+v, want %+v", restored, f.state)
	}
}

func TestCardFollowsTheIncident(t *testing.T) {
	f := setup(t)
	f.fire("network", 0, warning("A"), criticalAlert("B"))
	i := f.state.Incidents[1]
	if c := f.Card(i); c.Title != "🔴 CRITICAL Network: B summary (+1 more)" || c.Color != Red {
		t.Errorf("%+v", c)
	}
	f.resolve(3700, criticalAlert("B"))
	if c := f.Card(i); c.Title != "🟠 Network: A summary" || !strings.Contains(c.Body, "1 already resolved") {
		t.Errorf("%+v", c)
	}
	f.resolve(3700, warning("A"))
	if c := f.Card(i); !strings.HasPrefix(c.Title, "✅ Network") || !strings.Contains(c.Body, "after 1 h 1 min") {
		t.Errorf("%+v", c)
	}
}

func TestCardFitsDiscord(t *testing.T) {
	f := setup(t)
	var alerts []*Alert
	for i := range 60 {
		a := warning("A", "n", string(rune('A'+i)))
		a.Summary, a.Description = strings.Repeat("ä", 500), strings.Repeat("ä", 500)
		alerts = append(alerts, a)
	}
	f.fire("network", 0, alerts...)
	c := f.Card(f.state.Incidents[1])
	title, all := len([]rune(c.Title)), len([]rune(c.Title+c.Body+c.Footer))
	if title > 256 || all > 6000 {
		t.Errorf("title %d, all %d", title, all)
	}
}

func TestFormatDuration(t *testing.T) {
	for seconds, want := range map[int]string{5: "under 1 min", 60: "1 min", 3660: "1 h 1 min", 90000: "1 d 1 h"} {
		if got := FormatDuration(time.Duration(seconds) * time.Second); got != want {
			t.Errorf("%d s: %q, want %q", seconds, got, want)
		}
	}
}
