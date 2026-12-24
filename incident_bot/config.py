"""Configuration: one YAML file, plus the secrets from the environment."""

import os
import re
from dataclasses import dataclass, field

import yaml

_UNITS = {"s": 1, "m": 60, "h": 3600, "d": 86400}


def parse_duration(text: str) -> int:
    """'90m', '1h30m' or '2d' -> seconds."""
    text = str(text).strip().lower()
    if not re.fullmatch(r"(\d+[smhd])+", text):
        raise ValueError(f"not a duration: {text!r} (examples: 30m, 1h30m, 2d)")
    seconds = sum(int(n) * _UNITS[u] for n, u in re.findall(r"(\d+)([smhd])", text))
    if seconds <= 0:
        raise ValueError("the duration must be longer than 0")
    return seconds


@dataclass(frozen=True)
class Area:
    title: str
    url: str = ""


@dataclass(frozen=True)
class Cause:
    """While `alert` fires, new alerts from these areas join its incident."""

    alert: str
    areas: tuple[str, ...]


@dataclass(frozen=True)
class Config:
    guild_id: int
    channel_id: int
    allowed_users: tuple[int, ...]
    alertmanager_url: str
    areas: dict[str, Area] = field(default_factory=dict)
    window: int = 600
    causes: tuple[Cause, ...] = ()
    standalone: dict[str, str] = field(default_factory=dict)
    volatile_labels: frozenset[str] = frozenset(
        {"pod", "instance", "container", "endpoint", "uid", "prometheus", "replica", "service", "job"}
    )
    remind_critical: int = 4 * 3600
    remind_warning: int = 24 * 3600
    max_silence: int = 7 * 86400
    max_maintenance: int = 4 * 3600
    state_file: str = "state.json"
    state_configmap: str = ""
    listen_port: int = 8080

    def area(self, name: str) -> Area:
        return self.areas.get(name) or Area(name.replace("-", " ").title())


_KEYS = {
    "discord": {"guild_id", "channel_id", "allowed_users"},
    "alertmanager": {"url"},
    "areas": None,
    "correlation": {"window", "causes", "standalone", "volatile_labels"},
    "reminders": {"critical", "warning"},
    "silences": {"max"},
    "maintenance": {"max"},
    "state": {"file", "configmap"},
    "listen_port": None,
}


def from_dict(raw: dict) -> Config:
    for section, value in raw.items():
        if section not in _KEYS:
            raise ValueError(f"unknown config section: {section}")
        known = _KEYS[section]
        if known is not None and (extra := set(value) - known):
            raise ValueError(f"unknown keys in {section}: {', '.join(sorted(extra))}")
    discord, corr = raw["discord"], raw.get("correlation", {})
    if not discord.get("allowed_users"):
        raise ValueError("discord.allowed_users must name at least one user")
    opt = {}
    for key, section, name in (
        ("window", "correlation", "window"),
        ("remind_critical", "reminders", "critical"),
        ("remind_warning", "reminders", "warning"),
        ("max_silence", "silences", "max"),
        ("max_maintenance", "maintenance", "max"),
    ):
        if name in raw.get(section, {}):
            opt[key] = parse_duration(raw[section][name])
    if "volatile_labels" in corr:
        opt["volatile_labels"] = frozenset(corr["volatile_labels"])
    state = raw.get("state", {})
    if "file" in state:
        opt["state_file"] = state["file"]
    if "configmap" in state:
        opt["state_configmap"] = state["configmap"]
    if "listen_port" in raw:
        opt["listen_port"] = int(raw["listen_port"])
    return Config(
        guild_id=int(discord["guild_id"]),
        channel_id=int(discord["channel_id"]),
        allowed_users=tuple(int(u) for u in discord["allowed_users"]),
        alertmanager_url=raw["alertmanager"]["url"].rstrip("/"),
        areas={k: Area(**v) for k, v in raw.get("areas", {}).items()},
        causes=tuple(Cause(c["alert"], tuple(c["areas"])) for c in corr.get("causes", [])),
        standalone=dict(corr.get("standalone", {})),
        **opt,
    )


def load(path: str) -> Config:
    with open(path, encoding="utf-8") as f:
        return from_dict(yaml.safe_load(f))


def secret(name: str) -> str:
    """$NAME, or the content of the file named by $NAME_FILE."""
    if path := os.environ.get(f"{name}_FILE"):
        with open(path, encoding="utf-8") as f:
            return f.read().strip()
    return os.environ.get(name, "").strip()
