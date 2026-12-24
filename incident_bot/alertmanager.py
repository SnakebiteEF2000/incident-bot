"""Alertmanager: read its webhook payload, and use its v2 API for alerts and silences."""

from datetime import UTC, datetime

import aiohttp

from .incidents import MAX_TEXT, Alert

TIMEOUT = aiohttp.ClientTimeout(total=10)


def parse_time(text: str) -> float:
    return datetime.fromisoformat(text.replace("Z", "+00:00")).timestamp()


def format_time(timestamp: float) -> str:
    return datetime.fromtimestamp(timestamp, UTC).isoformat()


def parse_webhook(payload: dict) -> tuple[list[Alert], list[str]]:
    """-> (firing alerts, fingerprints of resolved alerts)"""
    firing, resolved = [], []
    for item in payload["alerts"]:
        if item["status"] == "resolved":
            resolved.append(item["fingerprint"])
            continue
        labels, notes = item["labels"], item.get("annotations", {})
        name = labels.get("alertname", "unnamed alert")
        firing.append(
            Alert(
                fingerprint=item["fingerprint"],
                name=name,
                severity=labels.get("severity", "warning"),
                area="",
                labels=labels,
                summary=(notes.get("summary") or name)[:MAX_TEXT],
                description=(notes.get("description") or "")[:MAX_TEXT],
                starts_at=parse_time(item["startsAt"]),
            )
        )
    return firing, resolved


class Alertmanager:
    def __init__(self, session: aiohttp.ClientSession, url: str):
        self._session = session
        self._api = f"{url}/api/v2"

    async def _get(self, path: str):
        async with self._session.get(self._api + path, timeout=TIMEOUT) as r:
            r.raise_for_status()
            return await r.json()

    async def fingerprints(self) -> set[str]:
        return {a["fingerprint"] for a in await self._get("/alerts")}

    async def silences(self) -> dict[str, dict]:
        return {s["id"]: s for s in await self._get("/silences")}

    async def put_silence(
        self, matchers: list[dict], start: float, end: float, by: str, comment: str, silence_id: str = ""
    ) -> str:
        """Creates a silence, or changes the one with this ID. Returns the ID that is valid now."""
        body = {
            "matchers": matchers,
            "startsAt": format_time(start),
            "endsAt": format_time(end),
            "createdBy": by,
            "comment": comment,
        }
        if silence_id:
            body["id"] = silence_id
        async with self._session.post(self._api + "/silences", json=body, timeout=TIMEOUT) as r:
            r.raise_for_status()
            return (await r.json())["silenceID"]

    async def expire_silence(self, silence_id: str) -> None:
        async with self._session.delete(f"{self._api}/silence/{silence_id}", timeout=TIMEOUT) as r:
            if r.status != 404:  # already gone is fine
                r.raise_for_status()
