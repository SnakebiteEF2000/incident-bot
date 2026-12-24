# incident-bot

[![build](https://github.com/SnakebiteEF2000/incident-bot/actions/workflows/build.yml/badge.svg)](https://github.com/SnakebiteEF2000/incident-bot/actions/workflows/build.yml)
[![license: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)

Turns [Alertmanager](https://prometheus.io/docs/alerting/latest/alertmanager/) notifications into interactive Discord
incidents. Made for homelabs and small setups: one person or a few, one Discord server, one static binary in
an image without a shell or operating system.

Alertmanager's own Discord messages pile up: every change is a new message, and a node reboot can easily cause dozens.
incident-bot keeps **one message per incident** and edits it as things change:

```
🔴 CRITICAL Network: Internet is down (+2 more)
Both public targets have been unreachable for 45 s.

🔴 Internet is down · 3 minutes ago
🔴 Fiber modem lost its signal · 3 minutes ago
🟠 The website cannot be reached from outside · 1 minute ago
✅ 1 already resolved

👀 Acknowledged by you
Dashboard
[Silence 1 h] [Silence 4 h] [Until resolved]
```

- **Groups related alerts.** Alerts of one area that start within a few minutes are one incident. You can name causes,
  such as "node not ready", whose side effects in other areas join the same incident.
- **Keeps the history in a thread:** what fired, what was resolved, who acknowledged or silenced it.
- **Buttons** to acknowledge and silence. A silence covers exactly what fires now; anything new still gets through.
- **Maintenance mode,** from Discord or from a script. It silences warnings only, and always ends by itself.
- **Explains itself (optional):** Claude looks at your metrics and logs, writes what is happening, the likely cause and
  whether to act, and answers questions in the thread.
- **Mentions you only when it matters:** when something critical starts, and as a reminder until you acknowledge it.

## How it works

```
Prometheus / vmalert ──> Alertmanager ──webhook──> incident-bot ──> Discord
                              ^                         │
                              └──────── silences ───────┘
```

Alertmanager stays in charge of routing, inhibition and silences. The bot only needs outbound access to Discord:
no public URL, no open port to the internet, and none of Discord's privileged intents (it can read a message only if you
mention the bot in it).

## Set it up

### 1. Create the Discord bot

1. In the [Discord developer portal](https://discord.com/developers/applications), create an application. Under
   *Installation*, set the install link to *None*. Under *Bot*, turn off *Public Bot*, then reset and copy the token.
2. Under *OAuth2 → URL Generator*, choose the scopes `bot` and `applications.commands`, and the permissions View
   Channels, Send Messages, Send Messages in Threads, Create Public Threads, Embed Links and Read
   Message History. Open the URL to add the bot to your server.
3. Turn on *Developer Mode* in Discord's settings. Right-click your server, the channel and yourself to copy the IDs.

### 2. Run it

Copy [`examples/config.yaml`](examples/config.yaml) to `config.yaml` and fill in your IDs. Then, with Docker:

```sh
docker run -d --name incident-bot -p 8080:8080 \
  -e CONFIG=/config.yaml -e DISCORD_TOKEN -e API_TOKEN \
  -v "$PWD/config.yaml:/config.yaml:ro" -v incident-bot:/data \
  ghcr.io/snakebiteef2000/incident-bot:0.4.1
```

`API_TOKEN` is any long random string (`openssl rand -hex 32`). Alertmanager and your scripts must send it.
For Kubernetes, see [`examples/kubernetes.yaml`](examples/kubernetes.yaml). There the state fits in a ConfigMap, so
the bot needs no volume and keeps working when your storage is the incident.

### 3. Point Alertmanager to it

Add one webhook receiver per area; the area is the last part of the URL: `http://incident-bot:8080/alerts/network`.
[`examples/alertmanager.yaml`](examples/alertmanager.yaml) is a complete example.

> [!IMPORTANT]
> Keep a second way for critical alerts that does not depend on this bot. The example sends them directly to a Discord
> webhook as well, along with an alert for the bot being down.

## Use it

| In Discord | What it does |
|---|---|
| **Acknowledge** | Stops the reminders. A new critical alert in the incident starts them again. |
| **Silence 1 h / 4 h / Until resolved** | Silences the alerts that fire now. |
| **Unsilence** | Removes that silence. |
| `/help` | Lists the commands and buttons. |
| `/incidents` | Lists the open incidents. |
| `/silence alert length [reason]` | Silences an alert by name, for example for `2h` or `3d`. |
| `/unsilence [silence]` | Lists the silences made with the bot, or removes one. |
| `/maintenance start length [reason]` | Silences all warnings. Critical alerts still arrive. |
| `/maintenance end` | Ends it early. |
| `/history [days]` | Past incidents of the last 7 or 30 days: how many, how long, and which alerts are the most frequent. |
| `/status` | Your own checks at a glance: 🟢, 🔴, or ⚪ without data. Needs a `status` section in the configuration. |

With the [AI](#ai) turned on, also:

| In Discord | What it does |
|---|---|
| **Ask**, `/ask question`, or a mention of the bot | Gets you an answer. In the thread of an incident, it is about that incident. |
| `/cost` | What the AI cost today and in the last 7 and 30 days, and what is left today. |
| `/ai off`, `/ai on` | Turns the automatic summaries off and on. Questions are still answered. |

`/status`, `/history` and `/cost` don't use the AI, so they are free. History and costs are kept for 30 days.

From a script, for example around an upgrade:

```sh
kubectl exec deploy/incident-bot -- incident-bot maintenance start 2h "cluster upgrade"
kubectl exec deploy/incident-bot -- incident-bot maintenance end
```

or `POST /maintenance/start` with `{"length": "2h", "reason": "cluster upgrade"}` and the header
`Authorization: Bearer <API_TOKEN>`.

## AI

Off by default. To turn it on, set `ANTHROPIC_API_KEY` and add an `ai` section to the configuration
([example](examples/config.yaml)). Two minutes after an incident opens, Claude (Opus 5.6) looks up what it needs and adds
a short summary to the message. When the incident ends, the summary is written again with the outcome.

- **Read-only:** Claude can run PromQL and LogsQL queries. It has no tool that changes anything, so a manipulated log
  line can at worst cause a wrong explanation.
- **What is sent to Anthropic:** the alerts with their labels, your `context`, the questions, and the results of the
  queries: metrics and log lines, with host names and whatever else is in them. The bot removes what looks like a
  password or token, but it can't recognise every secret. Claude Opus 5.6 needs Anthropic's 30-day data retention.
- **Cost:** `daily_limit_usd` is checked before every request, so a day can go over by one request at most. The bot
  counts with list prices; for a different `model`, set `prices`. An incident gets three summaries at most, and one that
  ends within two minutes gets none. `/cost` and `incident_bot_ai_cost_usd_total` show what was spent.
- **Traceable:** the bot's log has every query that Claude ran.
- **If it fails** or the limit is reached, incidents work as always, only without a summary.

## Good to know

- **Access:** only the users in `allowed_users`, and only in your server, can press buttons or use commands.
- **Restarts:** incidents, silences and buttons survive a restart of the bot. If Alertmanager loses its silences on a
  restart, the bot creates them again.
- **Discord outages:** changes are kept and posted later.
- **"Until resolved"** is a short silence that the bot renews. If the bot dies, it runs out within 4 hours.
- **Severities:** `critical` is treated as critical, everything else as a warning.
- **One instance only.** Two would post everything twice.

`GET /metrics` serves Prometheus metrics. To notice a dead bot:

```yaml
- alert: IncidentBotDown
  expr: absent(incident_bot_discord_connected == 1)
  for: 5m
  labels: { severity: warning }
  annotations: { summary: incident-bot is down or not connected to Discord }
```

## Development

Go 1.27 or later.

```sh
go test -race ./...
golangci-lint run
docker build -t incident-bot .
```

| Package | What it does |
|---|---|
| `internal/incident` | Groups alerts into incidents and describes them. Pure logic, no network. |
| `internal/bot` | Everything the bot can do; guards the state. |
| `internal/discord` | Messages, threads, buttons and slash commands. |
| `internal/ai` | Claude, and the lookups it may do. |
| `internal/metrics` | The values for `/status`. |
| `internal/web` | Webhook, maintenance API, metrics. |
| `internal/alertmanager`, `internal/store`, `internal/config` | Alertmanager's API, the state file or ConfigMap, the configuration. |

Issues and pull requests are welcome.

## License

[MIT](LICENSE)
