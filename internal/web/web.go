// Package web serves the webhook for Alertmanager, the maintenance API for scripts, and the metrics.
package web

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"

	"github.com/SnakebiteEF2000/incident-bot/internal/alertmanager"
	"github.com/SnakebiteEF2000/incident-bot/internal/bot"
	"github.com/SnakebiteEF2000/incident-bot/internal/config"
	"github.com/SnakebiteEF2000/incident-bot/internal/incident"
)

const maxBody = 4 << 20

// MaintenanceRequest is the body of the maintenance API.
type MaintenanceRequest struct {
	Length string `json:"length,omitempty"`
	Reason string `json:"reason,omitempty"`
	By     string `json:"by,omitempty"`
}

// Answer is what the maintenance API returns.
type Answer struct {
	Message string `json:"message,omitempty"`
	Error   string `json:"error,omitempty"`
}

// Handler returns the HTTP handler. Everything that changes something needs the token.
func Handler(b *bot.Bot, token string) http.Handler {
	protected := http.NewServeMux()
	protected.HandleFunc("POST /alerts/{area}", func(w http.ResponseWriter, r *http.Request) {
		firing, resolved, err := alertmanager.ParseWebhook(http.MaxBytesReader(w, r.Body, maxBody))
		if err != nil {
			slog.Warn("bad webhook payload", "err", err)
			http.Error(w, "bad payload", http.StatusBadRequest)
			return
		}
		if err := b.Receive(r.Context(), r.PathValue("area"), firing, resolved); err != nil {
			slog.Error("storing the alerts failed", "err", err)
			http.Error(w, "storing failed", http.StatusInternalServerError)
		}
	})
	protected.HandleFunc("POST /maintenance/start", maintenance(
		func(ctx context.Context, m MaintenanceRequest) (string, error) {
			length, err := config.ParseDuration(m.Length)
			if err != nil {
				return "", bot.UserError(err.Error())
			}
			return b.StartMaintenance(ctx, length, m.By, m.Reason)
		}))
	protected.HandleFunc("POST /maintenance/end", maintenance(
		func(ctx context.Context, m MaintenanceRequest) (string, error) { return b.EndMaintenance(ctx, m.By) }))

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = fmt.Fprintln(w, "ok") })
	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, _ *http.Request) { writeMetrics(w, b.Stats()) })
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+token)) != 1 {
			http.Error(w, "wrong or missing token", http.StatusUnauthorized)
			return
		}
		protected.ServeHTTP(w, r)
	})
	return mux
}

func maintenance(run func(context.Context, MaintenanceRequest) (string, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var m MaintenanceRequest
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody)).Decode(&m); err != nil {
			answer(w, http.StatusBadRequest, Answer{Error: "the body is not valid JSON"})
			return
		}
		if m.By == "" {
			m.By = "a script"
		}
		m.By, m.Reason = incident.Cut(m.By, 50), incident.Cut(m.Reason, 200)
		message, err := run(r.Context(), m)
		if _, ok := errors.AsType[bot.UserError](err); ok {
			answer(w, http.StatusBadRequest, Answer{Error: err.Error()})
			return
		}
		if err != nil {
			slog.Error("maintenance failed", "err", err)
			answer(w, http.StatusInternalServerError, Answer{Error: err.Error()})
			return
		}
		answer(w, http.StatusOK, Answer{Message: message})
	}
}

func answer(w http.ResponseWriter, status int, a Answer) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(a)
}

func writeMetrics(w http.ResponseWriter, s bot.Stats) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	connected := 0
	if s.Connected {
		connected = 1
	}
	_, _ = fmt.Fprintf(w, `# HELP incident_bot_discord_connected Whether the bot is connected to Discord.
# TYPE incident_bot_discord_connected gauge
incident_bot_discord_connected %d
# HELP incident_bot_open_incidents Open incidents.
# TYPE incident_bot_open_incidents gauge
incident_bot_open_incidents{severity="critical"} %d
incident_bot_open_incidents{severity="warning"} %d
# HELP incident_bot_unpublished_incidents Incidents with changes that Discord does not show yet.
# TYPE incident_bot_unpublished_incidents gauge
incident_bot_unpublished_incidents %d
# HELP incident_bot_webhooks_total Notifications received from Alertmanager.
# TYPE incident_bot_webhooks_total counter
incident_bot_webhooks_total %d
# HELP incident_bot_errors_total Failed calls.
# TYPE incident_bot_errors_total counter
incident_bot_errors_total{kind="discord"} %d
incident_bot_errors_total{kind="alertmanager"} %d
incident_bot_errors_total{kind="store"} %d
incident_bot_errors_total{kind="ai"} %d
# HELP incident_bot_ai_cost_usd_total What the AI cost, by the configured prices.
# TYPE incident_bot_ai_cost_usd_total counter
incident_bot_ai_cost_usd_total %g
`, connected, s.Critical, s.Warning, s.Unpublished, s.Webhooks, s.DiscordErrors, s.AlertmanagerErrors, s.StoreErrors, s.AIErrors, s.SpentUSD)
}
