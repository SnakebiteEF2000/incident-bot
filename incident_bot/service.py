"""Everything the bot can do, behind one lock. Discord buttons, commands, the HTTP API and the CLI all end up here."""

import asyncio
import logging
import time
from collections import Counter
from typing import Protocol

from .alertmanager import Alertmanager
from .config import Config
from .incidents import Alert, Engine, Incident, Maintenance, Silence, State, matcher

log = logging.getLogger(__name__)
RENEW_FOR = 4 * 3600  # "until resolved" is a short silence that is renewed, so it ends by itself if the bot dies
RENEW_BEFORE = 3600


class UserError(Exception):
    """Something the person who asked can fix; shown to them as is."""


class Publisher(Protocol):
    """The Discord side."""

    ready: bool

    async def publish(self, incident: Incident) -> None: ...
    async def publish_maintenance(self, maintenance: Maintenance, note: str) -> None: ...


class Service:
    def __init__(
        self, config: Config, state: State, store, alertmanager: Alertmanager, publisher: Publisher, clock=time.time
    ):
        self.config = config
        self.state = state
        self.engine = Engine(config, state)
        self.errors: Counter[str] = Counter()
        self.webhooks = 0
        self._store = store
        self._am = alertmanager
        self._publisher = publisher
        self._now = clock
        self._lock = asyncio.Lock()
        self._save_lock = asyncio.Lock()
        self._wake = asyncio.Event()

    # --- alerts ----------------------------------------------------------------------------

    async def receive(self, area: str, firing: list[Alert], resolved: list[str]) -> None:
        async with self._lock:
            self.webhooks += 1
            self.engine.apply(area, firing, resolved, self._now())
            await self._save()  # fails the webhook if it fails: Alertmanager then retries
        self._wake.set()

    # --- incidents -------------------------------------------------------------------------

    def incident(self, incident_id: int, need_open: bool = True) -> Incident:
        incident = self.state.incidents.get(incident_id)
        if incident is None:
            raise UserError(f"Incident #{incident_id} is no longer stored.")
        if need_open and incident.resolved_at is not None:
            raise UserError(f"Incident #{incident_id} is already resolved.")
        return incident

    async def acknowledge(self, incident_id: int, by: str) -> str:
        async with self._lock:
            incident = self.incident(incident_id)
            incident.acked_by = by
            incident.ping = False
            incident.note(f"👀 Acknowledged by {by}")
            await self._saved()
        return f"Acknowledged #{incident_id}. No more reminders unless something critical is added."

    async def silence_incident(self, incident_id: int, seconds: int | None, by: str) -> str:
        """seconds=None: until the incident is resolved."""
        async with self._lock:
            incident = self.incident(incident_id)
            await self._drop_silences(self.engine.silenced(incident))
            now = self._now()
            for matchers in self.engine.matchers(incident):
                await self._add_silence(
                    matchers,
                    now,
                    now + (seconds or RENEW_FOR),
                    by,
                    f"incident #{incident_id}",
                    incident_id=incident_id,
                    until_resolved=seconds is None,
                )
            until = f"until <t:{int(now + seconds)}:t>" if seconds else "until resolved"
            incident.note(f"🔕 Silenced {until} by {by}")
            await self._saved()
        return f"Silenced #{incident_id} {until}. Only the alerts that fire now; anything new still gets through."

    async def unsilence_incident(self, incident_id: int, by: str) -> str:
        async with self._lock:
            incident = self.incident(incident_id)
            silences = self.engine.silenced(incident)
            if not silences:
                raise UserError(f"Incident #{incident_id} is not silenced.")
            await self._drop_silences(silences)
            incident.note(f"🔔 Silence removed by {by}")
            await self._saved()
        return f"Removed the silence of #{incident_id}."

    # --- silences by alert name ------------------------------------------------------------

    async def silence_alert(self, name: str, seconds: int, by: str, reason: str) -> str:
        if not name.strip():
            raise UserError("Which alert?")
        if seconds > self.config.max_silence:
            raise UserError(f"The longest silence is {duration(self.config.max_silence)}.")
        async with self._lock:
            now = self._now()
            await self._add_silence([matcher("alertname", [name.strip()])], now, now + seconds, by, reason or "manual")
            await self._saved()
        return f"Silenced every `{name.strip()}` until <t:{int(now + seconds)}:f>."

    async def unsilence(self, silence_id: str) -> str:
        async with self._lock:
            found = [s for s in self.state.silences if s.id == silence_id]
            if not found:
                raise UserError("That silence does not exist any more.")
            await self._drop_silences(found)
            for incident in self.engine.open_incidents():
                if incident.id == found[0].incident_id:
                    incident.dirty = True
            await self._saved()
        return "Removed the silence."

    # --- maintenance -----------------------------------------------------------------------

    async def start_maintenance(self, seconds: int, by: str, reason: str) -> str:
        if seconds > self.config.max_maintenance:
            raise UserError(f"The longest maintenance is {duration(self.config.max_maintenance)}.")
        async with self._lock:
            now, running = self._now(), self.state.maintenance
            silence_id = await self._am.put_silence(
                [matcher("severity", ["warning"])],
                now,
                now + seconds,
                by,
                f"maintenance: {reason}",
                running.silence_id if running else "",
            )
            self.state.maintenance = Maintenance(
                silence_id,
                running.started_at if running else now,
                now + seconds,
                by,
                reason,
                running.message_id if running else None,
            )
            await self._saved()
            await self._show_maintenance("")
        return f"Maintenance until <t:{int(now + seconds)}:t>. Warnings are silent, critical alerts are not."

    async def end_maintenance(self, by: str) -> str:
        async with self._lock:
            if self.state.maintenance is None:
                raise UserError("No maintenance is running.")
            await self._am.expire_silence(self.state.maintenance.silence_id)
            await self._finish_maintenance(f"Ended by {by}")
        return "Maintenance ended. Whatever is still broken is reported in a few minutes."

    async def _finish_maintenance(self, note: str) -> None:
        await self._show_maintenance(note)
        self.state.maintenance = None
        await self._saved()

    async def _show_maintenance(self, note: str) -> None:
        # Only the notice: the maintenance itself must work without Discord.
        try:
            await self._publisher.publish_maintenance(self.state.maintenance, note)
            await self._save()
        except Exception:
            self._failed("discord")

    # --- background work -------------------------------------------------------------------

    async def run_publisher(self) -> None:
        """Shows changed incidents in Discord; whatever fails is tried again 30 s later."""
        while True:
            try:
                await asyncio.wait_for(self._wake.wait(), timeout=30)
            except TimeoutError:
                pass
            self._wake.clear()
            await self.publish_changes()

    async def publish_changes(self) -> None:
        if not self._publisher.ready:
            return
        # Without the lock: Discord can be slow (rate limits), and alerts must still get in. A change made meanwhile
        # sets `dirty` again and is published next.
        changed = [i for i in sorted(self.state.incidents.values(), key=lambda i: i.id) if i.dirty]
        for incident in changed:
            incident.dirty = False
            try:
                await self._publisher.publish(incident)
            except Exception:
                incident.dirty = True
                self._failed("discord")
        if changed:
            try:
                await self._save()
            except Exception:
                self._failed("store")

    async def run_housekeeping(self) -> None:
        while True:
            await asyncio.sleep(60)
            try:
                await self.housekeeping()
            except Exception:
                self._failed("housekeeping")

    async def housekeeping(self) -> None:
        async with self._lock:
            now, known = self._now(), None
            try:
                known = await self._am.fingerprints()
                await self._check_silences(now, await self._am.silences())
            except Exception:
                self._failed("alertmanager")
            self.engine.tick(now, known)
            maintenance = self.state.maintenance
            if maintenance and now >= maintenance.ends_at:
                await self._finish_maintenance("Ended: time is up")
            await self._save()
        self._wake.set()

    async def _check_silences(self, now: float, existing: dict[str, dict]) -> None:
        """Ends, renews and restores silences. Alertmanager loses them on a restart if it has no volume."""
        for silence in list(self.state.silences):
            incident = self.state.incidents.get(silence.incident_id) if silence.incident_id else None
            closed = silence.incident_id is not None and (incident is None or incident.resolved_at is not None)
            remote = existing.get(silence.id)
            removed_elsewhere = remote is not None and remote["status"]["state"] == "expired"
            if closed:
                await self._drop_silences([silence])
                continue
            limit = silence.created_at + self.config.max_silence
            renew = silence.until_resolved and now < limit and silence.ends_at - now < RENEW_BEFORE
            if renew and not removed_elsewhere:
                silence.ends_at = min(now + RENEW_FOR, limit)
                await self._put(silence, now, silence.id if remote else "")
            elif removed_elsewhere or now >= silence.ends_at:
                self.state.silences.remove(silence)
                if incident and not self.engine.silenced(incident):
                    incident.note("🔔 The silence ended, still firing")
            elif remote is None:
                await self._put(silence, now)
        maintenance = self.state.maintenance
        if maintenance and now < maintenance.ends_at and maintenance.silence_id not in existing:
            maintenance.silence_id = await self._am.put_silence(
                [matcher("severity", ["warning"])],
                now,
                maintenance.ends_at,
                maintenance.by,
                f"maintenance: {maintenance.reason}",
            )

    async def _put(self, silence: Silence, now: float, silence_id: str = "") -> None:
        silence.id = await self._am.put_silence(
            silence.matchers, now, silence.ends_at, silence.created_by, silence.comment, silence_id
        )

    async def _add_silence(self, matchers, start, end, by, comment, **extra) -> None:
        silence_id = await self._am.put_silence(matchers, start, end, by, comment)
        self.state.silences.append(Silence(silence_id, matchers, end, start, by, comment, **extra))

    async def _drop_silences(self, silences: list[Silence]) -> None:
        for silence in silences:
            await self._am.expire_silence(silence.id)
            self.state.silences.remove(silence)

    async def _save(self) -> None:
        async with self._save_lock:  # one at a time, so an older state never overwrites a newer one
            await self._store.save(self.state)

    async def _saved(self) -> None:
        await self._save()
        self._wake.set()

    def _failed(self, what: str) -> None:
        self.errors[what] += 1
        log.exception("%s failed", what)


def duration(seconds: float) -> str:
    minutes = max(0, int(seconds // 60))
    days, rest = divmod(minutes, 1440)
    hours, minutes = divmod(rest, 60)
    parts = [f"{n} {unit}" for n, unit in ((days, "d"), (hours, "h"), (minutes, "min")) if n]
    return " ".join(parts[:2]) or "under 1 min"
