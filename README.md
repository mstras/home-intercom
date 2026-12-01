# home-intercom

[![Build](https://github.com/mstras/home-intercom/actions/workflows/build.yml/badge.svg)](https://github.com/mstras/home-intercom/actions/workflows/build.yml)

A self-hosted **whole-home intercom**. One small container lets everyone in the house:

- **Announce to speakers**: hold to talk on your phone, and it plays on Chromecast / Google Nest / Cast groups, Sonos, and DLNA speakers in the rooms you pick
- **Call phone to phone**: live two-way calls between phones, tablets and computers (WebRTC, peer to peer on your LAN)
- **Use room stations**: an old iPad or tablet left in a room becomes an always-on intercom panel that auto-answers ("drop in")
- **Send chimes and text-to-speech**: type a message and it's spoken everywhere, plus doorbell / ding-dong / alert chimes and an API for Home Assistant

Built on the same stack as [ui-airconnect](https://github.com/mstras/ui-airconnect): a single dependency-free Go binary with an embedded web app, the same sign-in system, and the same mDNS/SSDP speaker discovery.

![Home Intercom on a room-station iPad and on phones](docs/hero.png)

## How it works

```mermaid
flowchart LR
    subgraph Senders["Senders"]
        P1["📱 Phone / tablet<br/>hold to talk · type · chime"]
        HA["🏠 Home Assistant<br/>or scripts (API token)"]
    end

    subgraph Server["home-intercom container"]
        API["Go server<br/>API + WebSocket hub"]
        FF["ffmpeg + TTS<br/>one normalised MP3"]
    end

    subgraph Speakers["Speakers (playback only)"]
        CAST["Chromecast / Nest<br/>Cast groups"]
        SONOS["Sonos S2<br/>audioClip, ducks + resumes"]
        DLNA["Sonos S1 / DLNA<br/>UPnP AVTransport"]
    end

    subgraph Devices["Phones and room stations"]
        ST["🖥️ Room station"]
        P2["📱 Other phones"]
    end

    P1 -- "POST /api/announce" --> API
    HA -- "POST /api/announce" --> API
    API --> FF
    FF --> CAST & SONOS & DLNA
    API -- "live clip or Web Push" --> ST & P2
    P1 <== "📞 WebRTC call audio, peer to peer<br/>(server only relays signaling)" ==> ST
```

Speakers can only play audio; they have no microphone. So they're announcement targets only: you talk, release, and the clip plays about a second later. Live two-way audio is for phones, tablets and stations, and it goes directly between the two devices. The server only relays the call setup.

## Screenshots

<table>
  <tr>
    <td align="center" width="25%"><img src="docs/screenshots/phone-talk.png" alt="Talk"><br><sub><b>Talk</b>: pick rooms, groups, speakers or devices</sub></td>
    <td align="center" width="25%"><img src="docs/screenshots/phone-recording.png" alt="Recording"><br><sub><b>Push to talk</b>: hold, or tap to start and stop</sub></td>
    <td align="center" width="25%"><img src="docs/screenshots/phone-call.png" alt="Calls"><br><sub><b>Call</b>: phones and room stations, with drop-in</sub></td>
    <td align="center" width="25%"><img src="docs/screenshots/phone-dropin.png" alt="In a call"><br><sub><b>Drop-in call</b>: WebRTC, peer to peer</sub></td>
  </tr>
  <tr>
    <td align="center"><img src="docs/screenshots/phone-incoming.png" alt="Incoming call"><br><sub><b>Incoming call</b> from a room station</sub></td>
    <td align="center"><img src="docs/screenshots/phone-activity.png" alt="Activity"><br><sub><b>Activity</b>: where each announcement played</sub></td>
    <td align="center"><img src="docs/screenshots/phone-speakers.png" alt="Speakers"><br><sub><b>Speakers</b>: alias, volume, hide, test</sub></td>
    <td align="center"><img src="docs/screenshots/phone-groups.png" alt="Groups"><br><sub><b>Groups</b>: any mix of speakers and devices</sub></td>
  </tr>
  <tr>
    <td align="center"><img src="docs/screenshots/phone-talk-dark.png" alt="Dark mode"><br><sub>Follows the system <b>dark mode</b></sub></td>
    <td align="center"><img src="docs/screenshots/phone-activity-dark.png" alt="Activity, dark"><br><sub>Activity, dark</sub></td>
    <td align="center"><img src="docs/screenshots/phone-settings.png" alt="Device settings"><br><sub><b>This device</b>: name, station, auto-answer, notifications</sub></td>
    <td align="center"><img src="docs/screenshots/login.png" alt="Sign in"><br><sub><b>Sign in</b> once per device</sub></td>
  </tr>
</table>

**Room station** (iPad in landscape):

<table>
  <tr>
    <td width="50%"><img src="docs/screenshots/station-announcement.png" alt="Room station receiving an announcement"><br><sub>Receiving an announcement</sub></td>
    <td width="50%"><img src="docs/screenshots/station-call.png" alt="Room station in a call"><br><sub>In a call with a phone</sub></td>
  </tr>
  <tr>
    <td><img src="docs/screenshots/station.png" alt="Room station idle"><br><sub>Idle: big talk button, chimes, one-tap room calls</sub></td>
    <td><img src="docs/screenshots/station-dark.png" alt="Room station, dark"><br><sub>Dark mode</sub></td>
  </tr>
</table>

<sub>Screenshots are from the automated end-to-end run: real server, headless Chrome devices with simulated microphones, and simulated Cast speakers.</sub>

## Quick start

```yaml
services:
  intercom:
    image: ghcr.io/mstras/home-intercom:latest
    container_name: home-intercom
    network_mode: host          # required: multicast discovery + speakers fetch clips from this host
    environment:
      - TZ=America/New_York
      - INTERCOM_PASSWORD=change-me
      # - API_TOKEN=long-random-string
    volumes:
      - ./config:/config
    restart: unless-stopped
```

Then open it **over HTTPS** on each device (see below), sign in once, and give the device a name.

### HTTPS is required for the microphone

Browsers only allow the microphone and notifications on secure origins. Pick one:

1. **Reverse proxy with a real certificate (recommended).** For example Pangolin: `intercom.strasserco.com` → `http://<homeserv-ip>:8090`. WebSockets must be allowed (Pangolin/Traefik pass them through by default). Calls still flow peer to peer over the LAN; only the signaling goes through the proxy.
2. **Built-in self-signed HTTPS.** Set `INTERCOM_TLS_PORT=8453` and open `https://<homeserv-ip>:8453`. You'll have to accept a certificate warning on every device, and iOS won't allow Home Screen install or notifications with a self-signed certificate. Use this for testing.

Speakers always fetch clips over plain HTTP from `MEDIA_BASE_URL` (auto-detected as `http://<lan-ip>:8090`). That's normal: Cast and Sonos can't use your proxy's sign-in, and clip URLs are unguessable 128-bit IDs.

### On iPhone / iPad

1. Open the HTTPS address in Safari and sign in ("Keep this device signed in" is on by default).
2. **Share → Add to Home Screen**, then open Intercom from the Home Screen icon.
3. Settings → **Notifications → Turn on**. This lets calls and announcements reach the phone while the app is closed (iOS 16.4 or later).

For a **room station**, also turn on "Room station" (which turns on auto-answer), plug the iPad in, and enable **Guided Access** so it stays on the intercom. The screen is kept awake with the Wake Lock API.

## Using it

- **Talk:** pick targets (Everywhere, a group, speakers, devices), then **hold** the mic button and release to send. Or **tap** to start and tap again to send (up to 60s). On a computer, hold the **space bar**. You can add a chime before your voice.
- **Type a message:** text-to-speech with an optional chime, sent to the selected targets.
- **Chimes:** play a chime by itself.
- **Call:** call any phone or station. Stations with auto-answer show **Drop in** and connect immediately. If the other device is closed but has notifications on, it rings by notification.
- **Activity:** recent announcements, where each one played (played / delivered / notified / offline / error), and replay.
- **Settings:** rename this device, station mode, auto-answer, notifications; per-speaker alias, announcement volume, "hide from Everywhere" and a Test button; groups (any mix of speakers and devices); and known devices.

## Home Assistant and automations

Set `API_TOKEN` and call the API with a bearer token. Targets can be IDs or plain names: `"all"`, a group name, a speaker name or alias, or a device name.

```yaml
# configuration.yaml
rest_command:
  intercom:
    url: http://192.168.50.229:8090/api/announce
    method: POST
    headers:
      Authorization: !secret intercom_token
      Content-Type: application/json
    payload: >
      {"targets": {{ targets | default(['all']) | tojson }},
       "text": {{ text | default('') | tojson }},
       "chime": {{ chime | default('chime') | tojson }},
       "from_name": "Home Assistant"}
```

```yaml
# automation: doorbell
- service: rest_command.intercom
  data:
    targets: ["Downstairs", "Kitchen iPad"]
    chime: doorbell
    text: "Someone is at the front door"
```

`secrets.yaml`: `intercom_token: "Bearer <your API_TOKEN>"`.

## API

| Endpoint | Description |
| --- | --- |
| `POST /api/announce` | JSON `{targets, text?, chime?, volume?, voice?, from_name?, wait?}`, or multipart with an `audio` file (any format ffmpeg reads) plus the same fields. Returns the history entry with per-target results. `wait: true` blocks until playback finishes everywhere |
| `GET /api/targets` | Speakers, devices (with online / busy / push state) and groups |
| `GET /api/history` | Last 50 announcements |
| `PUT /api/groups` | Replace all groups: `[{"id","name","members":[speaker ids or "device:<id>"]}]` |
| `PUT /api/speakers/{id}` | `{alias, volume, hidden}` |
| `POST /api/scan` | Rescan the network |
| `GET /api/config` | Client configuration (ICE servers, VAPID key, chimes, TTS engine) |
| `GET /ws?device=<id>` | WebSocket for the app (presence, call signaling, announcements) |
| `GET /clips/{id}.mp3` | Clip audio (public, unguessable IDs; what speakers fetch) |
| `GET /healthz` | Liveness |

Chimes: `alert`, `chime`, `dingdong`, `doorbell`, `gentle`.

## Configuration

| Variable | Default | Description |
| --- | --- | --- |
| `INTERCOM_PASSWORD` / `_FILE` | *(unset)* | Household sign-in. Unset = open to anyone on the network (a warning is logged) |
| `INTERCOM_USERNAME` | `admin` | Sign-in username |
| `API_TOKEN` / `_FILE` | *(unset)* | Bearer token for `/api/*` (automations) |
| `INTERCOM_PORT` | `8090` | HTTP port (web app, API, and clips for speakers) |
| `INTERCOM_TLS_PORT` | `0` | Set to serve HTTPS too. Uses `TLS_CERT`/`TLS_KEY`, or a self-signed cert in `/config/tls` |
| `INTERCOM_BIND` | *(all)* | Listen address |
| `MEDIA_BASE_URL` | `http://<lan-ip>:<port>` | Base URL speakers use to fetch clips. Set it if auto-detection picks the wrong interface |
| `DEFAULT_VOLUME` | `0` | Announcement volume (1–100) for speakers without their own setting. `0` leaves the volume alone |
| `DISCOVERY_INTERVAL` | `60` | Seconds between speaker scans (`0` disables) |
| `STATIC_SPEAKERS` | *(unset)* | Speakers that discovery can't see (e.g. on another VLAN), as JSON: `[{"kind":"cast","name":"Garage","ip":"192.168.60.20"},{"kind":"upnp","location":"http://192.168.60.21:1400/xml/device_description.xml"}]`. Cast entries accept `port`, `model` and `"group": true`; for UPnP, Sonos is detected automatically |
| `TTS_URL` | *(unset)* | OpenAI-compatible `/v1/audio/speech` endpoint for natural voices (Kokoro-FastAPI, openedai-speech, OpenAI). Without it, the bundled **espeak-ng** is used |
| `TTS_MODEL` / `TTS_VOICE` / `TTS_API_KEY` | `tts-1` / `alloy` / – | Passed to `TTS_URL` |
| `ESPEAK_VOICE` | `en-us` | espeak-ng voice |
| `ICE_SERVERS` | Google STUN | JSON array for `RTCPeerConnection`. Add a TURN server (e.g. coturn) to make calls work from outside the house |
| `PUSH_SUBJECT` | `mailto:intercom@localhost` | VAPID contact for Web Push |
| `CONFIG_DIR` | `/config` | State (`intercom.json`), clips, chimes, VAPID key, session secret |

## Behaviour per speaker type

| Speaker | How it plays | What happens to music that was playing |
| --- | --- | --- |
| Chromecast / Nest / Cast group | Launches the Default Media Receiver, plays the clip, stops it, restores volume | **Stopped.** Cast can't duck or resume another app's session |
| Sonos (S2) | Local `audioClip` API | Ducked and **resumed automatically** by Sonos |
| Sonos (S1) / DLNA | UPnP AVTransport, then restores the previous URI and volume | Restarted from the beginning of the track or queue item (best effort) |

"Everywhere" skips Cast *groups* so speakers don't play the clip twice. You can still target a Cast group directly.

## Limitations / roadmap

- **iOS and closed web apps:** a closed PWA can't show a full-screen ringing call; you get a notification and tap it to answer. A native iOS app (CallKit + PushKit) would fix this. The server API and WebSocket protocol are ready for one.
- **Calls when the phone locks:** iOS may suspend the web app during a call if you lock the screen. Keep it in the foreground, or use a station.
- **Outside the house:** announcements work anywhere through your HTTPS proxy. Calls from cellular need a TURN server in `ICE_SERVERS`.
- **Live audio to speakers:** speakers get recorded clips (about 1 second behind), not a live stream.
- Speaker playback was tested against simulated Cast and UPnP devices, not every real model. Sonos stereo pairs and subs may appear as separate entries; hide the extras in Settings.

## Development

```bash
cd server
go test -race ./...            # needs ffmpeg (and espeak-ng for TTS) on PATH
CONFIG_DIR=/tmp/ic INTERCOM_PASSWORD=pw go run .
```

`http://localhost:8090` counts as a secure origin, so the microphone and calls work locally without HTTPS.

## Credits

Discovery, DNS parsing, sign-in and CI come from [ui-airconnect](https://github.com/mstras/ui-airconnect). Speaker protocols: Google Cast v2, UPnP AV, and Sonos' local control API. Licensed MIT.
