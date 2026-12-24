"""The incident model. Pure logic: no network, no Discord, time is always passed in."""

from dataclasses import asdict, dataclass, field

from .config import Config

MISSING_GRACE = 300  # Alertmanager forgets everything on a restart; vmalert/Prometheus re-send within minutes
KEEP_RESOLVED = 86400
MAX_TEXT = 500


@dataclass
class Alert:
    fingerprint: str
    name: str
    severity: str
    area: str
    labels: dict[str, str]
    summary: str
    description: str
    starts_at: float
    link: str = ""
    ended_at: float | None = None
    missing_since: float | None = None

    @property
    def active(self) -> bool:
        return self.ended_at is None


@dataclass
class Incident:
    id: int
    area: str
    opened_at: float
    joined_at: float  # when the last new alert came in; the correlation window starts here
    notified_at: float
    alerts: dict[str, Alert] = field(default_factory=dict)
    resolved_at: float | None = None
    acked_by: str = ""
    message_id: int | None = None
    thread_id: int | None = None
    # Not yet shown in Discord:
    dirty: bool = True
    ping: bool = False
    timeline: list[str] = field(default_factory=list)

    @property
    def active(self) -> list[Alert]:
        return [a for a in self.alerts.values() if a.active]

    @property
    def critical(self) -> bool:
        return any(a.severity == "critical" for a in self.active)

    def note(self, text: str) -> None:
        self.timeline.append(text)
        self.dirty = True


@dataclass
class Silence:
    id: str
    matchers: list[dict]
    ends_at: float
    created_at: float
    created_by: str
    comment: str
    incident_id: int | None = None
    until_resolved: bool = False


@dataclass
class Maintenance:
    silence_id: str
    started_at: float
    ends_at: float
    by: str
    reason: str
    message_id: int | None = None


@dataclass
class State:
    next_id: int = 1
    incidents: dict[int, Incident] = field(default_factory=dict)
    silences: list[Silence] = field(default_factory=list)
    maintenance: Maintenance | None = None

    def to_dict(self) -> dict:
        return asdict(self)

    @classmethod
    def from_dict(cls, raw: dict) -> "State":
        state = cls(next_id=raw.get("next_id", 1))
        for item in raw.get("incidents", {}).values():
            alerts = {k: Alert(**a) for k, a in item["alerts"].items()}
            state.incidents[item["id"]] = Incident(**{**item, "alerts": alerts})
        state.silences = [Silence(**s) for s in raw.get("silences", [])]
        if raw.get("maintenance"):
            state.maintenance = Maintenance(**raw["maintenance"])
        return state


class Engine:
    def __init__(self, config: Config, state: State):
        self.config = config
        self.state = state

    # --- alerts coming in ------------------------------------------------------------------

    def apply(self, area: str, firing: list[Alert], resolved: list[str], now: float) -> None:
        """One Alertmanager notification: alerts that fire, fingerprints that ended."""
        touched: set[int] = set()
        # Most severe first, so that a new incident is named after what matters.
        for alert in sorted(firing, key=lambda a: (a.severity != "critical", a.starts_at)):
            alert.area = area
            touched.add(self._fire(alert, now).id)
        for fingerprint in resolved:
            for incident in self.open_incidents():
                alert = incident.alerts.get(fingerprint)
                if alert and alert.active:
                    self._end(incident, alert, now)
                    touched.add(incident.id)
        self._close_finished(now)

    def _fire(self, alert: Alert, now: float) -> Incident:
        incident = self._find_known(alert, now)
        if incident is None:
            incident = self._find_related(alert, now) or self._open(alert, now)
        was_critical = incident.critical
        moved = self._twin_active(incident, alert)
        old = incident.alerts.get(alert.fingerprint)
        incident.alerts[alert.fingerprint] = alert
        if old and old.active:
            if old.summary != alert.summary or old.description != alert.description:
                incident.dirty = True
            return incident
        if moved:  # the same problem under a new pod name is not news
            incident.dirty = True
            return incident
        if incident.resolved_at is not None:
            incident.resolved_at = None
            incident.acked_by = ""
            incident.note("🔁 Back again: the incident is open again")
        incident.joined_at = now
        incident.note(f"{icon(alert.severity)} {alert.summary}")
        if alert.severity == "critical" and not was_critical:
            incident.ping = True
            incident.acked_by = ""  # acknowledging a warning says nothing about a critical alert
            incident.notified_at = now
        return incident

    def _find_known(self, alert: Alert, now: float) -> Incident | None:
        """An incident that already has this alert, also under a new pod name."""
        identity = self._identity(alert)
        for incident in sorted(self.state.incidents.values(), key=lambda i: -i.id):
            if incident.resolved_at is not None and now - incident.resolved_at > self.config.window:
                continue
            if alert.fingerprint in incident.alerts:
                return incident
            if any(self._identity(a) == identity for a in incident.alerts.values()):
                return incident
        return None

    def _find_related(self, alert: Alert, now: float) -> Incident | None:
        if self._standalone(alert):
            return None
        candidates = [i for i in self.open_incidents() if not all(self._standalone(a) for a in i.alerts.values())]
        for cause in self.config.causes:
            for incident in candidates:
                if alert.area in cause.areas and any(a.name == cause.alert for a in incident.active):
                    return incident
        for incident in candidates:
            if now - incident.joined_at > self.config.window:
                continue
            if incident.area == alert.area:
                return incident
            # The cause can also arrive after its side effects.
            if any(alert.name == c.alert and incident.area in c.areas for c in self.config.causes):
                return incident
        return None

    def _open(self, alert: Alert, now: float) -> Incident:
        incident = Incident(self.state.next_id, alert.area, now, now, now)
        self.state.next_id += 1
        self.state.incidents[incident.id] = incident
        return incident

    def _end(self, incident: Incident, alert: Alert, now: float) -> None:
        alert.ended_at = now
        if self._twin_active(incident, alert):
            incident.dirty = True
        else:
            incident.note(f"✅ {alert.summary}")

    def _close_finished(self, now: float) -> None:
        for incident in self.open_incidents():
            if not incident.active:
                incident.resolved_at = now
                incident.note("🟢 Everything is resolved")

    # --- once a minute ---------------------------------------------------------------------

    def tick(self, now: float, known: set[str] | None) -> None:
        """`known`: fingerprints Alertmanager has right now, None if it could not be asked."""
        if known is not None:
            # Alertmanager does not send "resolved" for silenced alerts, so look for ourselves.
            for incident in self.open_incidents():
                for alert in incident.active:
                    if alert.fingerprint in known:
                        alert.missing_since = None
                    elif alert.missing_since is None:
                        alert.missing_since = now
                    elif now - alert.missing_since >= MISSING_GRACE:
                        self._end(incident, alert, now)
            self._close_finished(now)
        for incident in self.open_incidents():
            wait = self.config.remind_critical if incident.critical else self.config.remind_warning
            if now - incident.notified_at < wait:
                continue
            incident.notified_at = now
            if not incident.acked_by and not self.silenced(incident):
                incident.note("⏰ Still open and not acknowledged")
                incident.ping = incident.critical
        for incident in list(self.state.incidents.values()):
            done = incident.resolved_at is not None and now - incident.resolved_at > KEEP_RESOLVED
            if done and not incident.dirty:
                del self.state.incidents[incident.id]

    # --- queries ---------------------------------------------------------------------------

    def open_incidents(self) -> list[Incident]:
        return [i for i in sorted(self.state.incidents.values(), key=lambda i: -i.id) if i.resolved_at is None]

    def silenced(self, incident: Incident) -> list[Silence]:
        return [s for s in self.state.silences if s.incident_id == incident.id]

    def lead(self, incident: Incident) -> Alert:
        """The alert an incident is named after: critical, then a known cause, then the oldest."""
        causes = {c.alert for c in self.config.causes}
        alerts = incident.active or list(incident.alerts.values())
        return min(alerts, key=lambda a: (a.severity != "critical", a.name not in causes, a.starts_at))

    def matchers(self, incident: Incident) -> list[list[dict]]:
        """One set of silence matchers per alert name: exactly what fires now, without volatile labels."""
        by_name: dict[str, list[Alert]] = {}
        for alert in incident.active:
            by_name.setdefault(alert.name, []).append(alert)
        result = []
        for name, alerts in sorted(by_name.items()):
            stable = [self._stable(a) for a in alerts]
            shared = set.intersection(*(set(s) for s in stable)) - {"alertname"}
            matchers = [matcher("alertname", [name])]
            matchers += [matcher(label, sorted({s[label] for s in stable})) for label in sorted(shared)]
            result.append(matchers)
        return result

    def _stable(self, alert: Alert) -> dict[str, str]:
        return {k: v for k, v in alert.labels.items() if k not in self.config.volatile_labels}

    def _identity(self, alert: Alert) -> tuple:
        return (alert.name, *sorted(self._stable(alert).items()))

    def _twin_active(self, incident: Incident, alert: Alert) -> bool:
        identity = self._identity(alert)
        return any(a.fingerprint != alert.fingerprint and self._identity(a) == identity for a in incident.active)

    def _standalone(self, alert: Alert) -> bool:
        return any(alert.labels.get(k) == v for k, v in self.config.standalone.items())


def matcher(name: str, values: list[str]) -> dict:
    if len(values) == 1:
        return {"name": name, "value": values[0], "isRegex": False, "isEqual": True}
    return {"name": name, "value": "|".join(_quote(v) for v in values), "isRegex": True, "isEqual": True}


def _quote(text: str) -> str:
    # re.escape also escapes spaces and dashes, which RE2 (Go) rejects outside of its own set.
    return "".join("\\" + c if c in r"\.+*?()|[]{}^$" else c for c in text)


def icon(severity: str) -> str:
    return "🔴" if severity == "critical" else "🟠"
