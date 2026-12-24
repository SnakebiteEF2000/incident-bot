"""The edges: config file, HTTP, Alertmanager payloads, cards, and what is sent to Discord."""

import types
import unittest
from pathlib import Path

import discord
from aiohttp.test_utils import TestClient, TestServer

from incident_bot import config
from incident_bot.discord_bot import IncidentBot
from incident_bot.incidents import State
from incident_bot.render import incident_card, maintenance_card
from incident_bot.service import Service
from incident_bot.web import create_app

from .helpers import CONFIG, FakeAlertmanager, FakePublisher, MemoryStore, make_alert, make_config

PAYLOAD = {
    "version": "4",
    "status": "firing",
    "receiver": "network",
    "alerts": [
        {
            "status": "firing",
            "fingerprint": "f1",
            "startsAt": "2026-01-01T00:00:00.123Z",
            "endsAt": "0001-01-01T00:00:00Z",
            "labels": {"alertname": "LinkDown", "severity": "critical"},
            "annotations": {"summary": "Link 1 is down"},
        },
        {
            "status": "resolved",
            "fingerprint": "f2",
            "startsAt": "2026-01-01T00:00:00Z",
            "endsAt": "2026-01-01T00:01:00Z",
            "labels": {"alertname": "LinkDown"},
            "annotations": {},
        },
    ],
}
AUTH = {"Authorization": "Bearer secret"}


class ConfigTest(unittest.TestCase):
    def test_example_is_valid(self):
        cfg = config.load(str(Path(__file__).parent.parent / "examples" / "config.yaml"))
        self.assertTrue(cfg.allowed_users)

    def test_mistakes_are_reported(self):
        for bad in (
            {"correlatoin": {}},
            {"silences": {"maximum": "1d"}},
            {"silences": {"max": "soon"}},
            {"discord": {"guild_id": 1, "channel_id": 2, "allowed_users": []}},
        ):
            with self.assertRaises(ValueError, msg=bad):
                config.from_dict({**CONFIG, **bad})

    def test_durations(self):
        self.assertEqual(config.parse_duration("1h30m"), 5400)
        for bad in ("", "0m", "5", "-1h", "1h 30"):
            with self.assertRaises(ValueError, msg=bad):
                config.parse_duration(bad)


class WebTest(unittest.IsolatedAsyncioTestCase):
    async def asyncSetUp(self):
        self.discord = FakePublisher()
        self.service = Service(make_config(), State(), MemoryStore(), FakeAlertmanager(), self.discord)
        self.client = TestClient(TestServer(create_app(self.service, self.discord, "secret")))
        await self.client.start_server()
        self.addAsyncCleanup(self.client.close)

    async def test_webhook_opens_an_incident(self):
        r = await self.client.post("/alerts/network", json=PAYLOAD, headers=AUTH)
        self.assertEqual(r.status, 200)
        (incident,) = self.service.engine.open_incidents()
        self.assertEqual([a.summary for a in incident.active], ["Link 1 is down"])

    async def test_everything_that_changes_something_needs_the_token(self):
        for path in ("/alerts/network", "/maintenance/start", "/maintenance/end"):
            for headers in ({}, {"Authorization": "Bearer wrong"}):
                self.assertEqual((await self.client.post(path, json=PAYLOAD, headers=headers)).status, 401)
        self.assertEqual(self.service.engine.open_incidents(), [])

    async def test_garbage_is_a_client_error(self):
        for body in ("nonsense", "[]", '{"alerts": [{}]}'):
            with self.assertLogs(level="WARNING"):
                self.assertEqual((await self.client.post("/alerts/x", data=body, headers=AUTH)).status, 400)

    async def test_maintenance(self):
        r = await self.client.post("/maintenance/start", json={"length": "1h", "reason": "upgrade"}, headers=AUTH)
        self.assertEqual(r.status, 200)
        self.assertEqual(self.service.state.maintenance.reason, "upgrade")
        self.assertEqual((await self.client.post("/maintenance/end", json={}, headers=AUTH)).status, 200)
        self.assertEqual((await self.client.post("/maintenance/end", json={}, headers=AUTH)).status, 400)
        self.assertEqual((await self.client.post("/maintenance/start", json={}, headers=AUTH)).status, 400)

    async def test_metrics(self):
        await self.client.post("/alerts/network", json=PAYLOAD, headers=AUTH)
        self.discord.ready = False
        text = await (await self.client.get("/metrics")).text()
        self.assertIn("incident_bot_discord_connected 0\n", text)
        self.assertIn('incident_bot_open_incidents{severity="critical"} 1\n', text)


class DiscordTest(unittest.IsolatedAsyncioTestCase):
    async def asyncSetUp(self):
        self.config = make_config()
        self.bot = IncidentBot(self.config)
        self.am = FakeAlertmanager()
        self.service = self.bot.service = Service(self.config, State(), MemoryStore(), self.am, FakePublisher())

    def card(self, incident_id=1):
        return incident_card(self.service.engine, self.service.state.incidents[incident_id], self.config)

    def buttons(self, incident_id=1):
        view = self.bot._view(self.service.state.incidents[incident_id])
        return [item.item.custom_id.rsplit(":", 1)[1] for item in view.children]

    async def test_card_and_buttons_follow_the_incident(self):
        await self.service.receive("network", [make_alert("A"), make_alert("B", "critical")], [])
        self.assertEqual(self.card().title, "🔴 CRITICAL Network: B summary (+1 more)")
        self.assertEqual(self.buttons(), ["ack", "1h", "4h", "resolved"])
        await self.service.acknowledge(1, "me")
        await self.service.silence_incident(1, 3600, "me")
        self.assertEqual(self.buttons(), ["unsilence"])
        self.assertIn("Acknowledged by me", self.card().body)
        await self.service.receive("network", [], list(self.service.state.incidents[1].alerts))
        self.assertTrue(self.card().title.startswith("✅ Network"))
        self.assertEqual(self.buttons(), [])

    async def test_long_text_fits_discord(self):
        alerts = [make_alert(f"Alert{i}") for i in range(60)]
        for alert in alerts:
            alert.summary = alert.description = "x" * 500
        await self.service.receive("network", alerts, [])
        card = self.card()
        self.assertLessEqual(len(card.title), 256)
        self.assertLessEqual(len(card.title) + len(card.body) + len(card.footer), 6000)

    async def test_maintenance_card(self):
        await self.service.start_maintenance(3600, "me", "upgrade")
        self.assertIn("upgrade", maintenance_card(self.service.state.maintenance, "").title)
        self.assertIn("over", maintenance_card(self.service.state.maintenance, "Ended by me").title)

    async def test_commands_are_registered_for_the_guild_only(self):
        self.assertEqual(
            {c.name for c in self.bot.tree.get_commands(guild=discord.Object(1))},
            {"maintenance", "incidents", "silence", "unsilence"},
        )
        self.assertEqual(self.bot.tree.get_commands(), [])

    def interaction(self, user_id, guild_id=1):
        sent = []

        async def send(text, ephemeral):
            sent.append((text, ephemeral))

        async def defer(ephemeral, thinking):
            pass

        return types.SimpleNamespace(
            user=types.SimpleNamespace(id=user_id, display_name="me"),
            guild_id=guild_id,
            sent=sent,
            response=types.SimpleNamespace(send_message=send, defer=defer),
            followup=types.SimpleNamespace(send=send),
        )

    async def test_only_the_allowed_user_in_the_right_server(self):
        await self.service.receive("network", [make_alert("A")], [])
        for user, guild in ((43, 1), (42, 9)):
            interaction = self.interaction(user, guild)
            with self.assertLogs(level="WARNING"):
                await self.bot.answer(interaction, lambda service, by: service.acknowledge(1, by))
            self.assertEqual(self.service.state.incidents[1].acked_by, "")
            self.assertEqual(interaction.sent, [("You are not allowed to use this bot.", True)])
        await self.bot.answer(self.interaction(42), lambda service, by: service.acknowledge(1, by))
        self.assertEqual(self.service.state.incidents[1].acked_by, "me")
