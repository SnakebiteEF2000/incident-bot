import unittest

from incident_bot.incidents import State
from incident_bot.service import RENEW_FOR, Service, UserError, duration

from .helpers import FakeAlertmanager, FakePublisher, MemoryStore, make_alert, make_config


class ServiceTest(unittest.IsolatedAsyncioTestCase):
    async def asyncSetUp(self):
        self.now = 1000.0
        self.am, self.discord, self.store = FakeAlertmanager(), FakePublisher(), MemoryStore()
        self.service = Service(make_config(), State(), self.store, self.am, self.discord, clock=lambda: self.now)
        self.alert = make_alert("LinkDown", port="1", pod="exporter-1")
        self.am.alerts = {self.alert.fingerprint}
        await self.service.receive("network", [self.alert], [])
        self.incident = self.service.state.incidents[1]

    async def resolve(self):
        await self.service.receive("network", [], [self.alert.fingerprint])

    async def test_failed_publish_is_retried(self):
        self.discord.fail = True
        with self.assertLogs(level="ERROR"):
            await self.service.publish_changes()
        self.assertTrue(self.incident.dirty)
        self.discord.fail = False
        await self.service.publish_changes()
        await self.service.publish_changes()
        self.assertEqual(self.discord.published, [1])

    async def test_nothing_is_lost_while_discord_is_disconnected(self):
        self.discord.ready = False
        await self.service.publish_changes()
        self.assertTrue(self.incident.dirty)

    async def test_a_webhook_that_cannot_be_stored_fails(self):
        self.store.fail = True
        with self.assertRaises(OSError):
            await self.service.receive("network", [make_alert("B")], [])

    async def test_silence_and_unsilence(self):
        await self.service.silence_incident(1, 3600, "me")
        (silence,) = self.am.active()
        self.assertEqual({m["name"] for m in silence["matchers"]}, {"alertname", "port", "severity"})
        self.assertEqual(silence["end"], self.now + 3600)
        await self.service.silence_incident(1, 7200, "me")  # replaces the first one
        self.assertEqual(len(self.am.active()), 1)
        await self.service.unsilence_incident(1, "me")
        self.assertEqual(self.am.active(), [])
        with self.assertRaises(UserError):
            await self.service.unsilence_incident(1, "me")

    async def test_until_resolved_is_renewed_then_removed(self):
        await self.service.silence_incident(1, None, "me")
        self.now += RENEW_FOR - 600
        await self.service.housekeeping()
        (silence,) = self.am.active()
        self.assertEqual(silence["end"], self.now + RENEW_FOR)
        await self.resolve()
        await self.service.housekeeping()
        self.assertEqual((self.am.active(), self.service.state.silences), ([], []))

    async def test_until_resolved_still_ends_one_day(self):
        await self.service.silence_incident(1, None, "me")
        for _ in range(8 * 24):
            self.now += 3600
            await self.service.housekeeping()
        self.assertEqual(self.service.state.silences, [])

    async def test_silences_are_restored_after_alertmanager_lost_them(self):
        await self.service.silence_incident(1, 7200, "me")
        await self.service.start_maintenance(3600, "me", "upgrade")
        self.am.store.clear()
        self.now += 60
        await self.service.housekeeping()
        self.assertEqual(len(self.am.active()), 2)
        self.assertIn(self.service.state.silences[0].id, self.am.store)

    async def test_silence_removed_in_alertmanager_is_not_restored(self):
        await self.service.silence_incident(1, None, "me")
        await self.am.expire_silence(self.service.state.silences[0].id)
        await self.service.housekeeping()
        self.assertEqual((self.am.active(), self.service.state.silences), ([], []))

    async def test_maintenance_silences_warnings_only_and_ends_by_itself(self):
        await self.service.start_maintenance(3600, "me", "upgrade")
        (silence,) = self.am.active()
        self.assertEqual([(m["name"], m["value"]) for m in silence["matchers"]], [("severity", "warning")])
        self.now += 3600
        await self.service.housekeeping()
        self.assertIsNone(self.service.state.maintenance)
        self.assertEqual(self.discord.notes, ["", "Ended: time is up"])

    async def test_maintenance_can_be_extended_but_is_capped(self):
        await self.service.start_maintenance(3600, "me", "upgrade")
        await self.service.start_maintenance(7200, "me", "upgrade")
        self.assertEqual(len(self.am.active()), 1)
        with self.assertRaises(UserError):
            await self.service.start_maintenance(5 * 3600, "me", "")

    async def test_maintenance_works_without_discord(self):
        self.discord.fail = True
        with self.assertLogs(level="ERROR"):
            await self.service.start_maintenance(3600, "me", "")
            await self.service.end_maintenance("me")
        self.assertEqual(self.am.active(), [])
        self.assertIsNone(self.service.state.maintenance)

    async def test_resolved_incidents_take_no_actions(self):
        await self.resolve()
        for action in (self.service.acknowledge(1, "me"), self.service.silence_incident(1, 60, "me")):
            with self.assertRaises(UserError):
                await action

    async def test_silence_by_name_is_capped(self):
        await self.service.silence_alert("LinkDown", 3600, "me", "")
        with self.assertRaises(UserError):
            await self.service.silence_alert("LinkDown", 8 * 86400, "me", "")
        await self.service.unsilence(self.service.state.silences[0].id)
        self.assertEqual(self.am.active(), [])

    def test_duration(self):
        self.assertEqual([duration(s) for s in (5, 60, 3660, 90000)], ["under 1 min", "1 min", "1 h 1 min", "1 d 1 h"])
