"""The transport hint names the tunnel check instead of another DB call.

Receipt (2026-12-18): on a half-open tunnel every call waited on the 900 s
read timeout, and the transport hint sent the agent to `check_connection`
"to confirm" — the same wait again — without naming the tunnel tool. Only
`check_connection` produced a hint at all: the other tools swallowed the
exception into a bare `{"error": ...}`. Every tool now fails inside the
handshake bound and returns `connection` plus a `hint` that says what to
run: `db-tunnel status <connection>`, then `db-tunnel up <connection>`
when it is down.

`server.py` installs process-wide logging and excepthook hooks at import,
so the tool functions run in a child process over a scratch `db.ini`.
"""

import json
import os
import socket
import subprocess
import sys
import threading
from pathlib import Path

import pymysql
import pytest
from clickhouse_driver import errors

sys.path.insert(0, str(Path(__file__).resolve().parent.parent))

from db_query import error_hint  # noqa: E402

ROOT = Path(__file__).resolve().parent.parent

HANDSHAKE = 0.3  # scratch db.ini: seconds a hello may take
BOUND = 5.0      # a tool call must be long done by then

_CHILD = r'''
import json, sys, time
sys.path.insert(0, sys.argv[1])
import server

out = {}
for tool, section in json.loads(sys.argv[2]):
    if tool == "check_connection":
        call = lambda: server.check_connection(section)
    elif tool == "list_tables":
        call = lambda: server.list_tables_tool(section)
    elif tool in ("query", "explain"):
        call = lambda: getattr(server, tool)("SELECT 1", section)
    else:  # get_table_definition, get_info
        call = lambda: getattr(server, tool)("no_such_table", section)
    start = time.monotonic()
    out[f"{tool}@{section}"] = {
        "payload": json.loads(call()),
        "elapsed": round(time.monotonic() - start, 2),
    }
print(json.dumps(out))
'''

_CALLS = [
    # A tunnel whose local port accepts and whose ssh connection is half-dead.
    ("check_connection", "ck-hang"),
    ("query", "ck-hang"),
    ("get_table_definition", "ck-hang"),
    ("list_tables", "ck-hang"),
    ("check_connection", "db-hang"),
    ("query", "db-hang"),
    ("explain", "db-hang"),
    ("get_info", "db-hang"),
    # The MCP name may use underscores; the db.ini section (and db-tunnel) uses dashes.
    ("check_connection", "ck_hang"),
    # A tunnel that is down outright: nothing listens on the port.
    ("check_connection", "ck-refused"),
    ("query", "ck-refused"),
    # Not a transport error: its hint must stay as it was.
    ("check_connection", "no-such-connection"),
]

_TRANSPORT = [(tool, section) for tool, section in _CALLS if section != "no-such-connection"]


def _free_port() -> int:
    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]


@pytest.fixture(scope="module")
def tool_errors(tmp_path_factory):
    """{tool@section: {payload, elapsed}} for every call, from one child run."""
    srv = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    srv.bind(("127.0.0.1", 0))
    srv.listen(16)
    held = []

    def accept_loop():
        while True:
            try:
                conn, _ = srv.accept()
            except OSError:
                return
            held.append(conn)  # kept open; never sends a byte

    threading.Thread(target=accept_loop, daemon=True).start()

    scratch = tmp_path_factory.mktemp("transport-hint")
    (scratch / "db.ini").write_text(
        f"[ck-hang]\ntype = clickhouse\nhost = 127.0.0.1\nport = {srv.getsockname()[1]}\n"
        f"user = x\npassword = x\nhandshake_timeout = {HANDSHAKE}\n\n"
        f"[db-hang]\ntype = mysql\nhost = 127.0.0.1\nport = {srv.getsockname()[1]}\n"
        f"user = x\npassword = x\nhandshake_timeout = {HANDSHAKE}\n\n"
        f"[ck-refused]\ntype = clickhouse\nhost = 127.0.0.1\nport = {_free_port()}\n"
        f"handshake_timeout = {HANDSHAKE}\n"
    )
    env = {**os.environ, "SQL_BUDDY_CONFIG": str(scratch),
           "DB_QUERY_HISTORY_DIR": str(scratch / "cache")}
    try:
        proc = subprocess.run(
            [sys.executable, "-c", _CHILD, str(ROOT), json.dumps(_CALLS)],
            cwd=str(ROOT), env=env, stdin=subprocess.DEVNULL,
            capture_output=True, text=True, timeout=60,
        )
    finally:
        srv.close()
        for conn in held:
            conn.close()
    assert proc.returncode == 0, f"tools did not return:\n{proc.stderr[-2000:]}"
    return json.loads(proc.stdout.strip().splitlines()[-1])


def _section(section: str) -> str:
    """db.ini spells the section with dashes; the MCP param may not."""
    return section.replace("_", "-")


def test_silent_listener_calls_return_inside_the_bound(tool_errors):
    for tool, section in _TRANSPORT:
        if "refused" in section:
            continue
        assert tool_errors[f"{tool}@{section}"]["elapsed"] < BOUND, (tool, section)


def test_transport_error_json_names_the_tunnel_tool(tool_errors):
    for tool, section in _TRANSPORT:
        payload = tool_errors[f"{tool}@{section}"]["payload"]
        assert payload["error"], (tool, section)                  # it failed ...
        assert payload["connection"] == section                   # ... naming the endpoint ...
        hint = payload["hint"]                                    # ... and the way out
        assert f"db-tunnel status {_section(section)}" in hint, (tool, section)
        assert f"db-tunnel up {_section(section)}" in hint, (tool, section)
        assert "check_connection" not in hint, (tool, section)


def test_transport_hint_names_external_tunnel_mode(tool_errors):
    for tool, section in _TRANSPORT:
        if "refused" in section:
            continue
        assert "External tunnel mode" in tool_errors[f"{tool}@{section}"]["payload"]["hint"]


def test_unknown_connection_hint_is_untouched(tool_errors):
    """A wrong name is still a config problem, not a tunnel problem."""
    payload = tool_errors["check_connection@no-such-connection"]["payload"]
    assert "list_connections" in payload["hint"]
    assert "db-tunnel" not in payload["hint"]


# --- the classifier, on the drivers' real exception classes (in-process) ----

def test_clickhouse_timeout_is_a_transport_error_however_it_is_worded():
    """What a bounded hello raises: the text has no word to match on."""
    exc = errors.SocketTimeoutError("(127.0.0.1:20095)")
    assert str(exc) == "Code: 209. (127.0.0.1:20095)"
    hint = error_hint(exc, "ck-prod")["hint"]
    assert "db-tunnel status ck-prod" in hint


def test_mysql_lost_connection_codes_are_transport_errors():
    exc = pymysql.err.OperationalError(2006, "MySQL server has gone away")
    assert "db-tunnel status <connection>" in error_hint(exc)["hint"]


def test_db_side_errors_are_not_transport_errors():
    """An auth failure or a server-side error is the database answering."""
    auth = pymysql.err.OperationalError(
        1045, "Access denied for user 'x'@'127.0.0.1' (using password: YES)")
    assert "db-tunnel" not in error_hint(auth, "db")["hint"]
    assert "authentication" in error_hint(auth, "db")["hint"]
    server = errors.ServerException("Missing columns: 'x'", code=47)
    assert error_hint(server, "ck") == {}
