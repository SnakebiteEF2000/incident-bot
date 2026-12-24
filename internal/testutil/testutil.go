// Package testutil holds what several tests share.
package testutil

import (
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/SnakebiteEF2000/incident-bot/internal/config"
	"github.com/SnakebiteEF2000/incident-bot/internal/incident"
)

// Config is a small configuration.
func Config(t testing.TB) *config.Config {
	t.Helper()
	c, err := config.Parse(strings.NewReader(`
discord: {guild_id: 1, channel_id: 2, allowed_users: [42]}
alertmanager: {url: "http://alertmanager:9093"}
areas:
  network: {title: Network, url: "https://grafana.example.com/d/network"}
correlation:
  causes: [{alert: NodeRestarting, areas: [storage, cluster]}]
  standalone: {notify: daily}
`))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// Alert returns a firing alert. labels are pairs such as "pod", "x-1".
func Alert(name, severity string, start time.Time, labels ...string) *incident.Alert {
	all := map[string]string{"alertname": name, "severity": severity}
	for pair := range slices.Chunk(labels, 2) {
		all[pair[0]] = pair[1]
	}
	var fingerprint strings.Builder
	for _, k := range slices.Sorted(maps.Keys(all)) {
		fingerprint.WriteString(k + "=" + all[k] + ",")
	}
	return &incident.Alert{
		Fingerprint: fingerprint.String(), Name: name, Severity: severity, Labels: all,
		Summary: name + " summary", Description: name + " description", StartsAt: start,
	}
}
