# OpenShell sandboxes

agentctl can work alongside [NVIDIA OpenShell](https://github.com/NVIDIA/OpenShell), which runs agents in sandboxes with a network and filesystem policy. Available from v0.7.0, on Linux only, and off until you configure it.

## How this differs from other agents

Everything else agentctl watches is an ordinary process on your machine. An agent in a sandbox is also one, but it lives in a container:

| | Agent on your machine | Agent in a sandbox |
|---|---|---|
| Found by | `/proc` scan | the same scan (with the Docker driver) |
| CPU, memory, Pause, Stop, Kill | yes | yes, but OpenShell is not told |
| Session, tokens, cost | from its transcript | **not available**: its files are not your files |
| Working directory | a path on your machine | a path inside the sandbox |
| Network | its sockets, read from `/proc` | allowed and denied decisions, read from OpenShell's logs |
| tmux **Focus** | yes | no |

agentctl reads from two places: your machine's `/proc` for the processes, and the `openshell` command for the sandboxes and their logs.

## Requirements

- Linux.
- A working `openshell` command that is already set up to reach your gateway. agentctl does not install or configure OpenShell.
- To tag agents with their sandbox: the gateway's **Docker** compute driver, with Docker using the `systemd` cgroup driver.

This has been tested with OpenShell **0.1.11** and the Docker driver, with sandbox processes running under the same user ID as agentctl. Other versions, drivers and user IDs are untested.

## Setup

First check that the command works for your user:

```sh
openshell sandbox list
```

Then add an `openshell` block to `~/.config/agentctl/config.json` and restart agentctl:

```json
{
  "openshell": {
    "cli": "/usr/local/bin/openshell",
    "env": { "XDG_CONFIG_HOME": "/home/you/.config" },
    "interval": "10s",
    "namespace": "default"
  }
}
```

| Key | Required | Meaning |
|---|---|---|
| `cli` | yes | Absolute path of the `openshell` binary (`command -v openshell`). |
| `env` | no | Variables added to the command's environment, such as `XDG_CONFIG_HOME`, `XDG_STATE_HOME`, `OPENSHELL_GATEWAY` or `OPENSHELL_WORKSPACE`. |
| `interval` | no | How often to list sandboxes. Default `10s`, or `interval` (the scan interval) if that is longer. At least `2s`, and not shorter than the scan interval. |
| `namespace` | no | Must equal the Docker driver's `sandbox_label` in the gateway's configuration. Default `default`. |

**Running agentctl as a service:** it does not see variables you export in your shell. If `openshell` needs any, put them in `env`.

Versions before 0.7.0 refuse to start when the config has an `openshell` block, so remove it if you downgrade.

To try it with throwaway sandboxes, see [scripts/openshell-test](../scripts/openshell-test/README.md).

## What you see

**Sandbox list.** Under the agents: each sandbox's name, phase, exit code, number of agents and number of denied connections. The search box does not filter this list.

**Sandboxed agents.** They appear with your other agents, detected by command line in the usual way (add `agent_rules` for your own programs). Each is tagged with its sandbox. Its details show the sandbox's phase, and its recent activity includes the sandbox's network decisions.

**Network events.** In the activity feed, under type **Network**, for example:

```
allowed curl → example.com:443
allowed GET https://example.com
denied POST https://example.com
denied name lookup blocked.example.net
```

A **denied** entry means OpenShell's policy blocked something. It is not an agentctl error.

- Each distinct decision is announced once per sandbox, while the denied count includes repeats. Hover over the count for the latest one.
- At most 20 new decisions per sandbox are announced each minute. The rest are only counted.
- On connecting, agentctl reads the last 20 log lines, so counts can start above zero.
- Decisions belong to the sandbox, not to one process in it.
- For HTTP requests only the method, scheme and host are kept, not the path.
- Everything is held in memory. Restarting agentctl clears it, and some decisions can be missed while a log stream reconnects.

**This is not an audit log.** The names and addresses come from inside the sandbox. Use OpenShell's own logging where you need a record.

## Controls

**Pause**, **Resume**, **Stop** and **Kill** send signals to the agent's processes, as for any other agent. OpenShell does not know, so a sandbox can still show `Ready` while its agent is paused or gone.

agentctl cannot start, stop or delete a sandbox. Use `openshell sandbox stop`, `start` and `delete`.

## Security

- agentctl runs only `openshell sandbox list` and, for each `Ready` sandbox, `openshell logs --tail`.
- It needs **no access to the Docker socket**.
- The `openshell` command uses your gateway credentials, which allow more than listing. Whoever can change agentctl's config chooses which program it runs.
- From each sandbox record it keeps the ID, name, phase, exit code, creation time and workspace. Annotations and key fingerprints are not read.
- Text from sandbox logs is shown as text only, and never decides what a control acts on.

## How agents are matched to sandboxes

OpenShell does not say which processes belong to a sandbox. With the Docker driver, each sandbox's container mounts a volume whose name is derived from `namespace` and the sandbox ID. agentctl reads the mounts of the container's first process from `/proc` and compares that name with each listed sandbox.

This naming is internal to OpenShell and undocumented. If a release changes it, agents are left untagged; they are not tagged with the wrong sandbox. The sandbox list and network events do not depend on it.

## Limits

- Only the command's current workspace is shown (set `OPENSHELL_WORKSPACE` in `env` to choose another).
- Logs of at most 32 sandboxes are followed.
- Reporting to agentctl's [report API](../README.md#platform-agents) from inside a sandbox is untested.

## Troubleshooting

| Symptom | Check |
|---|---|
| agentctl does not start | The log names the problem: `cli` must be an absolute path, unknown keys are rejected, and versions before 0.7.0 do not know `openshell`. |
| A warning starting `openshell sandbox list:` and no sandboxes | Run the same command as your user, with the variables from `env`. Is the gateway running? The list is cleared while the command fails. |
| No sandbox list and no warning | There are no sandboxes in the current workspace, or the system is not Linux (see the log). |
| Agents in a sandbox are not tagged | `namespace` matches `sandbox_label`; the gateway uses the Docker driver; the agent's **unit** in its details looks like `docker-<id>.scope`. |
| No tokens or cost for a sandboxed agent | Expected: its transcript is inside the sandbox. |
| No network events | The sandbox must be `Ready`. The service log warns when a log stream first stops (`journalctl --user -u agentctl`). |
