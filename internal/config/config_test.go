package config

import (
	"strings"
	"testing"
	"time"
)

const minimal = `
discord: {guild_id: 1, channel_id: 2, allowed_users: [42]}
alertmanager: {url: "http://alertmanager:9093/"}
`

func TestExampleIsValid(t *testing.T) {
	c, err := Load("../../examples/config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Discord.AllowedUsers) == 0 || c.Area("network").URL == "" {
		t.Errorf("incomplete: %+v", c)
	}
}

func TestDefaults(t *testing.T) {
	c, err := Parse(strings.NewReader(minimal))
	if err != nil {
		t.Fatal(err)
	}
	if c.Alertmanager.URL != "http://alertmanager:9093" || time.Duration(c.Silences.Max) != 7*24*time.Hour {
		t.Errorf("unexpected: %+v", c)
	}
	if c.Area("unknown").Title != "unknown" {
		t.Error("an area that is not configured has no title")
	}
}

func TestMistakesAreReported(t *testing.T) {
	for _, bad := range []string{
		"", "discord: {guild_id: 1}", minimal + "correlatoin: {}", minimal + "silences: {maximum: 1d}",
		minimal + "silences: {max: soon}", strings.Replace(minimal, "[42]", "[]", 1),
	} {
		if _, err := Parse(strings.NewReader(bad)); err == nil {
			t.Errorf("accepted: %q", bad)
		}
	}
}

func TestParseDuration(t *testing.T) {
	for text, want := range map[string]time.Duration{"1h30m": 90 * time.Minute, "2D": 48 * time.Hour, "45m": 45 * time.Minute} {
		if got, err := ParseDuration(text); err != nil || got != want {
			t.Errorf("%q: %v, %v", text, got, err)
		}
	}
	for _, bad := range []string{"", "0m", "5", "-1h", "1h 30", "9999999999d"} {
		if got, err := ParseDuration(bad); err == nil {
			t.Errorf("accepted %q as %v", bad, got)
		}
	}
}

func TestSecret(t *testing.T) {
	t.Setenv("X", " a\n")
	if got, err := Secret("X"); err != nil || got != "a" {
		t.Errorf("%q, %v", got, err)
	}
	t.Setenv("X_FILE", "/does/not/exist")
	if _, err := Secret("X"); err == nil {
		t.Error("a missing file is not an error")
	}
}

func TestStatusChecks(t *testing.T) {
	base := `
discord: {guild_id: 1, channel_id: 2, allowed_users: [42]}
alertmanager: {url: "http://a"}
`
	c, err := Parse(strings.NewReader(base + `
ai: {metrics_url: "http://m", key_expires: 2027-01-23}
status: {checks: [{name: Nodes, query: up, min: 0, text: "{value} up"}]}`))
	if err != nil || c.Status.MetricsURL != "http://m" || *c.Status.Checks[0].Min != 0 || c.Status.Checks[0].Max != nil || c.AI.KeyExpires.Day() != 23 {
		t.Errorf("%+v, %v", c, err)
	}
	for _, bad := range []string{
		`status: {checks: [{name: Nodes, query: up, min: 1, text: x}]}`,                  // no URL
		`status: {metrics_url: "http://m", checks: [{name: Nodes, query: up, text: x}]}`, // always good
		`status: {metrics_url: "http://m", checks: [{name: Nodes, query: up, min: 1}]}`,  // says nothing
	} {
		if _, err := Parse(strings.NewReader(base + bad)); err == nil {
			t.Errorf("accepted: %s", bad)
		}
	}
}
