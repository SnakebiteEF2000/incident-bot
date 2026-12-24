package discord

import (
	"strings"

	"github.com/disgoorg/disgo/discord"
)

const (
	helpButtons = `**Buttons of an incident**
👀 **Acknowledge:** no more reminders, unless something critical is added
🔕 **Silence:** silences what fires now; anything new still gets through`
	helpAsk = `
🤖 **Ask:** a question about the incident. Mentioning me works too`
)

// helpText describes the commands from their definitions, so it can't be out of date.
func helpText(commands []discord.ApplicationCommandCreate, hasAI bool) string {
	lines := []string{"**Commands**"}
	add := func(name string, options []discord.ApplicationCommandOption, description string) {
		for _, o := range options {
			required := false
			switch o := o.(type) {
			case discord.ApplicationCommandOptionString:
				required = o.Required
			case discord.ApplicationCommandOptionInt:
				required = o.Required
			}
			if required {
				name += " <" + o.OptionName() + ">"
			} else {
				name += " [" + o.OptionName() + "]"
			}
		}
		lines = append(lines, "`/"+name+"` "+description)
	}
	for _, c := range commands {
		command, ok := c.(discord.SlashCommandCreate)
		if !ok {
			continue
		}
		group := false
		for _, o := range command.Options {
			if sub, ok := o.(discord.ApplicationCommandOptionSubCommand); ok {
				add(command.Name+" "+sub.Name, sub.Options, sub.Description)
				group = true
			}
		}
		if !group {
			add(command.Name, command.Options, command.Description)
		}
	}
	text := strings.Join(lines, "\n") + "\n\n" + helpButtons
	if hasAI {
		text += helpAsk
	}
	return text
}
