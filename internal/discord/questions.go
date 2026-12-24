package discord

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"

	core "github.com/SnakebiteEF2000/incident-bot/internal/bot"
	"github.com/SnakebiteEF2000/incident-bot/internal/incident"
)

const (
	questionTimeout = 6 * time.Minute
	maxQuestion     = 500
	questionField   = "question"
)

func questionDialog(incidentID int) discord.ModalCreate {
	input := discord.NewParagraphTextInput(questionField)
	input.MaxLength, input.Required = maxQuestion, true
	input.Placeholder = "For example: Did this happen before? What changed right before it?"
	return discord.NewModalCreate(buttonID(incidentID, core.AskAI), fmt.Sprintf("Ask about incident #%d", incidentID),
		discord.NewLabel("Your question", input))
}

// onQuestion gets the question from the dialog. The question and the answer go into the incident's thread.
func (d *Discord) onQuestion(e *events.ModalSubmitInteractionCreate) {
	id, action, ok := parseButtonID(e.Data.CustomID)
	if !ok || action != core.AskAI {
		return
	}
	question := strings.TrimSpace(e.Data.Text(questionField))
	d.answer(e.ModalSubmitInteraction, e.DeferCreateMessage, e.CreateMessage, func(ctx context.Context, by string) (string, error) {
		thread, ok := d.core.Thread(id)
		if !ok {
			return "", core.UserError("This incident has no thread.")
		}
		message, err := d.client.Rest.CreateMessage(snowflake.ID(thread), discord.MessageCreate{
			Content: "❓ **" + by + ":** " + question, AllowedMentions: noMentions(), Flags: discord.MessageFlagSuppressEmbeds,
		}, rest.WithCtx(ctx))
		if err != nil {
			return "", err
		}
		go d.reply(message.ChannelID, message.ID, id, question) //nolint:gosec,contextcheck // takes longer than the interaction may
		return fmt.Sprintf("The answer comes in <#%d>.", thread), nil
	})
}

// onAsk answers a question in place. Everyone sees it in an incident's thread and in the channel, like the other
// answers; anywhere else only the person who asked.
func (d *Discord) onAsk(e *events.ApplicationCommandInteractionCreate, question string) {
	channel := e.Channel().ID()
	id, inThread := d.core.InThread(uint64(channel))
	private := !inThread && channel != d.channel
	question = strings.TrimSpace(question)
	d.respond(e.ApplicationCommandInteraction, private, questionTimeout, e.DeferCreateMessage, e.CreateMessage,
		func(ctx context.Context, by string) (string, error) {
			text, err := d.core.Ask(ctx, id, question)
			if err != nil {
				return "", err
			}
			return "❓ **" + by + ":** " + question + "\n🤖 " + text, nil
		})
}

// onMessage answers when an allowed user mentions the bot in an incident's thread or in the channel.
func (d *Discord) onMessage(e *events.GuildMessageCreate) {
	mention := fmt.Sprintf("<@%s>", d.client.ApplicationID)
	if e.Message.Author.Bot || !strings.Contains(e.Message.Content, mention) || !d.core.HasAI() {
		return
	}
	id, inThread := d.core.InThread(uint64(e.ChannelID))
	if !d.allowed(&e.GuildID, e.Message.Author.ID) || (!inThread && e.ChannelID != d.channel) {
		return
	}
	question := strings.TrimSpace(strings.ReplaceAll(e.Message.Content, mention, ""))
	if question == "" {
		question = "What is going on, and do I need to do something?"
	}
	go d.reply(e.ChannelID, e.Message.ID, id, incident.Cut(question, maxQuestion))
}

// reply posts a placeholder at once, because an answer can take a minute, and then replaces it.
func (d *Discord) reply(channel, to snowflake.ID, incidentID int, question string) {
	ctx, cancel := context.WithTimeout(context.Background(), questionTimeout)
	defer cancel()
	placeholder, err := d.client.Rest.CreateMessage(channel, discord.MessageCreate{
		Content: "🤖 Looking into it …", AllowedMentions: noMentions(),
		MessageReference: &discord.MessageReference{MessageID: &to},
	}, rest.WithCtx(ctx))
	if err != nil {
		slog.Warn("answer failed", "err", err)
		return
	}
	text, err := d.core.Ask(ctx, incidentID, question)
	if _, ok := errors.AsType[core.UserError](err); ok {
		text = "⚠️ " + err.Error()
	} else if err != nil {
		slog.Error("question failed", "err", err)
		text = "❌ That did not work. The bot's log has the details."
	}
	text = incident.Cut("🤖 "+text, maxMessage)
	// The answer may quote log lines, so no previews: Discord would open every address in it.
	flags := discord.MessageFlagSuppressEmbeds
	_, err = d.client.Rest.UpdateMessage(channel, placeholder.ID,
		discord.MessageUpdate{Content: &text, AllowedMentions: noMentions(), Flags: &flags}, rest.WithCtx(ctx))
	if err != nil {
		slog.Warn("answer failed", "err", err)
	}
}
