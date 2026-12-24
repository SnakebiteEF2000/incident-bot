package discord

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"

	core "github.com/SnakebiteEF2000/incident-bot/internal/bot"
	"github.com/SnakebiteEF2000/incident-bot/internal/config"
	"github.com/SnakebiteEF2000/incident-bot/internal/incident"
)

const (
	actionTimeout = 30 * time.Second
	maxListed     = 15
	maxChoices    = 25 // Discord's limit
)

// The incident and the action are in the button's ID, so buttons keep working after a restart.
func buttonID(incidentID int, action core.Action) string {
	return fmt.Sprintf("incident:%d:%s", incidentID, action)
}

func parseButtonID(id string) (int, core.Action, bool) {
	parts := strings.Split(id, ":")
	if len(parts) != 3 || parts[0] != "incident" {
		return 0, "", false
	}
	incidentID, err := strconv.Atoi(parts[1])
	return incidentID, core.Action(parts[2]), err == nil
}

func components(u core.Update) []discord.LayoutComponent {
	if len(u.Actions) == 0 {
		return []discord.LayoutComponent{}
	}
	var row []discord.ActionRowSubComponent
	for _, action := range u.Actions {
		id := buttonID(u.IncidentID, action)
		var button discord.ButtonComponent
		emoji := "🔕"
		switch action {
		case core.Acknowledge:
			button, emoji = discord.NewPrimaryButton("Acknowledge", id), "👀"
		case core.SilenceOneHour:
			button = discord.NewSecondaryButton("Silence 1 h", id)
		case core.SilenceFourHours:
			button = discord.NewSecondaryButton("Silence 4 h", id)
		case core.SilenceResolved:
			button = discord.NewSecondaryButton("Until resolved", id)
		case core.Unsilence:
			button, emoji = discord.NewSecondaryButton("Unsilence", id), "🔔"
		case core.AskAI:
			button, emoji = discord.NewSecondaryButton("Ask", id), "🤖"
		}
		row = append(row, button.WithEmoji(discord.ComponentEmoji{Name: emoji}))
	}
	return []discord.LayoutComponent{discord.NewActionRow(row...)}
}

// commands lists the commands that work with this configuration.
func commands(c *config.Config) []discord.ApplicationCommandCreate {
	length := func(example string) discord.ApplicationCommandOptionString {
		return discord.ApplicationCommandOptionString{Name: "length", Description: "For example " + example, Required: true}
	}
	reason := discord.ApplicationCommandOptionString{Name: "reason", Description: "Why"}
	all := []discord.ApplicationCommandCreate{
		discord.SlashCommandCreate{Name: "help", Description: "What the bot can do"},
		discord.SlashCommandCreate{Name: "incidents", Description: "List the open incidents"},
		discord.SlashCommandCreate{Name: "silence", Description: "Silence an alert by name", Options: []discord.ApplicationCommandOption{
			discord.ApplicationCommandOptionString{Name: "alert", Description: "Alert name", Required: true, Autocomplete: true},
			length("2h or 3d"), reason,
		}},
		discord.SlashCommandCreate{Name: "unsilence", Description: "List the silences, or remove one", Options: []discord.ApplicationCommandOption{
			discord.ApplicationCommandOptionString{Name: "silence", Description: "Leave empty to list them", Autocomplete: true},
		}},
		discord.SlashCommandCreate{Name: "maintenance", Description: "Silence warnings while you work", Options: []discord.ApplicationCommandOption{
			discord.ApplicationCommandOptionSubCommand{
				Name: "start", Description: "Silence all warnings for a while; critical alerts still arrive",
				Options: []discord.ApplicationCommandOption{length("45m or 2h"), reason},
			},
			discord.ApplicationCommandOptionSubCommand{Name: "end", Description: "End the maintenance now"},
		}},
		discord.SlashCommandCreate{Name: "history", Description: "Past incidents and the most frequent alerts", Options: []discord.ApplicationCommandOption{
			discord.ApplicationCommandOptionInt{Name: "days", Description: "7 if left out", Choices: []discord.ApplicationCommandOptionChoiceInt{
				{Name: "7 days", Value: 7}, {Name: "30 days", Value: 30},
			}},
		}},
	}
	if len(c.Status.Checks) > 0 {
		all = append(all, discord.SlashCommandCreate{Name: "status", Description: "Is everything OK? Free, does not use the AI"})
	}
	if c.AI.DailyLimitUSD > 0 {
		length := maxQuestion
		all = append(all,
			discord.SlashCommandCreate{Name: "ask", Description: "Ask Claude, from the daily budget; in the thread of an incident, about that incident", Options: []discord.ApplicationCommandOption{
				discord.ApplicationCommandOptionString{Name: "question", Description: "Your question", Required: true, MaxLength: &length},
			}},
			discord.SlashCommandCreate{Name: "cost", Description: "What the AI cost, and what is left today"},
			discord.SlashCommandCreate{Name: "ai", Description: "Turn the automatic summaries on or off", Options: []discord.ApplicationCommandOption{
				discord.ApplicationCommandOptionSubCommand{Name: "on", Description: "Write summaries of new incidents"},
				discord.ApplicationCommandOptionSubCommand{Name: "off", Description: "Write no summaries; questions are still answered"},
			}},
		)
	}
	return all
}

func (d *Discord) onButton(e *events.ComponentInteractionCreate) {
	id, action, ok := parseButtonID(e.Data.CustomID())
	if !ok {
		return
	}
	if action == core.AskAI && d.allowed(e.GuildID(), e.User().ID) {
		if err := e.Modal(questionDialog(id)); err != nil {
			slog.Warn("opening the dialog failed", "err", err)
		}
		return
	}
	d.answer(e.ComponentInteraction, e.DeferCreateMessage, e.CreateMessage, func(ctx context.Context, by string) (string, error) {
		return d.core.Do(ctx, action, id, by)
	})
}

func (d *Discord) onCommand(e *events.ApplicationCommandInteractionCreate) {
	data, ok := e.Data.(discord.SlashCommandInteractionData)
	if !ok {
		return
	}
	if data.CommandPath() == "/ask" {
		d.onAsk(e, data.String("question"))
		return
	}
	d.answer(e.ApplicationCommandInteraction, e.DeferCreateMessage, e.CreateMessage, func(ctx context.Context, by string) (string, error) {
		return d.command(ctx, data, by)
	})
}

func (d *Discord) command(ctx context.Context, data discord.SlashCommandInteractionData, by string) (string, error) {
	switch data.CommandPath() {
	case "/help":
		return helpText(d.commands, d.core.HasAI()), nil
	case "/incidents":
		return d.listIncidents(), nil
	case "/silence":
		length, err := parseLength(data)
		if err != nil {
			return "", err
		}
		return d.core.SilenceAlert(ctx, data.String("alert"), length, by, data.String("reason"))
	case "/unsilence":
		if id := data.String("silence"); id != "" {
			return d.core.RemoveSilence(ctx, id)
		}
		return listSilences(d.core.Silences()), nil
	case "/maintenance/start":
		length, err := parseLength(data)
		if err != nil {
			return "", err
		}
		return d.core.StartMaintenance(ctx, length, by, data.String("reason"))
	case "/maintenance/end":
		return d.core.EndMaintenance(ctx, by)
	case "/history":
		length := time.Duration(cmp.Or(data.Int("days"), 7)) * day
		return d.historyText(d.core.History(length), length, time.Now()), nil
	case "/status":
		return statusText(d.core.Status(ctx)), nil
	case "/cost":
		costs, err := d.core.Costs()
		if err != nil {
			return "", err
		}
		return costText(costs), nil
	case "/ai/on", "/ai/off":
		return d.core.PauseAI(ctx, data.CommandPath() == "/ai/off")
	default:
		return "", core.UserError("Unknown command.")
	}
}

func (d *Discord) onAutocomplete(e *events.AutocompleteInteractionCreate) {
	choices := []discord.AutocompleteChoice{}
	if d.allowed(e.GuildID(), e.User().ID) {
		typed := strings.ToLower(e.Data.String(e.Data.Focused().Name))
		add := func(name, value string) {
			if len(choices) < maxChoices && strings.Contains(strings.ToLower(name), typed) {
				choices = append(choices, discord.AutocompleteChoiceString{Name: incident.Cut(name, 100), Value: value})
			}
		}
		switch e.Data.CommandName {
		case "silence":
			for _, name := range d.core.FiringNames() {
				add(name, incident.Cut(name, 100))
			}
		case "unsilence":
			for _, s := range d.core.Silences() {
				add(fmt.Sprintf("%s (%s)", s.AlertName(), s.Comment), s.ID)
			}
		}
	}
	if err := e.AutocompleteResult(choices); err != nil {
		slog.Warn("autocomplete failed", "err", err)
	}
}

func (d *Discord) allowed(guild *snowflake.ID, user snowflake.ID) bool {
	if guild == nil || *guild != d.guild {
		return false
	}
	for _, u := range d.users {
		if u == user {
			return true
		}
	}
	return false
}

// answer runs an action that is quick, and tells only the person who asked how it went.
func (d *Discord) answer(
	i discord.Interaction,
	deferMessage func(ephemeral bool, opts ...rest.RequestOpt) error,
	createMessage func(m discord.MessageCreate, opts ...rest.RequestOpt) error,
	run func(ctx context.Context, by string) (string, error),
) {
	d.respond(i, true, actionTimeout, deferMessage, createMessage, run)
}

// respond is the one way for buttons and commands: check the user, run the action, show the result.
func (d *Discord) respond(
	i discord.Interaction, ephemeral bool, timeout time.Duration,
	deferMessage func(ephemeral bool, opts ...rest.RequestOpt) error,
	createMessage func(m discord.MessageCreate, opts ...rest.RequestOpt) error,
	run func(ctx context.Context, by string) (string, error),
) {
	if !d.allowed(i.GuildID(), i.User().ID) {
		slog.Warn("refused a user who is not allowed", "user", i.User().ID)
		err := createMessage(discord.MessageCreate{
			Content: "You are not allowed to use this bot.", Flags: discord.MessageFlagEphemeral, AllowedMentions: noMentions(),
		})
		if err != nil {
			slog.Warn("answer failed", "err", err)
		}
		return
	}
	go func() { // events arrive one after the other, so don't hold up the next one
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		// Discord wants a first answer within 3 seconds. The action runs even if that fails.
		if err := deferMessage(ephemeral, rest.WithCtx(ctx)); err != nil {
			slog.Warn("answer failed", "err", err)
		}
		text, err := run(ctx, displayName(i))
		if _, ok := errors.AsType[core.UserError](err); ok {
			text = "⚠️ " + err.Error()
		} else if err != nil {
			slog.Error("action failed", "err", err)
			text = "❌ That did not work. The bot's log has the details."
		}
		text = incident.Cut(text, maxMessage)
		flags := discord.MessageFlagSuppressEmbeds // Discord would open every address in the text
		_, err = d.client.Rest.UpdateInteractionResponse(i.ApplicationID(), i.Token(),
			discord.MessageUpdate{Content: &text, AllowedMentions: noMentions(), Flags: &flags}, rest.WithCtx(ctx))
		if err != nil {
			slog.Warn("answer failed", "err", err)
		}
	}()
}

func displayName(i discord.Interaction) string {
	if member := i.Member(); member != nil {
		return member.EffectiveName()
	}
	return i.User().EffectiveName()
}

func parseLength(data discord.SlashCommandInteractionData) (time.Duration, error) {
	length, err := config.ParseDuration(data.String("length"))
	if err != nil {
		return 0, core.UserError(err.Error())
	}
	return length, nil
}

func (d *Discord) listIncidents() string {
	var lines []string
	for i, s := range d.core.Incidents() {
		if i == maxListed {
			lines = append(lines, "…")
			break
		}
		icon := "🟠"
		if s.Critical {
			icon = "🔴"
		}
		lines = append(lines, fmt.Sprintf("%s %s %s · %s", icon, d.link(s.ID, s.MessageID), incident.Cut(s.Title, 60), incident.Ago(s.OpenedAt)))
	}
	return cmp.Or(strings.Join(lines, "\n"), "🟢 No open incidents.")
}

func listSilences(silences []incident.Silence) string {
	var lines []string
	for i, s := range silences {
		if i == maxListed {
			lines = append(lines, "…")
			break
		}
		lines = append(lines, fmt.Sprintf("🔕 %s · ends %s · %s", s.AlertName(), incident.Ago(s.EndsAt), incident.Cut(s.Comment, 60)))
	}
	return cmp.Or(strings.Join(lines, "\n"), "Nothing is silenced.")
}
