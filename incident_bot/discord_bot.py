"""The Discord side: one message and thread per incident, buttons, slash commands."""

import logging
import re

import discord
from discord import app_commands

from .config import Config, parse_duration
from .incidents import Incident, Maintenance
from .render import Card, incident_card, maintenance_card
from .service import Service, UserError

log = logging.getLogger(__name__)
ACTIONS = {  # action: (label, emoji, style)
    "ack": ("Acknowledge", "👀", discord.ButtonStyle.primary),
    "1h": ("Silence 1 h", "🔕", discord.ButtonStyle.secondary),
    "4h": ("Silence 4 h", "🔕", discord.ButtonStyle.secondary),
    "resolved": ("Until resolved", "🔕", discord.ButtonStyle.secondary),
    "unsilence": ("Unsilence", "🔔", discord.ButtonStyle.secondary),
}


class IncidentButton(
    discord.ui.DynamicItem[discord.ui.Button], template=r"incident:(?P<id>\d+):(?P<action>ack|1h|4h|resolved|unsilence)"
):
    """The incident and action are in the button's ID, so buttons keep working after a restart."""

    def __init__(self, incident_id: int, action: str):
        label, emoji, style = ACTIONS[action]
        super().__init__(
            discord.ui.Button(label=label, emoji=emoji, style=style, custom_id=f"incident:{incident_id}:{action}")
        )
        self.incident_id = incident_id
        self.action = action

    @classmethod
    async def from_custom_id(cls, interaction: discord.Interaction, item: discord.ui.Button, match: re.Match):
        return cls(int(match["id"]), match["action"])

    async def callback(self, interaction: discord.Interaction) -> None:
        bot: IncidentBot = interaction.client
        await bot.answer(interaction, lambda service, by: self._run(service, by))

    async def _run(self, service: Service, by: str) -> str:
        if self.action == "ack":
            return await service.acknowledge(self.incident_id, by)
        if self.action == "unsilence":
            return await service.unsilence_incident(self.incident_id, by)
        seconds = None if self.action == "resolved" else parse_duration(self.action)
        return await service.silence_incident(self.incident_id, seconds, by)


class IncidentBot(discord.Client):
    def __init__(self, config: Config):
        # No privileged intents: the bot never reads ordinary messages.
        super().__init__(intents=discord.Intents(guilds=True), allowed_mentions=discord.AllowedMentions.none())
        self.config = config
        self.service: Service | None = None
        self.tree = app_commands.CommandTree(self)
        add_commands(self)

    @property
    def ready(self) -> bool:
        return self.is_ready() and not self.is_closed()

    async def setup_hook(self) -> None:
        self.add_dynamic_items(IncidentButton)
        await self.tree.sync(guild=discord.Object(self.config.guild_id))

    async def on_ready(self) -> None:
        log.info("connected to Discord as %s", self.user)

    # --- who may do what -------------------------------------------------------------------

    def allowed(self, interaction: discord.Interaction) -> bool:
        return interaction.guild_id == self.config.guild_id and interaction.user.id in self.config.allowed_users

    async def answer(self, interaction: discord.Interaction, action) -> None:
        """Every button and command goes through here: check the user, run it, report the result to them only."""
        if not self.allowed(interaction):
            log.warning("refused user %s", interaction.user.id)
            await interaction.response.send_message("You are not allowed to use this bot.", ephemeral=True)
            return
        await interaction.response.defer(ephemeral=True, thinking=True)
        try:
            text = await action(self.service, interaction.user.display_name)
        except (UserError, ValueError) as e:
            text = f"⚠️ {e}"
        except Exception:
            log.exception("action failed")
            text = "❌ That did not work. The bot's log has the details."
        await interaction.followup.send(text[:1900], ephemeral=True)

    # --- publishing ------------------------------------------------------------------------

    async def _channel(self) -> discord.TextChannel:
        return self.get_channel(self.config.channel_id) or await self.fetch_channel(self.config.channel_id)

    def _view(self, incident: Incident) -> discord.ui.View:
        view = discord.ui.View(timeout=None)
        if incident.resolved_at is None:
            actions = [] if incident.acked_by else ["ack"]
            actions += ["unsilence"] if self.service.engine.silenced(incident) else ["1h", "4h", "resolved"]
            for action in actions:
                view.add_item(IncidentButton(incident.id, action))
        return view

    async def publish(self, incident: Incident) -> None:
        channel = await self._channel()
        embed = to_embed(incident_card(self.service.engine, incident, self.config))
        view = self._view(incident)
        mentions = " ".join(f"<@{u}>" for u in self.config.allowed_users) if incident.ping else ""
        users = discord.AllowedMentions(users=[discord.Object(u) for u in self.config.allowed_users])
        if incident.message_id is not None:
            try:
                await channel.get_partial_message(incident.message_id).edit(embed=embed, view=view)
            except discord.NotFound:  # someone deleted it: start over with a new message
                incident.message_id = incident.thread_id = None
        if incident.message_id is None:
            message = await channel.send(mentions or None, embed=embed, view=view, allowed_mentions=users)
            incident.message_id = message.id
            incident.ping, mentions = False, ""
        if incident.thread_id is None:
            title = f"#{incident.id} {self.service.engine.lead(incident).summary}"[:100]
            thread = await channel.get_partial_message(incident.message_id).create_thread(name=title)
            incident.thread_id = thread.id
        # An edit notifies nobody, so news that needs attention is a message in the thread.
        thread = channel.guild.get_thread(incident.thread_id) or await self.fetch_channel(incident.thread_id)
        while incident.timeline:
            batch = incident.timeline[:10]
            await thread.send("\n".join(filter(None, [mentions, *batch]))[:2000], allowed_mentions=users)
            del incident.timeline[: len(batch)]
            incident.ping, mentions = False, ""

    async def publish_maintenance(self, maintenance: Maintenance, note: str) -> None:
        channel = await self._channel()
        embed = to_embed(maintenance_card(maintenance, note))
        if maintenance.message_id is not None:
            try:
                await channel.get_partial_message(maintenance.message_id).edit(embed=embed)
                return
            except discord.NotFound:
                pass
        maintenance.message_id = (await channel.send(embed=embed)).id


def to_embed(card: Card) -> discord.Embed:
    embed = discord.Embed(title=card.title, description=card.body, color=card.color)
    if card.footer:
        embed.set_footer(text=card.footer)
    return embed


def add_commands(bot: IncidentBot) -> None:
    guild = discord.Object(bot.config.guild_id)
    tree = bot.tree
    maintenance = app_commands.Group(
        name="maintenance", description="Silence warnings while you work", guild_ids=[guild.id]
    )

    @maintenance.command(name="start", description="Silence all warnings for a while; critical alerts still arrive")
    @app_commands.describe(length="For example 45m or 2h", reason="Shown in the channel")
    async def start(interaction: discord.Interaction, length: str, reason: str = ""):
        async def run(service: Service, by: str) -> str:
            return await service.start_maintenance(parse_duration(length), by, reason)

        await bot.answer(interaction, run)

    @maintenance.command(name="end", description="End the maintenance now")
    async def end(interaction: discord.Interaction):
        await bot.answer(interaction, lambda service, by: service.end_maintenance(by))

    @tree.command(name="incidents", description="List the open incidents", guild=guild)
    async def incidents(interaction: discord.Interaction):
        async def run(service: Service, by: str) -> str:
            found = service.engine.open_incidents()
            url = f"https://discord.com/channels/{bot.config.guild_id}/{bot.config.channel_id}"
            return (
                "\n".join(
                    f"{'🔴' if i.critical else '🟠'} [#{i.id}]({url}/{i.message_id}) {service.engine.lead(i).summary}"
                    f" · since <t:{int(i.opened_at)}:R>"
                    for i in found[:15]
                )
                or "🟢 No open incidents."
            )

        await bot.answer(interaction, run)

    @tree.command(name="silence", description="Silence an alert by name", guild=guild)
    @app_commands.describe(alert="Alert name", length="For example 2h or 3d", reason="Stored with the silence")
    async def silence(interaction: discord.Interaction, alert: str, length: str, reason: str = ""):
        async def run(service: Service, by: str) -> str:
            return await service.silence_alert(alert, parse_duration(length), by, reason)

        await bot.answer(interaction, run)

    @silence.autocomplete("alert")
    async def alert_names(interaction: discord.Interaction, current: str):
        if not bot.allowed(interaction):
            return []
        names = {a.name for i in bot.service.engine.open_incidents() for a in i.active}
        return [
            app_commands.Choice(name=n[:100], value=n[:100]) for n in sorted(names) if current.lower() in n.lower()
        ][:25]

    @tree.command(name="unsilence", description="List the silences, or remove one", guild=guild)
    @app_commands.describe(silence="Leave empty to list them")
    async def unsilence(interaction: discord.Interaction, silence: str = ""):
        async def run(service: Service, by: str) -> str:
            if silence:
                return await service.unsilence(silence)
            return (
                "\n".join(
                    f"🔕 {describe(s)} · ends <t:{int(s.ends_at)}:R> · {s.comment}" for s in service.state.silences[:15]
                )
                or "Nothing is silenced."
            )

        await bot.answer(interaction, run)

    @unsilence.autocomplete("silence")
    async def silences(interaction: discord.Interaction, current: str):
        if not bot.allowed(interaction):
            return []
        found = [(f"{describe(s)} ({s.comment})"[:100], s.id) for s in bot.service.state.silences]
        return [app_commands.Choice(name=n, value=v) for n, v in found if current.lower() in n.lower()][:25]

    tree.add_command(maintenance)


def describe(silence) -> str:
    return next((m["value"] for m in silence.matchers if m["name"] == "alertname"), "?")
