# Trying agentctl with OpenShell

Two sandboxes running a stand-in agent, so you can see the sandbox list, agent tags and network events without a real agent or API key. See [docs/openshell.md](../../docs/openshell.md) for what each part means.

You need Linux, agentctl 0.7.0 or later, Docker, and the `openshell` CLI (tested with 0.1.11, Docker driver). The sandboxes contact `example.com`.

## 1. A gateway

If `openshell sandbox list` already works, skip this.

Otherwise set one up as [OpenShell](https://github.com/NVIDIA/OpenShell) describes. Where its installer does not support your distribution, `gateway.sh start` runs the gateway image as a container. It does **not** create the configuration: you need a `gateway.toml`, its `state/` directory with certificates, and a CLI registered against it, all of which are OpenShell's to document. **The container gets the Docker socket**, which is root-equivalent access.

## 2. Sandboxes

```sh
./up.sh
```

It prints the config keys to add to agentctl. If your CLI or its settings are not in the default places, say so:

```sh
OPENSHELL=~/openshell/bin/openshell \
XDG_CONFIG_HOME=~/openshell/cli-config XDG_STATE_HOME=~/openshell/cli-state \
AGENTCTL_NAMESPACE=my-sandbox-label ./up.sh
```

`AGENTCTL_NAMESPACE` is needed only if your gateway changes the Docker driver's `sandbox_label`.

## 3. What to expect

- `agentctl-test-alpha` and `agentctl-test-beta`, `Ready`, with a rising denied count. The denials are deliberate.
- Two "Sandbox test agent" cards, each tagged with its sandbox.
- Network events: an allowed `GET`, a denied `POST` and a denied `blocked.example.net`.

## 4. Clean up

```sh
./down.sh            # with the same OPENSHELL and XDG_* variables as up.sh
./gateway.sh stop    # only if you started it
```

Then remove the added config keys and restart agentctl.
