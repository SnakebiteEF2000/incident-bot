"""HTTP: the webhook for Alertmanager, the maintenance API for scripts, health and metrics."""

import hmac
import logging

from aiohttp import web

from .alertmanager import parse_webhook
from .config import parse_duration
from .service import Service, UserError

log = logging.getLogger(__name__)


def create_app(service: Service, publisher, token: str) -> web.Application:
    @web.middleware
    async def authorize(request: web.Request, handler):
        if request.path not in ("/healthz", "/metrics"):
            given = request.headers.get("Authorization", "").encode()
            if not hmac.compare_digest(given, f"Bearer {token}".encode()):
                raise web.HTTPUnauthorized()
        return await handler(request)

    async def alerts(request: web.Request) -> web.Response:
        try:
            firing, resolved = parse_webhook(await request.json())
        except (KeyError, TypeError, ValueError) as e:
            log.warning("bad webhook payload: %r", e)
            raise web.HTTPBadRequest() from e
        await service.receive(request.match_info["area"], firing, resolved)
        return web.Response(text="ok")

    async def maintenance_start(request: web.Request) -> web.Response:
        body = await request.json()
        return await _run(service.start_maintenance, body, parse=True)

    async def maintenance_end(request: web.Request) -> web.Response:
        return await _run(service.end_maintenance, await request.json(), parse=False)

    async def _run(action, body: dict, parse: bool) -> web.Response:
        by = str(body.get("by") or "a script")[:50]
        try:
            if parse:
                text = await action(parse_duration(body["length"]), by, str(body.get("reason") or "")[:200])
            else:
                text = await action(by)
        except (UserError, ValueError, KeyError) as e:
            return web.json_response({"error": str(e)}, status=400)
        return web.json_response({"message": text})

    async def healthz(_: web.Request) -> web.Response:
        return web.Response(text="ok")

    async def metrics(_: web.Request) -> web.Response:
        found = service.engine.open_incidents()
        lines = [
            "# TYPE incident_bot_discord_connected gauge",
            f"incident_bot_discord_connected {int(publisher.ready)}",
            "# TYPE incident_bot_open_incidents gauge",
            f'incident_bot_open_incidents{{severity="critical"}} {sum(i.critical for i in found)}',
            f'incident_bot_open_incidents{{severity="warning"}} {sum(not i.critical for i in found)}',
            "# HELP incident_bot_unpublished_incidents Changes that Discord does not show yet.",
            "# TYPE incident_bot_unpublished_incidents gauge",
            f"incident_bot_unpublished_incidents {sum(i.dirty for i in service.state.incidents.values())}",
            "# TYPE incident_bot_webhooks_total counter",
            f"incident_bot_webhooks_total {service.webhooks}",
            "# TYPE incident_bot_errors_total counter",
        ]
        for kind in ("discord", "alertmanager", "store", "housekeeping"):
            lines.append(f'incident_bot_errors_total{{kind="{kind}"}} {service.errors[kind]}')
        return web.Response(text="\n".join(lines) + "\n")

    app = web.Application(middlewares=[authorize], client_max_size=4 * 1024 * 1024)
    app.router.add_post("/alerts/{area}", alerts)
    app.router.add_post("/maintenance/start", maintenance_start)
    app.router.add_post("/maintenance/end", maintenance_end)
    app.router.add_get("/healthz", healthz)
    app.router.add_get("/metrics", metrics)
    return app
