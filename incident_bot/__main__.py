"""`incident-bot run`, and `incident-bot maintenance ...` for scripts next to a running bot."""

import argparse
import asyncio
import json
import logging
import os
import sys
import urllib.error
import urllib.request

import aiohttp
from aiohttp import web

from . import __version__, config
from .alertmanager import Alertmanager
from .discord_bot import IncidentBot
from .service import Service
from .store import ConfigMapStore, FileStore
from .web import create_app


async def serve(cfg: config.Config, discord_token: str, api_token: str) -> None:
    async with aiohttp.ClientSession() as session, IncidentBot(cfg) as bot:
        store = ConfigMapStore(session, cfg.state_configmap) if cfg.state_configmap else FileStore(cfg.state_file)
        service = Service(cfg, await store.load(), store, Alertmanager(session, cfg.alertmanager_url), bot)
        bot.service = service
        runner = web.AppRunner(create_app(service, bot, api_token), access_log=None)
        await runner.setup()
        await web.TCPSite(runner, port=cfg.listen_port).start()
        try:
            # If one of these ends, the process ends, and Kubernetes or systemd starts it again.
            async with asyncio.TaskGroup() as group:
                group.create_task(service.run_publisher())
                group.create_task(service.run_housekeeping())
                group.create_task(bot.start(discord_token))
        finally:
            await runner.cleanup()


def call(url: str, path: str, body: dict) -> int:
    request = urllib.request.Request(  # noqa: S310 (the URL comes from whoever runs the command)
        url + path,
        json.dumps(body).encode(),
        {"Content-Type": "application/json", "Authorization": f"Bearer {config.secret('API_TOKEN')}"},
    )
    try:
        with urllib.request.urlopen(request, timeout=30) as r:  # noqa: S310
            print(json.load(r)["message"])
            return 0
    except urllib.error.HTTPError as e:
        print(f"HTTP {e.code}: {e.read().decode(errors='replace')}", file=sys.stderr)
    except OSError as e:
        print(f"cannot reach the bot: {e}", file=sys.stderr)
    return 1


def main() -> int:
    parser = argparse.ArgumentParser(prog="incident-bot", description=__doc__)
    parser.add_argument("--version", action="version", version=__version__)
    commands = parser.add_subparsers(dest="command", required=True)
    commands.add_parser("run", help="run the bot")
    maintenance = commands.add_parser("maintenance", help="start or end a maintenance").add_subparsers(
        dest="action", required=True
    )
    start = maintenance.add_parser("start")
    start.add_argument("length", help="for example 45m or 2h")
    start.add_argument("reason", nargs="?", default="")
    end = maintenance.add_parser("end")
    for sub in (start, end):
        sub.add_argument("--by", default="a script")
        sub.add_argument("--url", default=os.environ.get("INCIDENT_BOT_URL", "http://127.0.0.1:8080"))
    args = parser.parse_args()

    if args.command == "maintenance":
        body = {"by": args.by}
        if args.action == "start":
            body |= {"length": args.length, "reason": args.reason}
        return call(args.url, f"/maintenance/{args.action}", body)

    logging.basicConfig(level=os.environ.get("LOG_LEVEL", "INFO"), format="%(levelname)s %(name)s: %(message)s")
    cfg = config.load(os.environ.get("CONFIG", "config.yaml"))
    discord_token, api_token = config.secret("DISCORD_TOKEN"), config.secret("API_TOKEN")
    if not discord_token or not api_token:
        parser.error("DISCORD_TOKEN and API_TOKEN (or ..._FILE) must be set")
    asyncio.run(serve(cfg, discord_token, api_token))
    return 0


if __name__ == "__main__":
    sys.exit(main())
