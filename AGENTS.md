# Working on stash

A lazy person's inventory. Things go into any numbered box; stash remembers
which. At the station you put an item on the tray, turn the knob to a box
number and tap. A camera takes a photo, a vision model names what it sees,
and from then on you (or your agent, over MCP) can ask where it is.

This file is for whoever changes it next, person or coding agent.

## What is where

| Path | What |
|---|---|
| `server/` | Go: items and boxes in Postgres, the connections of knob and camera, recognition, search, the MCP endpoint, the web pages |
| `firmware/` | Rust without an operating system, for the knob (Waveshare ESP32-S3-Knob-Touch-LCD-1.8) |
| `deploy/` | Example Kubernetes manifests |

The camera (a XIAO ESP32S3 Sense) has no firmware here yet. Until it does, a
phone on the page `/cam` is the camera; it speaks the same protocol.

## Who talks to whom

```
 knob  ──WebSocket /device──┐
 camera ─WebSocket /camera──┼──▶ server ──▶ Postgres, photo files
 agent ──MCP /mcp───────────┤        └────▶ vision model
 browser ─ /, /cam, /api ───┘
```

Two secrets, each at least 16 characters:

- `STASH_TOKEN`: what people and agents present. `Authorization: Bearer <token>`
  on `/mcp` and `/api/...`; the web pages take it once in a form and keep it in
  a cookie.
- `STASH_DEVICE_KEY`: what knob and camera present, as `?key=<key>` on their
  WebSocket and on the photo upload. Built into the firmware.

## The knob's connection: `GET /device?key=...` (WebSocket)

Text frames, each one JSON object with a `type`.

Server to knob:

```json
{"type":"boxes","boxes":[{"id":12,"name":"Electronics misc","count":7}],"recent":[12,3,5]}
```
All boxes, ordered by id, and the ids of the most recently used ones (newest
first, at most 5). Sent on connect and whenever a box or its count changes.
`name` may be empty and is at most 24 characters.

```json
{"type":"camera","online":true}
```
Whether a camera is connected. Sent on connect and when it changes.

```json
{"type":"capture","id":"c7f3a1","state":"waiting","box":12}
{"type":"capture","id":"c7f3a1","state":"processing","box":12}
{"type":"capture","id":"c7f3a1","state":"done","box":12,"item":41,
 "short_name":"USB-C Breakout","detail":"4x · 5V",
 "alternatives":[{"short_name":"USB-C PD Trigger","detail":"4x"}]}
{"type":"capture","id":"c7f3a1","state":"failed","box":12,"error":"no camera"}
```
The life of one capture: `waiting` for the photo, `processing` in the vision
model, then `done` or `failed`. `short_name` is at most 20 characters, `detail`
at most 20, at most 2 alternatives. `error` is short enough for the display:
`no camera`, `no photo`, `not recognised`.

Knob to server:

```json
{"type":"capture","box":12}
{"type":"capture","box":"new"}
{"type":"accept","id":"c7f3a1","choice":0}
{"type":"discard","id":"c7f3a1"}
```
`capture` starts one for that box; `"new"` makes the next free box number first
(the capture messages then carry it). `accept` keeps the item, with `choice` 0
for the first guess or n for alternative n. `discard` deletes item and photo.
An item nobody accepted or discarded within 60 seconds is kept with the first
guess.

Knob and camera may send `{"type":"ping"}` (the knob does every 25 seconds);
the server answers `{"type":"pong"}`. Message types a side does not know are
ignored.

## The camera's connection: `GET /camera?key=...` (WebSocket)

Server to camera: `{"type":"capture","id":"c7f3a1"}`. The camera takes a photo
and sends it with `POST /api/captures/c7f3a1/photo?key=...`, body the JPEG.
If no photo arrives within 15 seconds the capture fails with `no photo`.

## What the camera sees, on the knob

A camera may send a small JPEG as a binary message on its WebSocket, about
once a second (the phone page sends the middle square, 140 pixels a side).
The server passes it on to knobs that connected with `&preview=1`, as plain
pixels: seven binary messages, each the byte 1, the first row, the number of
rows (20), then the rows, 140 pixels each, two bytes a pixel (RGB565, high
byte first). Pictures closer together than 0.4 seconds are dropped, and a
knob that is behind misses a picture rather than getting half of one.

## For people and agents (bearer token)

| | |
|---|---|
| `GET /api/search?q=...&limit=10` | items, best match first |
| `GET /api/boxes`, `GET /api/boxes/12` | boxes with counts; one box with its items |
| `PATCH /api/boxes/12` | `{"name":"..."}` |
| `PATCH /api/items/41` | any of `short_name`, `detail`, `description`, `tags`, `box` |
| `DELETE /api/items/41` | item and photo |
| `POST /api/items/41/recognize` | has the vision model look at the photo again and replaces name, detail, description and tags |
| `POST /api/captures` | `{"box":12}` or `{"box":"new"}`: start a capture without the knob |
| `GET /photos/<name>.jpg` | a photo; the name is random and is the only key |
| `POST /mcp` | MCP, streamable HTTP: `find_item`, `list_boxes`, `list_box`, `move_item`, `remove_item`, `correct_item`, `rename_box` |
| `GET /` | search page |
| `GET /cam` | a phone as the camera |
| `GET /healthz` | no token |

An item: `id`, `box`, `short_name`, `detail`, `description`, `tags`, `photo`
(URL path), `stored_at`.

## Recognition

With `OPENROUTER_API_KEY` set, photos go to a model over OpenRouter (by default
`anthropic/claude-opus-5.5`; `STASH_MODEL` chooses another, which must take
pictures and return JSON by a schema). With `ANTHROPIC_API_KEY` instead they go
to Claude directly. Either way the model returns `short_name`, `detail`,
`description`, `tags` (English and German, with synonyms, since they are what
search matches) and up to two alternatives. Without a key a stand-in names
every item `Item <n>` so that everything else can be tried.
