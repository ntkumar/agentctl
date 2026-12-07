"""Heartbeat client for agentctl (stdlib only).

Usage in a platform agent:

    from agentctl_client import AgentctlReporter

    rep = AgentctlReporter("support-triage-7", name="Support triage", model="claude-sonnet-5-5",
                           meta={"tenant": "acme", "workflow": "tickets"})
    rep.start()                        # background heartbeat every 10s
    rep.add_usage(input_tokens=1200, output_tokens=340, cache_read_tokens=9000)
    rep.event("tool", "ticket_lookup(ticket_id=T-1234)")
    rep.set_status("waiting", "awaiting reviewer approval")
    ...
    rep.stop(done=True)

Reporting never raises into the agent: failures are logged at DEBUG and the
next heartbeat retries. Usage is accumulated locally and sent as a running
total, so a lost heartbeat loses nothing.
"""

from __future__ import annotations

import json
import logging
import os
import threading
import time
import urllib.error
import urllib.request
from datetime import datetime, timezone
from pathlib import Path

log = logging.getLogger("agentctl")

_USAGE_KEYS = ("input_tokens", "output_tokens", "cache_read_tokens",
               "cache_write_5m_tokens", "cache_write_1h_tokens")


def _default_token_path() -> Path:
    # Same lookup as the daemon: XDG_CONFIG_HOME, else %AppData% on Windows,
    # else ~/.config.
    base = os.environ.get("XDG_CONFIG_HOME")
    if not base and os.name == "nt":
        base = os.environ.get("APPDATA")
    if not base:
        base = os.path.join(Path.home(), ".config")
    return Path(base) / "agentctl" / "token"


class AgentctlReporter:
    def __init__(self, agent_id: str, *, name: str | None = None, model: str | None = None,
                 meta: dict[str, str] | None = None, url: str | None = None,
                 token: str | None = None, interval: float = 10.0, report_pid: bool = True):
        self.agent_id = agent_id
        self.name = name or agent_id
        self.model = model
        self.meta = dict(meta or {})
        self.url = (url or os.environ.get("AGENTCTL_URL") or "http://127.0.0.1:7777").rstrip("/")
        self._token = token or os.environ.get("AGENTCTL_TOKEN")
        self.interval = interval
        self.pid = os.getpid() if report_pid else 0
        self._lock = threading.Lock()
        self._usage = dict.fromkeys(_USAGE_KEYS, 0)
        self._cost: float | None = None
        self._events: list[dict] = []
        self._status, self._note = "active", ""
        self._stop = threading.Event()
        self._thread: threading.Thread | None = None

    # -- state updates (thread-safe, cheap) -----------------------------------
    def add_usage(self, **tokens: int) -> None:
        with self._lock:
            for k, v in tokens.items():
                if k not in self._usage:
                    raise KeyError(f"unknown usage key {k!r}; expected one of {_USAGE_KEYS}")
                self._usage[k] += int(v)

    def add_cost(self, usd: float) -> None:
        """Report cost yourself (multi-model agents); otherwise agentctl prices by `model`."""
        with self._lock:
            self._cost = (self._cost or 0.0) + float(usd)

    def event(self, type_: str, summary: str) -> None:
        with self._lock:
            self._events.append({"type": type_, "summary": summary[:300],
                                 "time": datetime.now(timezone.utc).isoformat()})
            del self._events[:-100]  # server accepts <=100 per report

    def set_status(self, status: str, note: str = "") -> None:
        if status not in ("active", "waiting", "idle", "error"):
            raise ValueError("status must be active, waiting, idle or error")
        with self._lock:
            self._status, self._note = status, note

    # -- transport ------------------------------------------------------------
    def _token_value(self) -> str:
        if not self._token:
            self._token = _default_token_path().read_text().strip()
        return self._token

    def flush(self, done: bool = False) -> bool:
        with self._lock:
            events, self._events = self._events, []
            body = {"id": self.agent_id, "name": self.name, "status": self._status,
                    "status_note": self._note, "pid": self.pid, "usage": dict(self._usage),
                    "meta": self.meta, "events": events, "done": done, "cwd": os.getcwd()}
            if self.model:
                body["model"] = self.model
            if self._cost is not None:
                body["cost_usd"] = self._cost
        try:
            req = urllib.request.Request(
                self.url + "/api/v1/report", data=json.dumps(body).encode(), method="POST",
                headers={"Content-Type": "application/json",
                         "Authorization": "Bearer " + self._token_value()})
            with urllib.request.urlopen(req, timeout=3):
                return True
        except (urllib.error.URLError, OSError, ValueError) as e:
            log.debug("agentctl report failed: %s", e)
            with self._lock:  # keep events for the next attempt
                self._events[:0] = events
                del self._events[:-100]
            return False

    def _loop(self) -> None:
        while not self._stop.wait(self.interval):
            self.flush()

    def start(self) -> "AgentctlReporter":
        self.flush()
        self._thread = threading.Thread(target=self._loop, name="agentctl-heartbeat", daemon=True)
        self._thread.start()
        return self

    def stop(self, done: bool = True) -> None:
        self._stop.set()
        if self._thread:
            self._thread.join(timeout=self.interval + 1)
        self.flush(done=done)

    def __enter__(self) -> "AgentctlReporter":
        return self.start()

    def __exit__(self, exc_type, exc, tb) -> None:
        if exc is not None:
            self.set_status("error", f"{exc_type.__name__}: {exc}"[:200])
        self.stop(done=True)


if __name__ == "__main__":  # smoke test: python agentctl_client.py
    logging.basicConfig(level=logging.DEBUG)
    with AgentctlReporter("demo-python", name="Demo (python)", model="claude-haiku-4-5", interval=2) as r:
        for i in range(5):
            r.add_usage(input_tokens=1000, output_tokens=200)
            r.event("tool", f"demo_step({i})")
            time.sleep(1)
