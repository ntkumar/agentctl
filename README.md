# agentctl

A local control center for every AI agent running on your machine. One static Go binary (stdlib only, no dependencies) that serves a live dashboard on `127.0.0.1`.

![The Live tab: cards for two Claude Code sessions, a Codex CLI, a Gemini CLI and a platform agent, with status, CPU, tokens, cost and an activity feed](docs/images/live.png)

![The Usage tab: tokens per day for the last 30 days, stacked by model, with a week-over-week comparison](docs/images/usage.png)

*Screenshots show invented demo data, in the dark and light themes. Tokens and cost come from Claude Code and Codex CLI transcripts and from agents that report to the API; Gemini CLI shows status, CPU, memory and connections. Codex cost shows `n/a` until you add prices to your config.*

| What it finds | How |
|---|---|
| **Coding-agent CLIs**: Claude Code, Codex CLI, Gemini CLI, Qwen Code, Copilot CLI, Aider, Cursor Agent, OpenCode, Amp, Goose | `/proc` scan, matched on argv[0] or the script an interpreter (node, bun, python -m, uvx, npx) runs |
| **MCP servers** | argv patterns (`*-mcp-*`, `@modelcontextprotocol/*`, `claude mcp serve`, `codex mcp-server`), nested under the agent that spawned them |
| **Your platform agents** | heartbeat to `POST /api/v1/report` (Python and Go clients included) |
| **Any other LLM-calling process** | established TCP sockets to resolved model-API IPs, or to local model ports (Ollama 11434, LM Studio 1234) |

For each agent you get status (active, waiting for input, tool pending, paused, idle), CPU and RSS for the whole process tree, model, tokens and cost, a live activity feed (prompts, tool calls with their arguments, errors, new model connections), and controls: **Pause** (SIGSTOP the tree), **Resume**, **Stop** (SIGTERM), **Kill** (SIGKILL the tree) and **Focus** (switch tmux to the agent's pane).

## Install

No Go toolchain needed. The installer downloads a prebuilt release, verifies its SHA-256 checksum and puts one static binary in `~/.local/bin`:

```sh
curl -fsSL https://raw.githubusercontent.com/ntkumar/agentctl/main/install.sh | sh
agentctl                   # prints the dashboard URL
```

Add `-s -- --service` after `sh` to also run it at login: a systemd user service on Linux, a launchd agent on macOS (`dev.ntkumar.agentctl`, logging to `~/Library/Logs/agentctl.log`). `--version vX.Y.Z` pins a release and `--dir DIR` changes the install directory. You can also download an archive from the GitHub Releases page by hand.

| Platform | Status |
|---|---|
| Linux (amd64, arm64) | Supported |
| macOS (Intel, Apple Silicon) | Supported, using the system `ps` and `lsof` (see macOS notes) |
| Windows (amd64, arm64) | Dashboard and report API run natively; no process discovery or controls yet (see Windows notes). Use WSL2 for full Linux behaviour inside WSL |

On Windows, run this in PowerShell (no admin rights needed; it installs to `%LOCALAPPDATA%\Programs\agentctl` and adds it to your user PATH):

```powershell
& ([scriptblock]::Create((irm https://raw.githubusercontent.com/ntkumar/agentctl/main/install.ps1)))
```

Options go after the closing parenthesis: `-Service` starts it at every logon (a per-user scheduled task), `-Version v0.1.0` pins a release, `-InstallDir`, `-NoPath`, and `-Uninstall` removes it again (your config and token are kept). The binaries are not code-signed.

## Build from source

```sh
go build -ldflags "-X main.version=0.1.0" -o agentctl .   # Go >= 1.27.4
./agentctl                 # prints:  Open: http://127.0.0.1:7777/#token=…
./agentctl url             # print the URL again later
```

To run it as a systemd user service, see `deploy/agentctl.service`.

Flags: `-addr`, `-config` (default `~/.config/agentctl/config.json`), `-token-file`, `-no-net`, `-proc`, `-v`. All config keys are optional; see `deploy/config.example.json`. Unknown keys are rejected.

## Agents as systemd services

When a detected or reporting agent is the **main process** of a `.service` run by your own user manager (not agentctl's own), its controls act on the whole service:

| Button | What runs (`systemctl --user …`) |
|---|---|
| Pause / Resume | `freeze` / `thaw` |
| Stop | `stop` |
| Kill | `stop`, then `kill --signal=SIGKILL`, so that `Restart=` cannot bring it back |

A frozen service is thawed before it is stopped or killed. Stopping ends everything in the service, and agentctl does not start units again. A temporary unit disappears once it has stopped, except that one which ends as failed (as after Kill) stays listed unless it was started with `--collect`.

Everything else keeps the process-tree signals: agents in a terminal or multiplexer, in scopes, in system services, or started by a wrapper script that does not `exec` them. To start an agent as its own service:

```sh
systemd-run --user --pty --same-dir --collect --unit=my-agent claude
```

The service gets the user manager's environment, not your shell's, so variables you exported there are missing unless you pass them with `--setenv`.

## OpenShell sandboxes

On Linux, agentctl can list [NVIDIA OpenShell](https://github.com/NVIDIA/OpenShell) sandboxes and their phases under the agents. It is off until you add this to your config:

```json
"openshell": {
  "cli": "/usr/local/bin/openshell",
  "env": {},
  "interval": "10s",
  "namespace": "default"
}
```

- `cli` is the absolute path of the `openshell` binary. `env` adds variables to its environment, such as `XDG_CONFIG_HOME`, `OPENSHELL_GATEWAY` or `OPENSHELL_WORKSPACE`; a service does not see what you export in a shell.
- agentctl only runs `sandbox list` and, for each Ready sandbox, `logs --tail`, so only the CLI's current workspace is shown. It never starts, stops or deletes a sandbox, and needs no Docker access. The CLI's own gateway credentials do allow more than listing.
- With the Docker driver, an agent running in a listed sandbox is tagged with its name. agentctl matches the volume mounted in the sandbox's container, read from `/proc`. `namespace` must match the driver's `sandbox_label` (default `default`). The volume naming is OpenShell's own and not documented: if it changes, agents are left untagged. Other drivers are not matched, and neither is Docker with the `cgroupfs` cgroup driver, as it has no `docker-<id>.scope` units.
- **Network decisions** from each sandbox's log appear in the activity feed (type Network), and the sandbox list counts the denied ones. A decision is shown once per sandbox, with at most 20 new ones a minute; for HTTP requests only the method, scheme and host are kept. They are held in memory only: they are lost when agentctl restarts, some can be missed while a stream reconnects, and OpenShell itself keeps a short log. The text comes from inside the sandbox, so treat it as a hint, not an audit trail. At most 32 sandboxes are followed.
- Pause, Stop and Kill act on an agent's processes without OpenShell knowing, so the sandbox's phase may not change.
- If the CLI fails, the list is emptied and the error is shown at the top of the page. Checked against the JSON output of OpenShell 0.1.11.

## Platform agents

```python
from agentctl_client import AgentctlReporter          # clients/python, stdlib only

with AgentctlReporter("support-triage-7", name="Support triage", model="claude-sonnet-5-5",
                      meta={"tenant": "acme", "workflow": "tickets"}) as rep:
    rep.add_usage(input_tokens=1200, output_tokens=340, cache_read_tokens=9000)
    rep.event("tool", "ticket_lookup(T-1234)")
    rep.set_status("waiting", "awaiting reviewer approval")
```

```go
r, _ := agentctl.NewReporter(agentctl.Options{ID: "nightly-summarizer-2", Model: "claude-haiku-4-5",
	Meta: map[string]string{"tenant": "northwind"}})   // clients/go/agentctl
go r.Run(ctx)                                          // sends done=true when ctx ends
r.AddUsage(agentctl.Usage{Input: 3200, Output: 410})
```

Usage is sent as a cumulative total, so a dropped heartbeat loses nothing. The clients report their own PID, which links the entry to the process: you get CPU and memory, controls, and model sockets are attributed to it rather than listed as "other LLM". For agents that use more than one model, send `cost_usd` (`add_cost` / `AddCost`), because otherwise the cumulative usage is priced at the declared model's rate. A heartbeat missing for 60s marks the agent `stale`. `cmd/demo-reporter` is a runnable example.

Raw API: `POST /api/v1/report` with `Authorization: Bearer <token>`:
`{"id","name","status":"active|waiting|idle|error","status_note","pid","model","cwd","usage":{"input_tokens","output_tokens","cache_read_tokens","cache_write_5m_tokens","cache_write_1h_tokens"},"cost_usd","meta":{},"events":[{"type","summary","time"}],"done"}`

Other endpoints: `GET /api/v1/state`, `GET /api/v1/events?since=<seq>`, `GET /api/v1/stream` (SSE, `state` and `event` messages, resumable with `Last-Event-ID`), `POST /api/v1/agents/{id}/control` `{"action":"pause|resume|terminate|kill|focus","tree":bool}`.

## Security model

The daemon runs as you and can signal your processes, so:

- It only binds to loopback and refuses any other address.
- Every API call needs a 256-bit token from `~/.config/agentctl/token`. The file is created with mode 0600, and agentctl refuses to start if the file is group- or world-readable. Other local users can reach the port but can't read the token.
- The token is never served by the daemon. The dashboard receives it in the URL **fragment**, which browsers never send to servers, and keeps it in `localStorage`.
- `Host` must be a loopback name, which blocks DNS rebinding. No CORS headers are sent, and the `Authorization` header forces a preflight, so other websites can't call the API. A strict CSP is set with no inline script, and all transcript text is rendered with `textContent`.
- Before signalling a process, agentctl opens a pidfd (Go ≥ 1.23 `os.FindProcess`) and checks the process start time it recorded at discovery. A recycled PID is therefore never signalled. You can only signal processes you could already signal yourself, and never PID 1 or agentctl itself.
- Besides the token, the only data agentctl writes is `usage-reports.jsonl` (mode 0600), the [usage history of reporting agents](#reporting-agents).
- Command lines are shown with credential-looking flags, `*_KEY=` and `*_TOKEN=` values, and `sk-…`/`ghp_…` strings masked.
- Run it as yourself, not root. As root it would show and control every user's agents.

## How the numbers are derived (and where they can be wrong)

- **Claude Code sessions** are read from `~/.claude/projects/<cwd with non-alphanumerics → '-'>/<session-id>.jsonl` (`$CLAUDE_CONFIG_DIR` is honoured). The session is tied to its process using the strongest evidence available, which the UI labels:
  - `open-fd`: Claude Code holds `/tmp/claude-<uid>/<cwd>/<session-id>/…` open.
  - `argv`: `--resume <id>` or `--session-id <id>` on the command line.
  - `heuristic`: the newest unclaimed transcript for the same cwd that was written since the process started. With two agents in the same directory, the heuristic can swap them.
- **Claude usage** is deduplicated per `(message.id, requestId)`, because one API response is written as several lines. Cache writes are split into 5-minute and 1-hour writes when the transcript records that split.
- **Codex** rollouts are read from `~/.codex/sessions/YYYY/MM/DD/` (`$CODEX_HOME` is honoured). Their token totals are cumulative and priced at the session's current model. **Codex has no default prices**: add OpenAI prices under `"pricing"` in your config, or it shows tokens with cost `n/a`.
- **Prices** are Anthropic list prices from the pricing docs page, captured 2026-12-05: standard rates, no batch, no data-residency surcharge. They're in `internal/pricing`, and any entry can be overridden in config. Models without a price are flagged as unpriced, never guessed. A `+` after a cost means part of the usage had no price.
- **Gemini CLI and the other agents** get process, network and status data, but no transcript parsing yet.
- **Status** is a heuristic built from the scheduler state, CPU over the whole tree and the last transcript turn:
  - The assistant's last turn was text and the tree is quiet: *waiting for your input*.
  - The last turn was a `tool_use` that's gone quiet: *tool pending (approval or long-running)*.
- **Network detection** reads only agentctl's own network namespace. Containerised agents and traffic sent through an HTTP proxy are invisible to it. Endpoints behind shared CDN IPs, such as OpenAI and Google, are marked `possible` because unrelated traffic to the same IPs can match. Browsers are ignored through `ignore_comms`. If you set that key, it replaces the default list.
- **Claude Code background sessions** are listed separately from the session that started them. The daemon that hosts them, and its helper processes, are not agents, and their CPU and memory are not counted. Pause, Stop and Kill on the original session leave the daemon and its sessions running. A forked session's live tokens and cost start from the fork, not from the conversation it copied.
- **Systemd unit** (Linux with cgroup v2) is the service or scope the agent's process is in, and whether the system or a user manager owns it. A unit can be shared: agents started from one terminal or multiplexer may all show the same one. For a detected agent whose unit holds nothing but it and its child processes, CPU comes from the unit, which also counts tool processes too short-lived to be seen between refreshes, and the details show the unit's memory. That figure includes file cache, so it differs from the process memory (RSS). The controls act on the agent's process tree, except as described under [Agents as systemd services](#agents-as-systemd-services).
- **Containers and sandboxes** (Linux): if an agent's working directory is not the same directory at that path for agentctl, the details say it is in the agent's own filesystem. No transcript is matched to it, so it shows no session, tokens or cost, and **Focus** is not offered.
- **Frozen** agents (`systemctl freeze` or any other use of the cgroup freezer) show as paused. Except for an agent controlled as a service (below), signals cannot thaw a cgroup, so thaw it with the tool that froze it. Until then only **Kill** is offered, and not for a `.service`: systemd can get stuck if a frozen service with `Restart=` is killed.
- **Pausing** an agent mid-request can make its API stream time out when you resume it.

## Usage over time

The **Usage** tab (or press `u`) charts tokens and cost per day, week or month, stacked by model, for the last 7 days, 30 days, 90 days, a year, or all time. The **24 hours** range charts them per hour instead: the current, unfinished hour and the 23 before it, in the machine's local time. The same data is at `GET /api/v1/usage?days=N` (`0` = everything), or by hour at `?hours=N` (1 to 24).

**Week over week** compares this week so far (Monday to today) with the same days last week, per model, and the last full week with the one before. It does not depend on the selected range. Grouped by week, hovering a bar shows its change from the week before. "new" means there was nothing to compare with.

For Claude Code (`~/.claude/projects`, including sub-agent files, plus `~/.config/claude`) and Codex CLI (`~/.codex/sessions`) it is rebuilt from the transcripts they already keep, so it works retroactively and survives restarts. Agents that [report over the API](#platform-agents) have no transcript, so agentctl saves what their reports add. Things to know:

- **Gemini CLI and other agents with neither a transcript nor reports do not appear.**
- **It can only see what is still on disk.** Delete or rotate your transcripts and that history is gone.
- **Transcript history uses the same accounting as the live view** (the same Claude deduplication and price table), but additionally deduplicates across files, since resumed sessions and sub-agents can repeat a response. A test checks that the history totals equal the live totals for the same file.
- **Codex tokens are counted, but not priced** unless you add prices to your config (see above). The chart's Cost view then leaves them out and says so; switch to Tokens to see them.
- **Days use the machine's local time zone**; weeks start on Monday. A request is placed on the day of its transcript timestamp.
- **`CLAUDE_CONFIG_DIR` and `CODEX_HOME` are read from agentctl's own environment.** Started as a systemd, launchd or Scheduled Task service it will not see a value you export in a shell; the defaults under your home directory are used.
- The first scan runs in the background (the tab shows "Scanning…"), then unchanged files are not re-read. A very large history is reparsed only for the files that changed.

### Reporting agents

Their history is kept in `usage-reports.jsonl` in agentctl's config directory (`~/.config/agentctl`, or `%AppData%\agentctl` on Windows), mode 0600: time, agent ID, process identity, model, token counts and cost. Events, status notes, `meta` and paths are not saved. Delete the file while agentctl is stopped to forget it; the next report of a still-running agent then counts its whole total again.

- **It starts when you upgrade.** Earlier reports were never saved.
- **Restarts are recognised** by the reported `pid` and its start time. Without a usable pid (none sent, a different PID namespace, or Windows), a restart is noticed only when a total goes down, so a restarted agent that has already passed its old total is undercounted.
- **Send running totals** (the bundled clients do). Usage is placed at the time of the report that carried it, so anything used while agentctl was down lands on the day of the next report. Usage after an agent's last delivered report is lost.
- **Cost** is your `cost_usd` if you send it, which is exact. Otherwise each increase is priced at the model named in that report; for a model with a long-context price tier, a large increase can be charged at the higher rate even though each request was small.
- **No request counts**, because reports do not carry them.
- **Counted twice** if an agent both reports and writes a Claude Code or Codex transcript. For such an agent, report status and events but never add usage or cost.
- Run only one agentctl per config directory.

## Layout

```
main.go                      flags, wiring, embedded UI
internal/procfs              /proc readers (stat, fds, environ)
internal/classify            agent / MCP rules
internal/netwatch            /proc/net/tcp{,6} + endpoint resolution
internal/transcript          Claude Code + Codex tailers, session discovery, per-file usage extraction
internal/openshell           OpenShell sandbox list and log following, through the openshell CLI
internal/usage               usage history: scans transcripts, saves what reports add, buckets by local day
internal/pricing             price table, cost
internal/monitor             discovery loop, status, ingest, controls, event hub
internal/control             pidfd-guarded signals, tmux focus
internal/server              HTTP API, SSE, auth
web/                         dashboard (vanilla JS, no build step)
clients/python, clients/go   heartbeat clients
```

`go test -race ./...` runs every test, including an end-to-end test against the real `/proc`. That test starts a fake agent with an MCP child, attaches a transcript, prices it, then pauses, resumes and kills the process tree.

## macOS notes

The macOS and Windows builds are new and have had less real-world use than Linux. If something misbehaves, please open an issue with your macOS version and what `agentctl` showed.

If you download the archive in a browser instead of using the installer, macOS quarantines the binary and refuses to open it because it is not notarized. Clear that with `xattr -d com.apple.quarantine ./agentctl` (the installer script is not affected).

The macOS backend reads processes with the system `ps` and `lsof` (no cgo, no extra dependencies), so it is a little heavier than Linux's `/proc` and has known limits:

- No tmux **Focus** button, and no `CLAUDE_CONFIG_DIR` / `CODEX_HOME` overrides (the default `~/.claude` and `~/.codex` are used): macOS gives no cheap way to read another process's environment.
- Command lines are reconstructed from `ps` output, so an agent started from a path containing spaces may be misclassified.
- Pause, stop and kill verify the process identity and then signal it. Linux uses a pidfd to make that atomic; macOS has none, so a PID reused within the same instant could in theory be signalled.
- Connections to model APIs are found with one `lsof` call per scan, which costs more CPU than reading `/proc/net/tcp`.

## Windows notes

The Windows build starts the daemon and dashboard and accepts reports from platform agents (`POST /api/v1/report`, with the Python and Go clients), but it does **not** discover processes yet: no coding agents, MCP servers or LLM-calling processes appear, and there are no Pause, Stop or Kill controls. The dashboard says so in a banner. A PID in a report is ignored, since it cannot be verified.

The token lives in `%AppData%\agentctl\token` and the config in `%AppData%\agentctl\config.json`; the clients look there too. Windows has no Unix file modes, so the "token file must be 0600" check is skipped there and the profile directory's ACLs apply. Under WSL2 the Linux build works as on any Linux machine and sees processes inside WSL only.

## License

[MIT](LICENSE)
