# stash

A lazy person's inventory. Things go into any numbered box; stash remembers
which.

At the station you put an item on the tray, turn the knob to a box number and
tap the glass. A camera takes a photo, a vision model names what it sees, and
from then on you, or your agent over MCP, can ask where it is.

```
 knob  ──┐
 camera ─┼──▶ server ──▶ Postgres, photos, vision model
 agent ──┘      └──▶ search page
```

- `server/` is Go: boxes and items, the connections of knob and camera,
  recognition, search, an MCP endpoint and two small web pages.
- `firmware/` is Rust without an operating system for the knob, a Waveshare
  ESP32-S3-Knob-Touch-LCD-1.8.
- `deploy/stash.yaml` is an example for Kubernetes.

Until the camera has firmware of its own, a phone on the server's `/cam` page
is the camera.

[AGENTS.md](AGENTS.md) has the details: the messages between the parts, the
API, how to build and run.

The knob's letters are Barlow (SIL Open Font License, see
`firmware/tools/fonts/OFL.txt`).
