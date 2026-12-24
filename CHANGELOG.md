# Changelog

## 0.4.1

- `/help` lists the commands and buttons.

## 0.4.0

- `/status` shows your own checks at a glance, `/history` the past incidents and the most frequent alerts.
- `/cost` shows what the AI cost, `/ask` asks it a question, `/ai off` and `/ai on` control the automatic summaries.
- The log has every query that Claude ran.

## 0.3.0

- Optional AI: Claude writes a short summary of each incident and answers questions, with read-only access to metrics and
  logs and a daily spending limit.

## 0.2.0

- Rewritten in Go: one static binary in an image built from scratch, for amd64 and arm64. Configuration, HTTP API and
  buttons are unchanged. The command line has no `--by` and `--url` any more; set `INCIDENT_BOT_URL` instead.
- Long thread messages are split instead of cut off.
- A thread that was deleted by hand no longer blocks updates of its incident.
- A slow Discord no longer holds up incoming alerts.

## 0.1.0

First release, in Python: incidents with threads, acknowledge and silence buttons, slash commands, maintenance mode,
metrics.
