// Package config reads the YAML configuration and the secrets from the environment.
package config

import (
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

// Config is everything except the secrets. examples/config.yaml explains the options.
type Config struct {
	Discord struct {
		GuildID      uint64   `yaml:"guild_id"`
		ChannelID    uint64   `yaml:"channel_id"`
		AllowedUsers []uint64 `yaml:"allowed_users"`
	} `yaml:"discord"`
	Alertmanager struct {
		URL string `yaml:"url"`
	} `yaml:"alertmanager"`
	Areas       map[string]Area `yaml:"areas"`
	Correlation struct {
		Window         Duration          `yaml:"window"`
		Causes         []Cause           `yaml:"causes"`
		Standalone     map[string]string `yaml:"standalone"`
		VolatileLabels []string          `yaml:"volatile_labels"`
	} `yaml:"correlation"`
	Reminders struct {
		Critical Duration `yaml:"critical"`
		Warning  Duration `yaml:"warning"`
	} `yaml:"reminders"`
	Silences struct {
		Max Duration `yaml:"max"`
	} `yaml:"silences"`
	Maintenance struct {
		Max Duration `yaml:"max"`
	} `yaml:"maintenance"`
	State struct {
		File      string `yaml:"file"`
		ConfigMap string `yaml:"configmap"`
	} `yaml:"state"`
	AI     AI `yaml:"ai"`
	Status struct {
		MetricsURL string  `yaml:"metrics_url"`
		Checks     []Check `yaml:"checks"`
	} `yaml:"status"`
	ListenPort int `yaml:"listen_port"`
}

// Check is one line of /status. It is good while the value of Query is between Min and Max.
type Check struct {
	Name  string   `yaml:"name"`
	Query string   `yaml:"query"`
	Min   *float64 `yaml:"min"`
	Max   *float64 `yaml:"max"`
	Text  string   `yaml:"text"` // {value} is the value of Show, or else of Query
	Show  string   `yaml:"show"`
}

// AI configures the explanations by Claude. They are off without a daily limit.
type AI struct {
	DailyLimitUSD float64   `yaml:"daily_limit_usd"`
	Model         string    `yaml:"model"`
	Prices        Prices    `yaml:"prices"`
	MetricsURL    string    `yaml:"metrics_url"`
	LogsURL       string    `yaml:"logs_url"`
	Context       string    `yaml:"context"`
	KeyExpires    time.Time `yaml:"key_expires"`
}

// Prices are in USD per million tokens.
type Prices struct {
	Input      float64 `yaml:"input"`
	Output     float64 `yaml:"output"`
	CacheRead  float64 `yaml:"cache_read"`
	CacheWrite float64 `yaml:"cache_write"`
}

const defaultModel = "claude-opus-5-6"

var defaultPrices = Prices{Input: 4, Output: 20, CacheRead: 0.2, CacheWrite: 5}

// Area is a group of alerts that belong together, such as "network".
type Area struct {
	Title string `yaml:"title"`
	URL   string `yaml:"url"`
}

// Cause names an alert whose side effects in these areas join its incident.
type Cause struct {
	Alert string   `yaml:"alert"`
	Areas []string `yaml:"areas"`
}

// Area returns the configured area, or one titled after its name.
func (c *Config) Area(name string) Area {
	area := c.Areas[name]
	if area.Title == "" {
		area.Title = name
	}
	return area
}

// Load reads the file and fills in the defaults.
func Load(path string) (*Config, error) {
	f, err := os.Open(path) //nolint:gosec // the path comes from whoever runs the bot
	if err != nil {
		return nil, err
	}
	defer f.Close() //nolint:errcheck // only read
	return Parse(f)
}

// Parse is Load for an open file.
func Parse(r io.Reader) (*Config, error) {
	c := &Config{ListenPort: 8080}
	c.Correlation.Window = Duration(10 * time.Minute)
	c.Correlation.VolatileLabels = []string{
		"pod", "instance", "container", "endpoint", "uid", "prometheus", "replica", "service", "job",
	}
	c.Reminders.Critical = Duration(4 * time.Hour)
	c.Reminders.Warning = Duration(24 * time.Hour)
	c.Silences.Max = Duration(7 * 24 * time.Hour)
	c.Maintenance.Max = Duration(4 * time.Hour)
	c.State.File = "state.json"

	decoder := yaml.NewDecoder(r)
	decoder.KnownFields(true) // a typo is an error, not an option that silently does nothing
	if err := decoder.Decode(c); err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	c.Alertmanager.URL = strings.TrimRight(c.Alertmanager.URL, "/")
	switch {
	case c.Discord.GuildID == 0 || c.Discord.ChannelID == 0:
		return nil, errors.New("config: discord.guild_id and discord.channel_id must be set")
	case len(c.Discord.AllowedUsers) == 0:
		return nil, errors.New("config: discord.allowed_users must name at least one user")
	case c.Alertmanager.URL == "":
		return nil, errors.New("config: alertmanager.url must be set")
	case c.AI.DailyLimitUSD < 0:
		return nil, errors.New("config: ai.daily_limit_usd must not be negative")
	}
	if c.AI.Model == "" {
		c.AI.Model = defaultModel
	}
	if c.AI.Prices == (Prices{}) {
		c.AI.Prices = defaultPrices
		if c.AI.Model != defaultModel { // the limit would count wrong
			return nil, fmt.Errorf("config: ai.prices must be set for the model %s", c.AI.Model)
		}
	}
	return c, c.checkStatus()
}

func (c *Config) checkStatus() error {
	if c.Status.MetricsURL == "" {
		c.Status.MetricsURL = c.AI.MetricsURL
	}
	if len(c.Status.Checks) > 0 && c.Status.MetricsURL == "" {
		return errors.New("config: status.metrics_url must be set")
	}
	for i, check := range c.Status.Checks {
		if check.Name == "" || check.Query == "" || check.Text == "" || (check.Min == nil && check.Max == nil) {
			return fmt.Errorf("config: status check %d needs a name, a query, a text, and min or max", i+1)
		}
	}
	return nil
}

// Secret returns $NAME, or the content of the file named by $NAME_FILE.
func Secret(name string) (string, error) {
	if path := os.Getenv(name + "_FILE"); path != "" {
		content, err := os.ReadFile(path) //nolint:gosec // the path comes from whoever runs the bot
		return strings.TrimSpace(string(content)), err
	}
	return strings.TrimSpace(os.Getenv(name)), nil
}

// Duration is a time.Duration that also knows days: "90m", "1h30m", "2d".
type Duration time.Duration

// UnmarshalYAML implements yaml.Unmarshaler.
func (d *Duration) UnmarshalYAML(node *yaml.Node) error {
	parsed, err := ParseDuration(node.Value)
	*d = Duration(parsed)
	return err
}

var (
	durationFormat = regexp.MustCompile(`^(\d{1,6}[smhd])+$`)
	durationPart   = regexp.MustCompile(`(\d+)([smhd])`)
	units          = map[string]time.Duration{"s": time.Second, "m": time.Minute, "h": time.Hour, "d": 24 * time.Hour}
)

// ParseDuration parses "90m", "1h30m" or "2d". It must be longer than 0.
func ParseDuration(text string) (time.Duration, error) {
	text = strings.ToLower(strings.TrimSpace(text))
	var total time.Duration
	if durationFormat.MatchString(text) {
		for _, part := range durationPart.FindAllStringSubmatch(text, -1) {
			n, _ := strconv.Atoi(part[1])
			total += time.Duration(n) * units[part[2]]
		}
	}
	if total <= 0 {
		return 0, fmt.Errorf("%q is not a duration (examples: 30m, 1h30m, 2d)", text)
	}
	return total, nil
}
