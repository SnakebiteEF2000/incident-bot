"""What an incident looks like. Plain text and numbers, so it can be tested without Discord."""

from dataclasses import dataclass

from .config import Config
from .incidents import Engine, Incident, Maintenance, icon
from .service import duration

RED, ORANGE, GREEN, BLUE = 0xD83C3E, 0xE67E22, 0x2ECC71, 0x3498DB
MAX_ALERTS = 8


@dataclass
class Card:
    title: str
    body: str
    color: int
    footer: str = ""


def incident_card(engine: Engine, incident: Incident, config: Config) -> Card:
    area = config.area(incident.area)
    lead = engine.lead(incident)
    resolved = incident.resolved_at is not None
    alerts = incident.active or list(incident.alerts.values())
    more = len(alerts) - 1
    title = f"{area.title}: {lead.summary}" + (f" (+{more} more)" if more else "")
    if resolved:
        title, color = f"✅ {title}", GREEN
    elif incident.critical:
        title, color = f"🔴 CRITICAL {title}", RED
    else:
        title, color = f"🟠 {title}", ORANGE

    lines = []
    if resolved:
        lines += [
            f"Resolved <t:{int(incident.resolved_at)}:R> after {duration(incident.resolved_at - incident.opened_at)}.",
            "",
        ]
    else:
        if lead.description:
            lines += [lead.description, ""]
        shown = sorted(alerts, key=lambda a: (a is not lead, a.severity != "critical", a.starts_at))
        for alert in shown[:MAX_ALERTS]:
            lines.append(f"{icon(alert.severity)} {alert.summary} · <t:{int(alert.starts_at)}:R>")
        if len(shown) > MAX_ALERTS:
            lines.append(f"… and {len(shown) - MAX_ALERTS} more")
        ended = len(incident.alerts) - len(alerts)
        if ended:
            lines.append(f"✅ {ended} already resolved")
        lines.append("")
        silences = engine.silenced(incident)
        if silences:
            forever = any(s.until_resolved for s in silences)
            lines.append(
                "🔕 Silenced "
                + ("until resolved" if forever else f"until <t:{int(min(s.ends_at for s in silences))}:t>")
            )
        if incident.acked_by:
            lines.append(f"👀 Acknowledged by {incident.acked_by}")
    if area.url:
        lines.append(f"[Dashboard]({area.url})")
    names = ", ".join(sorted({a.name for a in incident.alerts.values()}))
    return Card(title[:256], "\n".join(lines).strip()[:4000], color, f"#{incident.id} · {names}"[:200])


def maintenance_card(maintenance: Maintenance, note: str) -> Card:
    reason = maintenance.reason or "no reason given"
    if note:
        return Card(f"🛠️ Maintenance over: {reason}"[:256], f"{note}. Alerts are back to normal.", GREEN)
    body = (
        f"Until <t:{int(maintenance.ends_at)}:t> (<t:{int(maintenance.ends_at)}:R>), started by {maintenance.by}.\n"
        "Warnings are silent, critical alerts are not."
    )
    return Card(f"🛠️ Maintenance: {reason}"[:256], body, BLUE)
