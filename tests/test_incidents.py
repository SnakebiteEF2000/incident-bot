import json
import re
import unittest

from incident_bot.incidents import KEEP_RESOLVED, MISSING_GRACE, Engine, State, matcher

from .helpers import make_alert, make_config


class EngineTest(unittest.TestCase):
    def setUp(self):
        self.engine = Engine(make_config(), State())

    def open_ids(self):
        return [i.id for i in self.engine.open_incidents()]

    def test_same_area_within_the_window_is_one_incident(self):
        self.engine.apply("network", [make_alert("A")], [], 0)
        self.engine.apply("network", [make_alert("B")], [], 599)
        self.engine.apply("network", [make_alert("C")], [], 1300)
        self.assertEqual(self.open_ids(), [2, 1])
        self.assertEqual(len(self.engine.state.incidents[1].alerts), 2)

    def test_areas_stay_apart_without_a_cause(self):
        self.engine.apply("network", [make_alert("A")], [], 0)
        self.engine.apply("storage", [make_alert("B")], [], 10)
        self.assertEqual(self.open_ids(), [2, 1])

    def test_side_effects_join_their_cause_even_late(self):
        self.engine.apply("cluster", [make_alert("NodeRestarting")], [], 0)
        self.engine.apply("storage", [make_alert("VolumeDegraded")], [], 1500)
        self.engine.apply("network", [make_alert("LinkDown")], [], 1500)
        self.assertEqual(len(self.engine.state.incidents[1].alerts), 2)
        self.assertEqual(self.open_ids(), [2, 1])

    def test_cause_can_arrive_after_its_side_effects(self):
        self.engine.apply("storage", [make_alert("VolumeDegraded")], [], 0)
        self.engine.apply("cluster", [make_alert("NodeRestarting", "warning", 60)], [], 60)
        self.assertEqual(self.open_ids(), [1])
        self.assertEqual(self.engine.lead(self.engine.state.incidents[1]).name, "NodeRestarting")

    def test_standalone_alerts_attract_nothing(self):
        self.engine.apply("network", [make_alert("ApOffline", notify="daily")], [], 0)
        self.engine.apply("network", [make_alert("LinkDown")], [], 10)
        self.assertEqual(self.open_ids(), [2, 1])

    def test_repeated_notification_changes_nothing(self):
        self.engine.apply("network", [make_alert("A")], [], 0)
        incident = self.engine.state.incidents[1]
        incident.dirty, incident.timeline = False, []
        self.engine.apply("network", [make_alert("A")], [], 5000)
        self.assertEqual((incident.dirty, incident.timeline, self.open_ids()), (False, [], [1]))

    def test_resolves_only_when_everything_is(self):
        a, b = make_alert("A"), make_alert("B")
        self.engine.apply("network", [a, b], [], 0)
        self.engine.apply("network", [b], [a.fingerprint], 60)
        self.assertEqual(self.open_ids(), [1])
        self.engine.apply("network", [], [a.fingerprint, b.fingerprint], 120)
        self.assertEqual(self.open_ids(), [])
        self.assertEqual(self.engine.state.incidents[1].resolved_at, 120)

    def test_flapping_reopens_but_a_later_return_is_new(self):
        a = make_alert("A")
        self.engine.apply("network", [a], [], 0)
        self.engine.apply("network", [], [a.fingerprint], 60)
        self.engine.apply("network", [make_alert("A")], [], 300)
        self.assertEqual(self.open_ids(), [1])
        self.engine.apply("network", [], [a.fingerprint], 400)
        self.engine.apply("network", [make_alert("A")], [], 5000)
        self.assertEqual(self.open_ids(), [2])

    def test_new_pod_name_is_the_same_problem(self):
        old, new = make_alert("A", pod="x-1"), make_alert("A", pod="x-2")
        self.engine.apply("network", [old], [], 0)
        incident = self.engine.state.incidents[1]
        incident.timeline.clear()
        self.engine.apply("network", [new], [], 5000)
        self.engine.apply("network", [], [old.fingerprint], 5010)
        self.assertEqual((self.open_ids(), incident.timeline), ([1], []))

    def test_critical_pings_once_and_undoes_an_acknowledgement(self):
        self.engine.apply("network", [make_alert("A")], [], 0)
        incident = self.engine.state.incidents[1]
        self.assertFalse(incident.ping)
        incident.acked_by = "someone"
        self.engine.apply("network", [make_alert("B", "critical")], [], 60)
        self.assertEqual((incident.ping, incident.acked_by), (True, ""))
        incident.ping = False
        self.engine.apply("network", [make_alert("C", "critical")], [], 120)
        self.assertFalse(incident.ping)

    def test_alert_that_alertmanager_no_longer_knows_ends_after_a_grace_period(self):
        a = make_alert("A")
        self.engine.apply("network", [a], [], 0)
        self.engine.tick(60, set())
        self.engine.tick(120, None)  # Alertmanager not reachable proves nothing
        self.engine.tick(180, {a.fingerprint})  # back after its restart
        self.engine.tick(240, set())
        self.engine.tick(240 + MISSING_GRACE - 1, set())
        self.assertEqual(self.open_ids(), [1])
        self.engine.tick(240 + MISSING_GRACE, set())
        self.assertEqual(self.open_ids(), [])

    def test_reminders_stop_when_acknowledged(self):
        a = make_alert("A", "critical")
        self.engine.apply("network", [a], [], 0)
        incident = self.engine.state.incidents[1]
        incident.ping, incident.timeline = False, []
        self.engine.tick(4 * 3600, {a.fingerprint})
        self.assertEqual((incident.ping, len(incident.timeline)), (True, 1))
        incident.ping, incident.timeline, incident.acked_by = False, [], "me"
        self.engine.tick(8 * 3600, {a.fingerprint})
        self.assertEqual((incident.ping, incident.timeline), (False, []))

    def test_old_incidents_are_forgotten_once_published(self):
        a = make_alert("A")
        self.engine.apply("network", [a], [], 0)
        self.engine.apply("network", [], [a.fingerprint], 10)
        self.engine.tick(20 + KEEP_RESOLVED, set())
        self.assertIn(1, self.engine.state.incidents)
        self.engine.state.incidents[1].dirty = False
        self.engine.tick(20 + KEEP_RESOLVED, set())
        self.assertEqual(self.engine.state.incidents, {})

    def test_silence_covers_exactly_what_fires(self):
        self.engine.apply(
            "network",
            [make_alert("ApOffline", name="ap.1", pod="x"), make_alert("ApOffline", name="ap-2", pod="x")],
            [],
            0,
        )
        (found,) = self.engine.matchers(self.engine.state.incidents[1])
        by_name = {m["name"]: m for m in found}
        self.assertEqual(set(by_name), {"alertname", "name", "severity"})
        pattern = by_name["name"]["value"]
        self.assertTrue(by_name["name"]["isRegex"])
        self.assertTrue(re.fullmatch(pattern, "ap.1") and re.fullmatch(pattern, "ap-2"))
        self.assertIsNone(re.fullmatch(pattern, "apX1"))

    def test_single_value_is_not_a_regex(self):
        self.assertFalse(matcher("name", ["a.b"])["isRegex"])

    def test_state_survives_json(self):
        self.engine.apply("network", [make_alert("A", "critical")], [], 5)
        raw = json.loads(json.dumps(self.engine.state.to_dict()))
        self.assertEqual(State.from_dict(raw), self.engine.state)
