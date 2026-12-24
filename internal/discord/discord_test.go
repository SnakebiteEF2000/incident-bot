package discord

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"

	"github.com/SnakebiteEF2000/incident-bot/internal/alertmanager"
	core "github.com/SnakebiteEF2000/incident-bot/internal/bot"
	"github.com/SnakebiteEF2000/incident-bot/internal/config"
	"github.com/SnakebiteEF2000/incident-bot/internal/incident"
	"github.com/SnakebiteEF2000/incident-bot/internal/store"
	"github.com/SnakebiteEF2000/incident-bot/internal/testutil"
)

const testToken = "OTk.test.token" //nolint:gosec // not a real one; the first part is the application ID, 99

type call struct {
	path string // method and path, without the API version
	body string
}

// server answers like Discord's REST API and remembers the calls.
type server struct {
	mu    sync.Mutex
	calls []call
	gone  string // paths that contain this do not exist
	code  int    // Discord's error code for them
}

func (s *server) RoundTrip(r *http.Request) (*http.Response, error) {
	var body []byte
	if r.Body != nil {
		body, _ = io.ReadAll(r.Body)
	}
	path := r.Method + regexp.MustCompile(`^/api/v\d+`).ReplaceAllString(r.URL.Path, " ")
	path = strings.Replace(path, "  ", " ", 1)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, call{path, string(body)})
	w := httptest.NewRecorder()
	w.Header().Set("Content-Type", "application/json")
	switch {
	case s.gone != "" && strings.Contains(path, s.gone):
		w.WriteHeader(http.StatusNotFound)
		_, _ = fmt.Fprintf(w, `{"code": %d, "message": "gone"}`, s.code)
	case strings.HasSuffix(path, "/threads"):
		_, _ = fmt.Fprint(w, `{"id": "300", "type": 11, "guild_id": "1", "name": "x"}`)
	case strings.HasSuffix(path, "/commands"):
		_, _ = fmt.Fprint(w, `[]`)
	default:
		_, _ = fmt.Fprint(w, `{"id": "200", "channel_id": "2", "author": {"id": "99"}}`)
	}
	return w.Result(), nil
}

func (s *server) take() []call {
	s.mu.Lock()
	defer s.mu.Unlock()
	calls := s.calls
	s.calls = nil
	return calls
}

func setup(t *testing.T) (*Discord, *server) {
	t.Helper()
	s := &server{}
	d, err := New(testToken, testutil.Config(t),
		bot.WithRestClientConfigOpts(rest.WithHTTPClient(&http.Client{Transport: s})))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close(t.Context()) })
	s.take() // the library asks for the gateway's address
	return d, s
}

func update(lines ...string) core.Update {
	return core.Update{
		IncidentID: 1, ThreadName: "#1 A", Card: incident.Card{Title: "A", Body: "b", Footer: "c", Color: incident.Red},
		Actions: []core.Action{core.Acknowledge, core.SilenceOneHour}, Timeline: lines,
	}
}

func paths(calls []call) []string {
	var all []string
	for _, c := range calls {
		all = append(all, c.path)
	}
	return all
}

func content(t *testing.T, c call) string {
	t.Helper()
	var m struct {
		Content string `json:"content"`
	}
	if err := json.Unmarshal([]byte(c.body), &m); err != nil {
		t.Fatal(err)
	}
	return m.Content
}

func TestOneMessageOneThreadThenEdits(t *testing.T) {
	d, s := setup(t)
	done, err := d.Publish(t.Context(), update("news"))
	if err != nil {
		t.Fatal(err)
	}
	if want := (core.Published{MessageID: 200, ThreadID: 300, Lines: 1}); done != want {
		t.Errorf("%+v", done)
	}
	calls := s.take()
	want := []string{"POST /channels/2/messages", "POST /channels/2/messages/200/threads", "POST /channels/300/messages"}
	if got := paths(calls); !slices.Equal(got, want) {
		t.Fatalf("%q", got)
	}
	for _, part := range []string{`"custom_id":"incident:1:ack"`, `"custom_id":"incident:1:1h"`, `"parse":[]`} {
		if !strings.Contains(calls[0].body, part) {
			t.Errorf("%s is missing in %s", part, calls[0].body)
		}
	}

	u := update()
	u.MessageID, u.ThreadID, u.Actions = 200, 300, nil
	if _, err := d.Publish(t.Context(), u); err != nil {
		t.Fatal(err)
	}
	calls = s.take()
	if got := paths(calls); !slices.Equal(got, []string{"PATCH /channels/2/messages/200"}) {
		t.Fatalf("%q", got)
	}
	if !strings.Contains(calls[0].body, `"components":[]`) {
		t.Errorf("the buttons stay on a resolved incident: %s", calls[0].body)
	}
}

func TestMentionsOnce(t *testing.T) {
	d, s := setup(t)
	u := update("news")
	u.Ping = true
	done, err := d.Publish(t.Context(), u)
	if err != nil || !done.Pinged {
		t.Fatalf("%+v, %v", done, err)
	}
	calls := s.take()
	if content(t, calls[0]) != "<@42>" || content(t, calls[2]) != "news" {
		t.Errorf("%+v", calls)
	}

	u.MessageID, u.ThreadID = 200, 300 // an edit notifies nobody, so this one goes to the thread
	if _, err := d.Publish(t.Context(), u); err != nil {
		t.Fatal(err)
	}
	if calls = s.take(); content(t, calls[1]) != "<@42>\nnews" {
		t.Errorf("%+v", calls)
	}
}

func TestDeletedMessageIsPostedAgain(t *testing.T) {
	d, s := setup(t)
	s.gone, s.code = "messages/111", 10008
	u := update("news")
	u.MessageID, u.ThreadID = 111, 111
	done, err := d.Publish(t.Context(), u)
	if err != nil || done.MessageID != 200 || done.ThreadID != 300 {
		t.Errorf("%+v, %v", done, err)
	}
}

func TestDeletedThreadDoesNotBlockTheIncident(t *testing.T) {
	d, s := setup(t)
	s.gone, s.code = "channels/300/", 10003
	u := update("news")
	u.MessageID, u.ThreadID = 200, 300
	if done, err := d.Publish(t.Context(), u); err != nil || done.Lines != 1 {
		t.Errorf("%+v, %v", done, err)
	}
}

func TestOtherErrorsAreReported(t *testing.T) {
	d, s := setup(t)
	s.gone, s.code = "channels/300/", 50001 // missing access
	done, err := d.Publish(t.Context(), update("news"))
	if err == nil || done.MessageID != 200 || done.ThreadID != 300 || done.Lines != 0 {
		t.Errorf("%+v, %v", done, err)
	}
}

func TestLongTimelineIsSentCompletely(t *testing.T) {
	var lines []string
	for i := range 25 {
		lines = append(lines, fmt.Sprintf("%d ", i)+strings.Repeat("ä", 490))
	}
	for mentions := "<@42>"; len(lines) > 0; mentions = "" {
		text, n := nextBatch(lines, mentions)
		if size := len([]rune(text)); size > maxMessage || !strings.HasSuffix(text, lines[n-1]) {
			t.Fatalf("%d characters, %d lines", size, n)
		}
		lines = lines[n:]
	}
	if text, n := nextBatch([]string{strings.Repeat("x", 3000)}, ""); n != 1 || len([]rune(text)) != maxMessage {
		t.Errorf("a line that is too long: %d", n)
	}
}

// press delivers a button press as Discord would, and returns what the user gets to see.
func press(t *testing.T, d *Discord, s *server, user, guild, button string) string {
	t.Helper()
	raw := fmt.Sprintf(`{"id": "1", "application_id": "99", "type": 3, "token": "tok", "version": 1, "guild_id": %q,
		"channel": {"id": "2", "type": 0}, "member": {"user": {"id": %q, "username": "u"}, "nick": "Me", "permissions": "0"},
		"message": {"id": "200", "channel_id": "2", "author": {"id": "99"}},
		"data": {"component_type": 2, "custom_id": %q}}`, guild, user, button)
	parsed, err := discord.UnmarshalInteraction([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	first := make(chan string, 1)
	d.onButton(&events.ComponentInteractionCreate{
		GenericEvent:         events.NewGenericEvent(d.client, 0, 0),
		ComponentInteraction: parsed.(discord.ComponentInteraction),
		Respond: func(_ discord.InteractionResponseType, data discord.InteractionResponseData, _ ...rest.RequestOpt) error {
			m, _ := data.(discord.MessageCreate)
			if !m.Flags.Has(discord.MessageFlagEphemeral) {
				t.Error("everyone can see the answer")
			}
			first <- m.Content
			return nil
		},
	})
	if text := <-first; text != "" {
		return text
	}
	for range 200 {
		for _, c := range s.take() {
			if strings.HasPrefix(c.path, "PATCH /webhooks/99/tok/") {
				return content(t, c)
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("no answer")
	return ""
}

func TestButtonsOnlyForTheAllowedUserInTheRightServer(t *testing.T) {
	d, s := setup(t)
	am := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(am.Close)
	d.core = core.New(testutil.Config(t), incident.NewState(), store.File(t.TempDir()+"/state.json"), alertmanager.New(am.URL), d)
	alert := testutil.Alert("A", "warning", time.Now())
	if err := d.core.Receive(t.Context(), "network", []*incident.Alert{alert}, nil); err != nil {
		t.Fatal(err)
	}

	for _, who := range [][2]string{{"43", "1"}, {"42", "9"}} {
		if got := press(t, d, s, who[0], who[1], "incident:1:ack"); got != "You are not allowed to use this bot." {
			t.Errorf("user %s in server %s: %q", who[0], who[1], got)
		}
	}
	if got := press(t, d, s, "42", "1", "incident:1:ack"); !strings.HasPrefix(got, "Acknowledged #1") {
		t.Errorf("%q", got)
	}
	if got := press(t, d, s, "42", "1", "incident:7:ack"); !strings.HasPrefix(got, "⚠️ Incident #7") {
		t.Errorf("%q", got)
	}
	if got := press(t, d, s, "42", "1", "incident:1:1h"); !strings.HasPrefix(got, "❌") { // Alertmanager answers 404
		t.Errorf("%q", got)
	}
}

func TestCommandsAreValidForDiscord(t *testing.T) {
	c := testutil.Config(t)
	if n := len(commands(c)); n != 6 {
		t.Errorf("%d commands without AI and checks", n)
	}
	c.AI.DailyLimitUSD, c.Status.Checks = 1, []config.Check{{}}
	encoded, err := json.Marshal(commands(c))
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"incidents", "silence", "unsilence", "maintenance", "start", "end", "history", "status", "ask", "cost", "ai", "on", "off"} {
		if !strings.Contains(string(encoded), `"name":"`+name+`"`) {
			t.Errorf("%s is missing", name)
		}
	}
	for _, m := range regexp.MustCompile(`"description":"([^"]*)"`).FindAllStringSubmatch(string(encoded), -1) {
		if n := len(m[1]); n < 1 || n > 100 {
			t.Errorf("description of %d characters: %q", n, m[1])
		}
	}
}

type fakeAnalyst struct{ prompts chan string }

func (f fakeAnalyst) Ask(_ context.Context, prompt string, _ float64) (string, float64, error) {
	f.prompts <- prompt
	return "see https://example.com", 0.1, nil
}

func TestQuestionsInTheThread(t *testing.T) {
	d, s := setup(t)
	c := testutil.Config(t)
	c.AI.DailyLimitUSD = 1
	d.core = core.New(c, incident.NewState(), store.File(t.TempDir()+"/state.json"), alertmanager.New("http://127.0.0.1:1"), d)
	analyst := fakeAnalyst{make(chan string, 1)}
	d.core.UseAI(analyst)

	say := func(user, channel uint64, isBot bool, text string) {
		d.onMessage(&events.GuildMessageCreate{GenericGuildMessage: &events.GenericGuildMessage{
			GenericEvent: events.NewGenericEvent(d.client, 0, 0), GuildID: 1, ChannelID: snowflake.ID(channel),
			Message: discord.Message{ID: 7, ChannelID: snowflake.ID(channel), Content: text, Author: discord.User{ID: snowflake.ID(user), Bot: isBot}},
		}})
	}
	say(43, 2, false, "<@99> why?") // someone else
	say(42, 5, false, "<@99> why?") // another channel
	say(42, 2, false, "why?")       // not to the bot
	say(42, 2, true, "<@99> why?")  // a bot
	time.Sleep(50 * time.Millisecond)
	if calls := s.take(); len(calls) != 0 {
		t.Fatalf("%q", paths(calls))
	}

	say(42, 2, false, "<@99> why?")
	if prompt := <-analyst.prompts; !strings.HasSuffix(prompt, "Question: why?") {
		t.Errorf("%s", prompt)
	}
	var calls []call
	for range 200 {
		if calls = append(calls, s.take()...); len(calls) == 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := paths(calls); !slices.Equal(got, []string{"POST /channels/2/messages", "PATCH /channels/2/messages/200"}) {
		t.Fatalf("%q", got)
	}
	if got := content(t, calls[1]); got != "🤖 see https://example.com" || !strings.Contains(calls[1].body, `"flags":4`) {
		t.Errorf("%s", calls[1].body)
	}
}

func TestQuestionDialogIsValidForDiscord(t *testing.T) {
	m := questionDialog(123456)
	if len(m.Title) > 45 {
		t.Errorf("the title has %d characters", len(m.Title))
	}
	if id, action, ok := parseButtonID(m.CustomID); !ok || id != 123456 || action != core.AskAI {
		t.Errorf("%s", m.CustomID)
	}
}

// command delivers a slash command as Discord would, and returns the answer and whether only the user sees it.
func command(t *testing.T, d *Discord, s *server, channel, data string) (answer string, private bool) {
	t.Helper()
	raw := fmt.Sprintf(`{"id": "1", "application_id": "99", "type": 2, "token": "tok", "version": 1, "guild_id": "1",
		"channel": {"id": %q, "type": 0}, "member": {"user": {"id": "42", "username": "u"}, "nick": "Me", "permissions": "0"},
		"data": {"id": "5", "type": 1, %s}}`, channel, data)
	parsed, err := discord.UnmarshalInteraction([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	first := make(chan bool, 1)
	d.onCommand(&events.ApplicationCommandInteractionCreate{
		GenericEvent:                  events.NewGenericEvent(d.client, 0, 0),
		ApplicationCommandInteraction: parsed.(discord.ApplicationCommandInteraction),
		Respond: func(_ discord.InteractionResponseType, data discord.InteractionResponseData, _ ...rest.RequestOpt) error {
			m, _ := data.(discord.MessageCreate)
			first <- m.Flags.Has(discord.MessageFlagEphemeral)
			return nil
		},
	})
	private = <-first
	for range 200 {
		for _, c := range s.take() {
			if strings.HasPrefix(c.path, "PATCH /webhooks/99/tok/") {
				return content(t, c), private
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("no answer")
	return "", false
}

func TestCommands(t *testing.T) {
	d, s := setup(t)
	c := testutil.Config(t)
	c.AI.DailyLimitUSD = 1
	d.core = core.New(c, incident.NewState(), store.File(t.TempDir()+"/state.json"), alertmanager.New("http://127.0.0.1:1"), d)
	d.core.UseAI(fakeAnalyst{make(chan string, 9)})
	if err := d.core.Receive(t.Context(), "network", []*incident.Alert{testutil.Alert("LinkDown", "critical", time.Now())}, nil); err != nil {
		t.Fatal(err)
	}
	question := `"name": "ask", "options": [{"name": "question", "type": 3, "value": "why?"}]`
	for _, test := range []struct {
		channel, data, want string
		private             bool
	}{
		{"2", `"name": "history"`, "**Last 7 days:** 1 incident, 1 critical, 1 still open", true},
		{"2", `"name": "history", "options": [{"name": "days", "type": 4, "value": 30}]`, "**Last 30 days:** 1 incident", true},
		{"2", `"name": "status"`, "🔴 1 open incident, 1 critical", true},
		{"2", question, "❓ **Me:** why?\n🤖 see https://example.com", false},
		{"8", question, "❓ **Me:** why?", true},
		{"2", `"name": "cost"`, "**Today:** 0.20 USD for 0 summaries and 2 questions, 10.0 cents each\n0.80 of 1.00 USD left", true},
		{"2", `"name": "ai", "options": [{"name": "off", "type": 1}]`, "Automatic summaries are off", true},
		{"2", `"name": "cost"`, "**Today:** 0.20 USD", true},
		{"2", `"name": "ai", "options": [{"name": "on", "type": 1}]`, "Automatic summaries are on", true},
	} {
		got, private := command(t, d, s, test.channel, test.data)
		if !strings.HasPrefix(got, test.want) || private != test.private {
			t.Errorf("%s: %q, private %t", test.data, got, private)
		}
	}
}

func TestHelpListsEveryCommand(t *testing.T) {
	c := testutil.Config(t)
	if got := helpText(commands(c), false); strings.Contains(got, "/ask") || strings.Contains(got, "🤖") {
		t.Errorf("mentions the AI, which is off: %s", got)
	}
	c.AI.DailyLimitUSD, c.Status.Checks = 1, []config.Check{{}}
	got := helpText(commands(c), true)
	for _, want := range []string{
		"`/help` ", "`/incidents` ", "`/silence <alert> <length> [reason]` ", "`/unsilence [silence]` ", "`/maintenance start <length> [reason]` ",
		"`/maintenance end` ", "`/history [days]` ", "`/status` ", "`/ask <question>` ", "`/cost` ", "`/ai on` ", "`/ai off` ", "🤖",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("%s is missing", want)
		}
	}
	if n := len([]rune(got)); n > maxMessage {
		t.Errorf("%d characters are too long for a message", n)
	}
	t.Log("\n" + got)
}

func TestReports(t *testing.T) {
	d, _ := setup(t)
	now := time.Unix(1_800_000_000, 0)
	past := func(id int, title string, critical bool, hoursAgo, minutes int, alerts ...string) incident.Past {
		opened := now.Add(-time.Duration(hoursAgo) * time.Hour)
		p := incident.Past{ID: id, Title: title, Critical: critical, OpenedAt: opened, Alerts: alerts, MessageID: uint64(id)} //nolint:gosec // small
		if minutes > 0 {
			p.ResolvedAt = opened.Add(time.Duration(minutes) * time.Minute)
		}
		return p
	}
	got := d.historyText(core.History{Incidents: []incident.Past{
		past(3, "Disk full", false, 1, 0, "Disk"), past(2, "Link down", true, 30, 90, "Link", "Ping"), past(1, "Ping loss", false, 40, 30, "Ping"),
	}, RecordedSince: now.Add(-48 * time.Hour)}, 7*day, now)
	want := "**Last 7 days:** 3 incidents, 1 critical, 1 still open\n" +
		"They lasted 1 h on average, the longest 1 h 30 min ([#2](https://discord.com/channels/1/2/2))\n" +
		"Recorded since <t:1799827200:D>\n\n" +
		"**Most frequent alerts**\n`Ping` in 2 incidents\n`Disk` in 1 incident\n`Link` in 1 incident\n\n" +
		"**Latest**\n🟠 [#3](https://discord.com/channels/1/2/3) Disk full · <t:1799996400:R>, still open\n" +
		"🔴 [#2](https://discord.com/channels/1/2/2) Link down · <t:1799892000:R>, lasted 1 h 30 min\n" +
		"🟠 [#1](https://discord.com/channels/1/2/1) Ping loss · <t:1799856000:R>, lasted 30 min"
	if got != want {
		t.Errorf("%s", got)
	}
	if got := d.historyText(core.History{RecordedSince: now.AddDate(-1, 0, 0)}, 7*day, now); got != "**Last 7 days:** 0 incidents, 0 critical, 0 still open" {
		t.Errorf("%s", got)
	}

	got = statusText(core.Status{Checks: []core.CheckResult{
		{Name: "Internet", State: core.CheckOK, Text: "fine"}, {Name: "Nodes", State: core.CheckBad, Text: "2 of 3"}, {Name: "NAS", Text: "no data"},
	}, Warning: 2, Silences: 1, MaintenanceUntil: now})
	want = "🟢 **Internet:** fine\n🔴 **Nodes:** 2 of 3\n⚪ **NAS:** no data\n\n🟠 2 open incidents\n🔕 1 silence\n🛠️ Maintenance until <t:1800000000:t>"
	if got != want {
		t.Errorf("%s", got)
	}

	got = costText(core.Costs{LimitUSD: 1, Today: incident.Spent{USD: 1.04, Summaries: 1}, Resets: now, RecordedSince: now.AddDate(-1, 0, 0), KeyExpires: now.Add(3 * day), Paused: true})
	for _, part := range []string{"for 1 summary and 0 questions, 104.0 cents each\n0.00 of 1.00 USD left", "⏸️", "⚠️ The API key expires on"} {
		if !strings.Contains(got, part) {
			t.Errorf("%q is missing in %s", part, got)
		}
	}
	if strings.Contains(got, "Recorded") {
		t.Errorf("%s", got)
	}
}
