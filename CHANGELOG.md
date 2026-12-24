# Changelog

## 0.2.0

- Rewritten in Go: one static binary in an image built from scratch, for amd64 and arm64. Configuration, HTTP API and
  buttons are unchanged. The command line has no `--by` and `--url` any more; set `INCIDENT_BOT_URL` instead.
- Long thread messages are split instead of cut off.
- A thread that was deleted by hand no longer blocks updates of its incident.
- A slow Discord no longer holds up incoming alerts.

## 0.1.0

First release, in Python: incidents with threads, acknowledge and silence buttons, slash commands, maintenance mode,
metrics.
