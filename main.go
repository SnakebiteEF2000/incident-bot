// Command incident-bot turns Alertmanager notifications into interactive Discord incidents.
package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/SnakebiteEF2000/incident-bot/internal/ai"
	"github.com/SnakebiteEF2000/incident-bot/internal/alertmanager"
	"github.com/SnakebiteEF2000/incident-bot/internal/bot"
	"github.com/SnakebiteEF2000/incident-bot/internal/config"
	"github.com/SnakebiteEF2000/incident-bot/internal/discord"
	"github.com/SnakebiteEF2000/incident-bot/internal/incident"
	"github.com/SnakebiteEF2000/incident-bot/internal/metrics"
	"github.com/SnakebiteEF2000/incident-bot/internal/store"
	"github.com/SnakebiteEF2000/incident-bot/internal/web"
)

var version = "dev" // set by the build

const usage = `Usage:
  incident-bot                                          run the bot
  incident-bot maintenance start <length> [reason]      silence warnings, for example for 45m or 2h
  incident-bot maintenance end
  incident-bot version

The maintenance commands talk to a running bot at $INCIDENT_BOT_URL (default http://127.0.0.1:8080).
`

func main() {
	flag.Usage = func() { fmt.Fprint(os.Stderr, usage) }
	flag.Parse()
	var err error
	switch args := flag.Args(); {
	case len(args) == 0:
		err = run()
	case args[0] == "version" && len(args) == 1:
		fmt.Println(version)
	case len(args) >= 3 && len(args) <= 4 && args[0] == "maintenance" && args[1] == "start":
		request := web.MaintenanceRequest{Length: args[2]}
		if len(args) == 4 {
			request.Reason = args[3]
		}
		err = call("start", request)
	case len(args) == 2 && args[0] == "maintenance" && args[1] == "end":
		err = call("end", web.MaintenanceRequest{})
	default:
		flag.Usage()
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "incident-bot:", err)
		os.Exit(1)
	}
}

func run() error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	c, err := config.Load(cmp.Or(os.Getenv("CONFIG"), "config.yaml"))
	if err != nil {
		return err
	}
	discordToken, err1 := config.Secret("DISCORD_TOKEN")
	apiToken, err2 := config.Secret("API_TOKEN")
	if err := errors.Join(err1, err2); err != nil {
		return err
	}
	if discordToken == "" || apiToken == "" {
		return errors.New("DISCORD_TOKEN and API_TOKEN (or ..._FILE) must be set")
	}

	storage, state, err := loadState(ctx, c)
	if err != nil {
		return fmt.Errorf("loading the state: %w", err)
	}
	connection, err := discord.New(discordToken, c)
	if err != nil {
		return err
	}
	b := bot.New(c, state, storage, alertmanager.New(c.Alertmanager.URL), connection)
	if len(c.Status.Checks) > 0 {
		b.UseMetrics(metrics.New(c.Status.MetricsURL))
	}
	if c.AI.DailyLimitUSD > 0 {
		key, err := config.Secret("ANTHROPIC_API_KEY")
		if err != nil {
			return err
		}
		if key == "" {
			return errors.New("ANTHROPIC_API_KEY (or ..._FILE) must be set, or remove ai.daily_limit_usd")
		}
		b.UseAI(ai.New(key, c.AI))
	}

	server := &http.Server{
		Addr: fmt.Sprintf(":%d", c.ListenPort), Handler: web.Handler(b, apiToken), ReadHeaderTimeout: 10 * time.Second,
	}
	failed := make(chan error, 1)
	go func() { failed <- server.ListenAndServe() }()
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = server.Shutdown(ctx)
		connection.Close(ctx)
	}()

	// The webhook is already open: what arrives before Discord is connected is stored and posted then.
	if err := connection.Open(ctx, b); err != nil {
		return fmt.Errorf("connecting to Discord: %w", err)
	}
	slog.Info("running", "version", version, "port", c.ListenPort)
	go b.Run(ctx)
	select {
	case <-ctx.Done():
		return nil
	case err := <-failed:
		return err
	case err := <-connection.Closed():
		return fmt.Errorf("the connection to Discord is closed for good: %w", err)
	}
}

type storage interface {
	bot.Store
	Load(ctx context.Context) (*incident.State, error)
}

func loadState(ctx context.Context, c *config.Config) (storage, *incident.State, error) {
	var s storage = store.File(c.State.File)
	if c.State.ConfigMap != "" {
		configMap, err := store.NewConfigMap(c.State.ConfigMap)
		if err != nil {
			return nil, nil, err
		}
		s = configMap
	}
	state, err := s.Load(ctx)
	return s, state, err
}

func call(action string, body web.MaintenanceRequest) error {
	token, err := config.Secret("API_TOKEN")
	if err != nil {
		return err
	}
	encoded, err := json.Marshal(body)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	url := cmp.Or(os.Getenv("INCIDENT_BOT_URL"), "http://127.0.0.1:8080") + "/maintenance/" + action
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(encoded)) //nolint:gosec // the URL comes from whoever runs the command
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", "Bearer "+token)
	response, err := http.DefaultClient.Do(request) //nolint:gosec // see above
	if err != nil {
		return err
	}
	defer response.Body.Close() //nolint:errcheck // only read
	var answer web.Answer
	if err := json.NewDecoder(response.Body).Decode(&answer); err != nil {
		return fmt.Errorf("unexpected answer: HTTP %d", response.StatusCode)
	}
	if answer.Error != "" {
		return errors.New(answer.Error)
	}
	fmt.Println(answer.Message)
	return nil
}
