// Package discord is the Discord side: one message and thread per incident, buttons and slash commands.
package discord

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/disgoorg/disgo"
	"github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/gateway"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"

	core "github.com/SnakebiteEF2000/incident-bot/internal/bot"
	"github.com/SnakebiteEF2000/incident-bot/internal/config"
	"github.com/SnakebiteEF2000/incident-bot/internal/incident"
)

const maxMessage = 2000

// Discord is the connection. It implements the bot's Publisher.
type Discord struct {
	client  *bot.Client
	guild   snowflake.ID
	channel snowflake.ID
	users   []snowflake.ID
	core    *core.Bot
	closed  chan error

	commands []discord.ApplicationCommandCreate
}

// New prepares the connection; Open starts it.
func New(token string, c *config.Config, options ...bot.ConfigOpt) (*Discord, error) {
	d := &Discord{
		guild: snowflake.ID(c.Discord.GuildID), channel: snowflake.ID(c.Discord.ChannelID), closed: make(chan error, 1),
		commands: commands(c),
	}
	for _, user := range c.Discord.AllowedUsers {
		d.users = append(d.users, snowflake.ID(user))
	}
	options = append([]bot.ConfigOpt{
		// Not the privileged message content intent: Discord shows the bot the text of a message only if it is mentioned.
		bot.WithGatewayConfigOpts(gateway.WithIntents(intents(c))),
		bot.WithGatewayCloseHandler(func(_ gateway.Gateway, err error) {
			select {
			case d.closed <- err:
			default:
			}
		}),
		bot.WithEventListenerFunc(d.onButton),
		bot.WithEventListenerFunc(d.onCommand),
		bot.WithEventListenerFunc(d.onAutocomplete),
		bot.WithEventListenerFunc(d.onQuestion),
		bot.WithEventListenerFunc(d.onMessage),
	}, options...)
	client, err := disgo.New(token, options...)
	d.client = client
	return d, err
}

func intents(c *config.Config) gateway.Intents {
	if c.AI.DailyLimitUSD > 0 {
		return gateway.IntentGuilds | gateway.IntentGuildMessages
	}
	return gateway.IntentGuilds
}

// Open registers the slash commands and connects. Buttons and commands act on b.
func (d *Discord) Open(ctx context.Context, b *core.Bot) error {
	d.core = b
	if _, err := d.client.Rest.SetGuildCommands(d.client.ApplicationID, d.guild, d.commands, rest.WithCtx(ctx)); err != nil {
		return fmt.Errorf("registering the slash commands: %w", err)
	}
	return d.client.OpenGateway(ctx)
}

// Close disconnects.
func (d *Discord) Close(ctx context.Context) { d.client.Close(ctx) }

// Closed delivers an error once the connection is gone for good, for example because the token was revoked.
func (d *Discord) Closed() <-chan error { return d.closed }

// Ready says whether the bot is connected.
func (d *Discord) Ready() bool {
	return d.client.Gateway != nil && d.client.Gateway.Status() == gateway.StatusReady
}

// Publish creates or edits the message of an incident, and adds the news to its thread.
func (d *Discord) Publish(ctx context.Context, u core.Update) (core.Published, error) {
	done := core.Published{MessageID: u.MessageID, ThreadID: u.ThreadID}
	opt := rest.WithCtx(ctx)
	mentions := ""
	if u.Ping {
		mentions = d.mentions()
	}
	embeds, buttons := []discord.Embed{embed(u.Card)}, components(u)

	if done.MessageID != 0 {
		_, err := d.client.Rest.UpdateMessage(d.channel, snowflake.ID(done.MessageID),
			discord.MessageUpdate{Embeds: &embeds, Components: &buttons}, opt)
		switch {
		case rest.IsJSONErrorCode(err, rest.JSONErrorCodeUnknownMessage): // deleted by someone: start over
			done.MessageID, done.ThreadID = 0, 0
		case err != nil:
			return done, err
		}
	}
	if done.MessageID == 0 {
		message, err := d.client.Rest.CreateMessage(d.channel, discord.MessageCreate{
			Content: mentions, Embeds: embeds, Components: buttons, AllowedMentions: d.allowedMentions(),
		}, opt)
		if err != nil {
			return done, err
		}
		done.MessageID, done.Pinged, mentions = uint64(message.ID), u.Ping, ""
	}
	if done.ThreadID == 0 {
		thread, err := d.client.Rest.CreateThreadFromMessage(d.channel, snowflake.ID(done.MessageID),
			discord.ThreadCreateFromMessage{Name: u.ThreadName, AutoArchiveDuration: discord.AutoArchiveDuration24h}, opt)
		if err != nil {
			return done, err
		}
		done.ThreadID = uint64(thread.ID())
	}
	// An edit notifies nobody, so news that needs attention is a message in the thread.
	for done.Lines < len(u.Timeline) {
		text, lines := nextBatch(u.Timeline[done.Lines:], mentions)
		_, err := d.client.Rest.CreateMessage(snowflake.ID(done.ThreadID),
			discord.MessageCreate{Content: text, AllowedMentions: d.allowedMentions()}, opt)
		if rest.IsJSONErrorCode(err, rest.JSONErrorCodeUnknownChannel) {
			slog.Warn("the thread was deleted; the message is still kept up to date", "incident", u.IncidentID)
			done.Lines = len(u.Timeline)
			return done, nil
		}
		if err != nil {
			return done, err
		}
		done.Lines += lines
		done.Pinged, mentions = done.Pinged || mentions != "", ""
	}
	return done, nil
}

// PublishNotice creates or edits a message without buttons and thread.
func (d *Discord) PublishNotice(ctx context.Context, messageID uint64, card incident.Card) (uint64, error) {
	embeds, opt := []discord.Embed{embed(card)}, rest.WithCtx(ctx)
	if messageID != 0 {
		_, err := d.client.Rest.UpdateMessage(d.channel, snowflake.ID(messageID), discord.MessageUpdate{Embeds: &embeds}, opt)
		if !rest.IsJSONErrorCode(err, rest.JSONErrorCodeUnknownMessage) {
			return messageID, err
		}
	}
	message, err := d.client.Rest.CreateMessage(d.channel,
		discord.MessageCreate{Embeds: embeds, AllowedMentions: noMentions()}, opt)
	if err != nil {
		return messageID, err
	}
	return uint64(message.ID), nil
}

func (d *Discord) mentions() string {
	var b strings.Builder
	for _, user := range d.users {
		fmt.Fprintf(&b, "<@%s> ", user)
	}
	return strings.TrimSpace(b.String())
}

// allowedMentions makes sure that text from an alert can never mention anyone else.
func (d *Discord) allowedMentions() *discord.AllowedMentions {
	allowed := noMentions()
	allowed.Users = slices.Clone(d.users)
	return allowed
}

func noMentions() *discord.AllowedMentions {
	return &discord.AllowedMentions{Parse: []discord.AllowedMentionType{}, Roles: []snowflake.ID{}, Users: []snowflake.ID{}}
}

func embed(c incident.Card) discord.Embed {
	e := discord.Embed{Title: c.Title, Description: c.Body, Color: c.Color}
	if c.Footer != "" {
		e.Footer = &discord.EmbedFooter{Text: c.Footer}
	}
	return e
}

// nextBatch returns as many lines as fit into one message, and how many those are. At least one, cut if necessary.
func nextBatch(lines []string, mentions string) (string, int) {
	text := lines[0]
	if mentions != "" {
		text = mentions + "\n" + text
	}
	size, count := len([]rune(text)), 1
	for ; count < len(lines); count++ {
		size += 1 + len([]rune(lines[count]))
		if size > maxMessage {
			break
		}
		text += "\n" + lines[count]
	}
	return incident.Cut(text, maxMessage), count
}
