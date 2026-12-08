<p align="center"><img src="assets/icon.png" width="128" alt="openmini"></p>

# openmini

Your Google AI Pro subscription as an OpenAI-compatible endpoint, on your own machine. One exe, one port, three
ways to reach Google behind it:

- **web** drives the Gemini web app in a signed-in browser. Uses the Gemini app's quota.
- **agyapi** calls the Antigravity service directly, with the session of Google's Antigravity CLI. No message cap,
  real token counts. The backend to use for long prompts.
- **agy** runs the Antigravity CLI itself. Same quota as agyapi, but the CLI cuts messages after 192,000 bytes and
  adds its own prompt on top of yours.


## Install and Run on Windows

You need a Google account on a plan that includes the Gemini app and Antigravity, such as AI Pro. openmini charges
nothing and adds nothing; it uses what your subscription already gives you.

1. Download `openmini-<version>-windows-amd64.zip` from Releases and unzip it into a folder of your own, not
   Downloads. Everything openmini writes stays in that folder.
2. Double-click **`openmini-setup.exe`**. Windows flags the unsigned exe: choose "More info", then "Run anyway".
   Setup checks what openmini needs and asks only about what is missing:
   - **agy** (Google's Antigravity CLI, for the agy and agyapi backends): install it with Google's installer?
     Sign in? A browser opens for the sign-in. Setup also writes the text-only `storyteller` agent agy runs.
   - **Gemini web app** (the web backend): download the browser (about 150 MB, once)? Sign in to Google? A window
     opens for it; the session is kept in `data\browser-profile`.
   - A desktop shortcut and a Start menu entry, the first time.
   - At the end it offers to start openmini.

   Whatever is not ready stays switched off in `config.toml`; run setup again later to finish it.
3. From then on, double-clicking `openmini.exe` (or the shortcut) starts the server. Windows Firewall asks once;
   allow it if other devices should reach it. The dashboard is at <http://localhost:18765/usage>, the API at
   `http://localhost:18765/v1`. To try it from PowerShell:

   ```powershell
   '{"model":"agyapi/default","messages":[{"role":"user","content":"Write a two-sentence story about a cat who learns to sail."}]}' | curl.exe -s http://localhost:18765/v1/chat/completions -H "Content-Type: application/json" -d "@-"
   ```

### Run

openmini runs in a small window of its own that shows the log.

Minimise hides it to the notification area: click the tray icon to bring it back, right-click for the menu.

To stop it, close the window (the `x`), pick Quit from the tray menu, or run `openmini stop` in PowerShell.

**A sign-in has lapsed** (the dashboard or the log says a backend is not signed in): double-click
`openmini-setup.exe` again. It offers to stop the running openmini (it holds the browser profile), checks both
sign-ins, asks to redo only the one that is missing, and offers to start openmini again. Nothing that already works
is touched. `openmini doctor` checks everything without changing anything.

### Update

Download the new zip, stop openmini, replace `openmini.exe` and `openmini-setup.exe`, start it again. `config.toml` and the
`data` folder (your Gemini sign-in, agy's state, history) stay as they are; `config.example.toml` in the zip shows
any new settings, which all have working defaults when absent.

## The dashboard

![openmini dashboard](assets/dashboard.png)

- **Usage wheels.** Big wheel = weekly limit, little wheel = 5-hour limit, colour from green to red by what is left.
  One tile for the Gemini app, one for Antigravity; agy and agyapi draw from the same Antigravity quota.
- **All usage checks are manual.** Opening the page fetches nothing; each Refresh asks one backend.
- **Requests.** One block per backend: running requests with their phase (queued, submitted, thinking, generating), a
  timer and a Stop button, then the newest 10 finished ones. Older requests are in the day's log file. The page
  updates by push while something runs; there is no polling.

## Reaching it from your phone

Don't open the port to the internet. Put the PC and your phone on a [Tailscale](https://tailscale.com) tailnet
instead: nothing to configure in openmini, and the same address works from anywhere, for example
`http://desktop-name:18765/v1` as the base URL in your phone's chat app and `/usage` for the dashboard.
`openmini doctor` prints the address once Tailscale is up. Set `api_keys` if other people share the tailnet.

If the phone cannot reach it while the PC's own browser can, Windows Firewall is blocking the port for other
machines. Open it for the tailnet only, in PowerShell run as administrator:

```powershell
netsh advfirewall firewall add rule name="openmini" dir=in action=allow protocol=TCP localport=18765 remoteip=100.64.0.0/10
```

To close it:

```powershell
netsh advfirewall firewall delete rule name="openmini"
```

## Good to know

- **Models and limits are Google's, and they change.** openmini names no model of its own: every list is read
  from the backend (the Gemini app's model picker, `agy models`, the service's model list) and every default is
  the backend's own. When a service renames an id, openmini sends the new one for the old. When the Gemini app's
  usage window runs out it locks the bigger models; openmini refuses instead of silently downgrading
  (`unavailable_action`). The dashboard shows locks and reset times.
- **agyapi presents itself as the installed agy.** The service answers only clients it considers current and
  shows older ones fewer models, so agyapi builds its identity at startup from agy's version and build. When the
  service still calls it outdated (agy updated meanwhile), agyapi rebuilds it and tries again; if that does not
  help, the request fails with a hint instead of passing the service's notice on as a reply.
- **Size limits.** The Gemini web prompt box refuses single lines over about 32k characters; pasted prompts arrive
  intact to about 100k characters and larger ones go as a file. agy drops everything after the first 192,000 bytes
  of a message. `oversize_action` says what openmini does with an agy prompt that would be cut: `agyapi` reroutes it to
  agyapi (the default), `web` sends it to the web backend as a file, `warn` lets agy cut it and notes that, `fail`
  refuses it. A reroute keeps the model that was asked for (on web, the same family: `gemini-4-neon-low`
  becomes `4 Neon`); if the other backend has no such model, the request fails instead of running on another.
- **Anti-truncation** (`anti_truncation = true` in `[extra]`, off by default). Google's output filter sometimes cuts
  a plain-text reply mid-way (finish reason `PROHIBITED_CONTENT`). With the switch on, agyapi declares one reply
  function, makes the model answer by calling it, and hands you the argument as the reply. Text delivered that way
  is not cut the same way. If the request itself carries such a function, a single tool with one string argument
  as anti-truncation presets send, that one is used instead of openmini's own, so the model sees one instruction.
  The reply arrives in one piece at the end, so a streaming client sees nothing until it is complete. With the
  switch off, tool definitions in a request are ignored as before. The model ignores the declared function now
  and then on long prompts and answers in plain text; the log says so, and if that reply gets cut agyapi retries
  once (`retries`), as it does when the model returns nothing or a malformed function call.
- **Temporary chats.** Every web request starts as a Gemini temporary chat, so nothing openmini sends is kept in
  the account's history or used as context for later chats. `temporary_chat = false` in `[web]` turns that off.
- **History.** `[history] enabled = true` writes one JSON file per request to `data/history`, named
  `<time>_<backend>_<model>_<id>.json`: the request body exactly as received under `request`, the completion
  exactly as returned under `response`, and openmini's notes (timings, phase, reroute) under `openmini`. Off by
  default; when on, prompts and replies are on disk, so keep the folder private.
- **Lanes.** The web backend answers one request at a time by default. `lanes = 2` (or 3) in `[web]` opens that
  many chat tabs in the same browser so requests overlap; each tab costs memory and the account's quota is spent
  faster. agy and agyapi already run requests in parallel.
- **Pass-through.** Whatever Gemini answers is the reply, including its own error notices and refusals. Failures
  to get any reply come back as content prefixed `[openmini/<backend>]`, never as HTTP errors, except malformed
  requests and bad API keys.
- **Logs** go to `logs\<date>.log`, one file per day, old ones removed. They hold ids, sizes and timings, never
  prompt or reply text.

## If the web backend seems stuck

Nothing times out by default, so on a long prompt at a busy hour the Gemini app may think for minutes before the
first word and openmini waits.

The dashboard shows what a request is doing; press its **Stop** button to end one.

To make openmini give up on its own, set `start_timeout` (`[web]`) or `timeout` (`[server]`) in `config.toml`, in
seconds, `0` meaning no limit.

## Security

- `data\browser-profile` is a signed-in Google session, and agy's session is a full Antigravity login. Together
  they are your Google account. Keep the folder private; never share or commit it.
- Do not expose the port to the internet. Localhost and your own tailnet (Tailscale) are the intended reach. On
  any shared network set `api_keys` in `config.toml`; then every request needs `Authorization: Bearer <key>` and
  only `/health` stays open. The debug endpoints below are covered by the same key.
- openmini is not affiliated with Google. It automates your own account the way your browser and the official CLI
  do; use it within Google's terms.

## Other platforms

Linux, WSL and macOS. Build and run:

```bash
go build -o openmini . && ./openmini setup
```

Then a request:

```bash
curl -s localhost:18765/v1/chat/completions -H "Content-Type: application/json" \
  -d '{"model":"agyapi/default","messages":[{"role":"user","content":"hello"}]}'
```

The Gemini sign-in needs a screen once (WSL needs WSLg); on a headless server, sign in elsewhere and copy
`data/browser-profile` over. Install agy with `curl -fsSL https://antigravity.google/cli/install.sh | bash` and run
`agy` once; over SSH it prints a URL and takes a code back. agyapi reads agy's token file there. There is no
window or tray icon outside Windows: the server stays in the terminal.

## Endpoints

| Endpoint | Purpose |
|---|---|
| `POST /v1/chat/completions` | OpenAI chat completions, streaming or not |
| `GET /v1/models` | every model of every enabled backend, under the backend's own names (see below) |
| `GET /all/v1/models`, `POST /all/v1/chat/completions` | the same as `/v1`, kept for base URLs set before 0.6.4 |
| `GET /usage` | the dashboard (`/` redirects here) |
| `GET /usage/cached`, `POST /usage/refresh?backend=` | the cache behind it; a refresh asks one backend |
| `GET /status` (`?format=text`), `GET /status/stream` | what every request is doing, once or pushed as server-sent events |
| `POST /requests/stop?id=` | cancel a running request |
| `POST /shutdown` | stop the server; accepted only from the same machine (`openmini stop`) |
| `GET /health` | backend readiness |

### Model names

A model is `<backend>/<name>`, for example `web/4 Neon` or `agyapi/gemini-4-neon-low` (the names in December 2026;
`GET /v1/models` lists what is on offer today). `<backend>/default` is that backend's own default model. A bare name
that exists in only one backend also works, otherwise it goes to `default_backend`.

- **Every name is the backend's own.** agy and agyapi list the service's ids with their thinking level
  (`gemini-4-neon-low`, `-medium`, `-high`, `-xhigh`); nothing is merged, renamed or hidden, so a model or level the
  service adds shows up as it is.
- **Web models carry the picker's thinking level** (思考程度). `web/4 Neon 高` selects 4 Neon at 高;
  `web/4 Neon` selects the model and leaves the level as it is. The labels are the app's, in its language. A model
  without levels (自動, Auto) is listed without them.
- `model` in `[web]`, `[agy]` and `[agyapi]` is empty by default: the picker as it is, agy's own default, the
  service's default. Set one only to pin it; the startup log warns when a pinned model is no longer offered.

## Configuration

`config.toml` sits next to the exe; the wizard writes it from `config.example.toml`, and the comments in that file
explain every setting. The ones people change: `port`, `default_backend`, `api_keys`, which backends are
`enabled`, a pinned `model` per backend (empty: the backend's own default), and `oversize_action`.

## Development

Build the Windows exe from any platform: `GOOS=windows GOARCH=amd64 go build -o dist/openmini.exe .`

openmini has run stably across a full day at every model and prompt sizes up to 300k characters; the readings are
in [LATENCY.md](LATENCY.md). It is a light check rather than a benchmark, since it spends real quota; run your own if you want to compare.

## License

MIT, see [LICENSE](LICENSE).
