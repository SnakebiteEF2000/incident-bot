from incident_bot.config import from_dict
from incident_bot.incidents import Alert

CONFIG = {
    "discord": {"guild_id": 1, "channel_id": 2, "allowed_users": [42]},
    "alertmanager": {"url": "http://alertmanager:9093"},
    "areas": {"network": {"title": "Network", "url": "https://grafana.example.com/d/network"}},
    "correlation": {
        "window": "10m",
        "causes": [{"alert": "NodeRestarting", "areas": ["storage", "cluster"]}],
        "standalone": {"notify": "daily"},
    },
}


def make_config(**changes):
    return from_dict({**CONFIG, **changes})


def make_alert(name, severity="warning", start=0.0, /, **labels):
    labels = {"alertname": name, "severity": severity, **labels}
    key = ",".join(f"{k}={v}" for k, v in sorted(labels.items()))
    return Alert(key, name, severity, "", labels, f"{name} summary", f"{name} description", start)


class MemoryStore:
    def __init__(self):
        self.saves = 0
        self.fail = False

    async def save(self, state):
        if self.fail:
            raise OSError("disk full")
        state.to_dict()
        self.saves += 1


class FakeAlertmanager:
    def __init__(self):
        self.alerts = set()
        self.store = {}
        self.counter = 0

    async def fingerprints(self):
        return set(self.alerts)

    async def silences(self):
        return dict(self.store)

    async def put_silence(self, matchers, start, end, by, comment, silence_id=""):
        if silence_id not in self.store:
            self.counter += 1
            silence_id = f"s{self.counter}"
        self.store[silence_id] = {"id": silence_id, "matchers": matchers, "end": end, "status": {"state": "active"}}
        return silence_id

    async def expire_silence(self, silence_id):
        if silence_id in self.store:
            self.store[silence_id]["status"]["state"] = "expired"

    def active(self):
        return [s for s in self.store.values() if s["status"]["state"] == "active"]


class FakePublisher:
    def __init__(self):
        self.ready = True
        self.fail = False
        self.published = []
        self.notes = []

    async def publish(self, incident):
        if self.fail:
            raise ConnectionError("Discord is down")
        self.published.append(incident.id)
        incident.timeline.clear()
        incident.ping = False

    async def publish_maintenance(self, maintenance, note):
        if self.fail:
            raise ConnectionError("Discord is down")
        maintenance.message_id = 7
        self.notes.append(note)
