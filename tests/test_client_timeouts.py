"""Writer/reader contract: _create_* injects default timeouts, db.ini wins.

Receipt (2026-11-04): a sql-buddy MCP process pinned the mini at ~950% CPU
with 83 worker threads parked forever in socket reads — pymysql/clickhouse
clients were built with no connect/read timeouts, so a black-holed tunnel
endpoint parked every calling thread permanently. These tests pin the fix:
defaults are injected, explicit section keys override them.

Receipt (2026-12-18): the same class came back as silence. The 900 s read
timeout also covered the first hello (the driver handshake), so on a tunnel
whose local listener accepts but whose ssh connection is half-dead, three
tool calls in a row (two get_table_definition + query batches, then
check_connection) never returned until a human interrupted them. The
handshake now has its own bound (`handshake_timeout`, default 15 s) and the
long read timeout stays for queries. The socket tests below are that
incident on the real drivers: against a listener that never answers they
fail inside a fraction of a second, and against one that answers they pin
that the long timeout is what a query runs under afterwards.
"""

import socket
import threading
import time

import pytest
from clickhouse_driver import errors
from pymysql.constants import CLIENT

from connections.manager import DEFAULT_HANDSHAKE_TIMEOUT, DBManager


class _Capture:
    """Records the kwargs it was constructed with; never touches a network."""

    def __init__(self, **kwargs):
        self.kwargs = kwargs


class _FakeSocket:
    def __init__(self):
        self.timeouts = []

    def settimeout(self, timeout):
        self.timeouts.append(timeout)


class _FakeClickHouseConnection:
    """Mirrors clickhouse_driver: the hello is read under whatever
    send_receive_timeout the connection carries when connect() runs."""

    def __init__(self):
        self.socket = _FakeSocket()
        self.send_receive_timeout = None
        self.connected = False

    def connect(self):
        self.socket.settimeout(self.send_receive_timeout)
        self.connected = True


class _FakeClickHouseClient(_Capture):
    def __init__(self, **kwargs):
        super().__init__(**kwargs)
        self.connection = _FakeClickHouseConnection()
        self.connections = []  # alt_hosts; none unless a test adds them

    def get_connection(self):
        # The driver's rotation: the current connection goes to the back and
        # the first in line comes up.
        self.connections.append(self.connection)
        self.connection = self.connections.pop(0)
        return self.connection


def _fake_pymysql(seen):
    class _Conn(_Capture):
        """Mirrors pymysql: connect() reads the greeting under read_timeout."""

        def __init__(self, **kwargs):
            super().__init__(**kwargs)
            self._read_timeout = kwargs.get("read_timeout")
            self._sock = _FakeSocket()
            self._sock.settimeout(self._read_timeout)

    return type("P", (), {"connect": staticmethod(lambda **kw: seen.update(kw) or _Conn(**kw))})


def _tunnels_off(monkeypatch):
    # No tunnels in these sections -> TunnelManager stays idle.
    import connections.manager as m
    monkeypatch.setattr(m, "_get_tunnel_manager",
                        lambda: type("T", (), {"block_for": staticmethod(lambda s: None),
                                               "local_port_for": staticmethod(lambda s: None),
                                               "generation": staticmethod(lambda b: 0)})())


_BASE_INI = (
    "[ck-default]\n"
    "type = clickhouse\n"
    "host = db.example\n"
    "\n"
    "[ck-explicit]\n"
    "type = clickhouse\n"
    "host = db.example\n"
    "connect_timeout = 3\n"
    "send_receive_timeout = 60\n"
    "\n"
    "[ck-handshake]\n"
    "type = clickhouse\n"
    "host = db.example\n"
    "handshake_timeout = 4\n"
    "\n"
    "[mysql-default]\n"
    "type = mysql\n"
    "host = db.example\n"
    "\n"
    "[mysql-explicit]\n"
    "type = mysql\n"
    "host = db.example\n"
    "connect_timeout = 2\n"
    "read_timeout = 30\n"
    "\n"
    "[mysql-short-read]\n"
    "type = mysql\n"
    "host = db.example\n"
    "read_timeout = 5\n"
    "\n"
    "[mysql-handshake]\n"
    "type = mysql\n"
    "host = db.example\n"
    "handshake_timeout = 2\n"
)


def _manager(tmp_path, monkeypatch, extra=""):
    ini = tmp_path / "db.ini"
    ini.write_text(_BASE_INI + extra)
    _tunnels_off(monkeypatch)
    return DBManager(str(ini))


@pytest.fixture
def manager(tmp_path, monkeypatch):
    return _manager(tmp_path, monkeypatch)


# ---------------------------------------------------------------- ClickHouse

def test_clickhouse_defaults_injected(manager, monkeypatch):
    monkeypatch.setattr("connections.manager.Client", _FakeClickHouseClient)
    client = manager._create_clickhouse_client("ck-default")
    assert client.kwargs["connect_timeout"] == 10
    assert client.kwargs["send_receive_timeout"] == 900
    # The hello is read under the handshake bound; queries get the long timeout.
    assert client.connection.socket.timeouts == [DEFAULT_HANDSHAKE_TIMEOUT, 900]
    assert client.connection.send_receive_timeout == 900


def test_clickhouse_section_overrides(manager, monkeypatch):
    monkeypatch.setattr("connections.manager.Client", _FakeClickHouseClient)
    client = manager._create_clickhouse_client("ck-explicit")
    assert client.kwargs["connect_timeout"] == 3
    assert client.kwargs["send_receive_timeout"] == 60
    assert client.connection.socket.timeouts == [DEFAULT_HANDSHAKE_TIMEOUT, 60]
    assert client.connection.send_receive_timeout == 60


def test_clickhouse_handshake_key_overrides(manager, monkeypatch):
    monkeypatch.setattr("connections.manager.Client", _FakeClickHouseClient)
    client = manager._create_clickhouse_client("ck-handshake")
    # sql-buddy's own key: consumed here, never forwarded to the driver.
    assert "handshake_timeout" not in client.kwargs
    assert client.connection.socket.timeouts == [4, 900]


def test_clickhouse_alt_hosts_keep_their_failover_under_the_bound(manager, monkeypatch):
    """A down primary hands over to the next host - as before this bound -
    and that host's hello is bounded too."""
    made = []

    def client(**kw):
        fake = _FakeClickHouseClient(**kw)
        primary, alt = fake.connection, _FakeClickHouseConnection()

        def refuse():
            raise errors.NetworkError("Connection refused(198.51.100.1:9000)")

        primary.connect = refuse
        fake.connections = [alt]
        made.append((primary, alt))
        return fake

    monkeypatch.setattr("connections.manager.Client", client)
    client = manager._create_clickhouse_client("ck-default")
    primary, alt = made[0]
    assert client.connection is alt                          # the alt host answered
    assert primary.send_receive_timeout == DEFAULT_HANDSHAKE_TIMEOUT   # under the same bound
    assert alt.socket.timeouts == [DEFAULT_HANDSHAKE_TIMEOUT, 900]


@pytest.mark.parametrize("value", ["S3CRET-not-a-number", "0", "-5"])
def test_handshake_key_must_be_a_positive_number(manager, monkeypatch, value):
    """A bad value fails here, named by key only - never by value."""
    monkeypatch.setattr("connections.manager.Client", _FakeClickHouseClient)
    with open(manager.config_file, "a") as f:
        f.write(f"\n[ck-bad]\ntype = clickhouse\nhost = db.example\n"
                f"handshake_timeout = {value}\n")
    with pytest.raises(ValueError, match=r"\[ck-bad\] handshake_timeout must be a number") as caught:
        DBManager(manager.config_file)._create_clickhouse_client("ck-bad")
    assert "not-a-number" not in str(caught.value)


# -------------------------------------------------------------------- MySQL

def test_mysql_defaults_injected(manager, monkeypatch):
    seen = {}
    monkeypatch.setattr("connections.manager.pymysql", _fake_pymysql(seen))
    wrapper = manager._create_mysql_client("mysql-default")
    assert seen["connect_timeout"] == 10
    # pymysql reads the server greeting under read_timeout inside connect().
    assert seen["read_timeout"] == DEFAULT_HANDSHAKE_TIMEOUT
    assert seen["write_timeout"] == 900
    assert wrapper._conn._sock.timeouts == [DEFAULT_HANDSHAKE_TIMEOUT, 900]
    assert wrapper._conn._read_timeout == 900


def test_mysql_section_overrides(manager, monkeypatch):
    seen = {}
    monkeypatch.setattr("connections.manager.pymysql", _fake_pymysql(seen))
    wrapper = manager._create_mysql_client("mysql-explicit")
    assert seen["connect_timeout"] == 2
    assert seen["read_timeout"] == DEFAULT_HANDSHAKE_TIMEOUT
    # Not set in the section -> default still injected alongside overrides.
    assert seen["write_timeout"] == 900
    assert wrapper._conn._read_timeout == 30


def test_mysql_short_read_timeout_also_bounds_the_handshake(manager, monkeypatch):
    seen = {}
    monkeypatch.setattr("connections.manager.pymysql", _fake_pymysql(seen))
    wrapper = manager._create_mysql_client("mysql-short-read")
    assert seen["read_timeout"] == 5
    assert wrapper._conn._read_timeout == 5


def test_mysql_handshake_key_overrides(manager, monkeypatch):
    seen = {}
    monkeypatch.setattr("connections.manager.pymysql", _fake_pymysql(seen))
    wrapper = manager._create_mysql_client("mysql-handshake")
    assert "handshake_timeout" not in seen
    assert seen["read_timeout"] == 2
    assert wrapper._conn._sock.timeouts == [2, 900]
    assert wrapper._conn._read_timeout == 900


# ------------------------------------------------ real drivers, real sockets

def _listen() -> socket.socket:
    srv = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    srv.bind(("127.0.0.1", 0))
    srv.listen(8)
    return srv


def _start_server(handle):
    """Serve the one client a test opens with handle(conn). Returns the port
    and a list the thread fills with its own failures (never lost)."""
    srv = _listen()
    failures = []

    def run():
        try:
            conn, _ = srv.accept()
            try:
                handle(conn)
            finally:
                conn.close()
        except Exception as e:  # noqa: BLE001
            failures.append(repr(e))
        finally:
            srv.close()

    threading.Thread(target=run, daemon=True).start()
    return srv.getsockname()[1], failures


def _bounded(build, ceiling):
    """Run build() in a daemon thread so an unbounded call fails the test at
    the ceiling instead of hanging the suite."""
    box = {}

    def run():
        t0 = time.monotonic()
        try:
            build()
            box["outcome"] = "returned"
        except Exception as e:  # noqa: BLE001
            box["outcome"] = f"raised {type(e).__name__}: {e}"
        box["elapsed"] = round(time.monotonic() - t0, 2)

    thread = threading.Thread(target=run, daemon=True)
    thread.start()
    thread.join(ceiling)
    if thread.is_alive():
        pytest.fail(f"still blocked after {ceiling}s: the handshake is not bounded")
    return box


# --- a listener that accepts and never answers: a tunnel whose ssh is half-dead

@pytest.fixture
def silent_listener():
    srv = _listen()
    held = []

    def accept_loop():
        while True:
            try:
                conn, _ = srv.accept()
            except OSError:
                return
            held.append(conn)  # kept open; never sends a byte

    threading.Thread(target=accept_loop, daemon=True).start()
    yield srv.getsockname()[1]
    srv.close()
    for conn in held:
        conn.close()


def test_clickhouse_handshake_is_bounded_on_a_silent_listener(tmp_path, monkeypatch, silent_listener):
    db = _manager(tmp_path, monkeypatch, extra=(
        f"[ck-hang]\ntype = clickhouse\nhost = 127.0.0.1\nport = {silent_listener}\n"
        f"user = x\npassword = x\nhandshake_timeout = 0.2\n"))

    def build():
        client = getattr(db, "ck_hang")     # creation = TCP connect + first hello
        client.execute("SELECT 1")          # first use - never reached

    box = _bounded(build, ceiling=5)
    assert box["outcome"].startswith("raised")
    assert box["elapsed"] < 0.5


def test_mysql_handshake_is_bounded_on_a_silent_listener(tmp_path, monkeypatch, silent_listener):
    db = _manager(tmp_path, monkeypatch, extra=(
        f"[mysql-hang]\ntype = mysql\nhost = 127.0.0.1\nport = {silent_listener}\n"
        f"user = x\npassword = x\nhandshake_timeout = 0.2\n"))

    def build():
        client = getattr(db, "mysql_hang")
        client.query_rows("SELECT 1")

    box = _bounded(build, ceiling=5)
    assert box["outcome"].startswith("raised")
    assert box["elapsed"] < 0.5


# --- a server that answers: enough of each wire protocol to get through the
#     handshake, then a query whose reply is slower than the handshake bound

def _uvarint(n: int) -> bytes:
    """LEB128, the way clickhouse_driver.protocol.write_varint encodes it."""
    out = bytearray()
    while True:
        byte = n & 0x7F
        n >>= 7
        if n:
            out.append(byte | 0x80)
        else:
            out.append(byte)
            return bytes(out)


def _read_uvarint(stream) -> int:
    shift = value = 0
    while True:
        byte = stream.read(1)[0]
        value |= (byte & 0x7F) << shift
        if not byte & 0x80:
            return value
        shift += 7


def _read_str(stream) -> bytes:
    return stream.read(_read_uvarint(stream))


def _handle_clickhouse(conn, reply_delay):
    stream = conn.makefile("rb")
    assert _read_uvarint(stream) == 0      # client Hello
    _read_str(stream)                      # client name
    for _ in range(3):
        _read_uvarint(stream)              # version major, minor, revision
    for _ in range(3):
        _read_str(stream)                  # database, user, password
    # Server Hello: name, version, revision. Revision 0 -> no timezone or
    # display name follows, and no addendum is sent back.
    conn.sendall(b"".join([
        _uvarint(0), _uvarint(len(b"ClickHouse")), b"ClickHouse",
        _uvarint(23), _uvarint(8), _uvarint(0),
    ]))
    assert stream.read(1) == b"\x04"       # Ping: execute() pings a live connection first
    conn.sendall(b"\x04")                  # Pong
    assert stream.read(1) == b"\x01"       # Query
    time.sleep(reply_delay)
    conn.sendall(b"\x05")                  # EndOfStream: zero rows


def _packet(payload: bytes, seq: int) -> bytes:
    return len(payload).to_bytes(3, "little") + bytes([seq & 0xFF]) + payload


# OK packet: header, affected rows 0, insert id 0, SERVER_STATUS_AUTOCOMMIT, 0 warnings.
_OK = b"\x00\x00\x00\x02\x00\x00\x00"


def _handle_mysql(conn, reply_delay):
    caps = (CLIENT.LONG_PASSWORD | CLIENT.LONG_FLAG | CLIENT.PROTOCOL_41
            | CLIENT.TRANSACTIONS | CLIENT.SECURE_CONNECTION | CLIENT.MULTI_RESULTS
            | CLIENT.PLUGIN_AUTH | CLIENT.PLUGIN_AUTH_LENENC_CLIENT_DATA
            | CLIENT.CONNECT_ATTRS)        # no CLIENT.SSL: this server has no TLS
    greeting = b"".join([
        b"\x0a", b"8.0.36-fake\x00", (7).to_bytes(4, "little"),
        b"12345678\x00",                  # auth-plugin-data-part-1 + filler
        (caps & 0xFFFF).to_bytes(2, "little"), b"\x21",          # utf8_general_ci
        (0x0002).to_bytes(2, "little"),                            # autocommit
        (caps >> 16).to_bytes(2, "little"), b"\x15", b"\x00" * 10,
        b"123456789012\x00", b"mysql_native_password\x00",
    ])
    stream = conn.makefile("rb")
    conn.sendall(_packet(greeting, 0))
    while True:
        header = stream.read(4)
        if not header:
            return                        # client closed
        payload = stream.read(int.from_bytes(header[:3], "little"))
        if payload[:1] == b"\x03" and b"SELECT" in payload:
            time.sleep(reply_delay)       # the slow query
        conn.sendall(_packet(_OK, header[3] + 1))   # handshake response, SET NAMES, ... each get OK


def test_clickhouse_keeps_the_long_timeout_after_the_handshake(tmp_path, monkeypatch):
    # The reply takes 1.5 s: past the 0.75 s handshake bound, well inside the
    # 7 s query timeout. A socket left on the handshake bound would cut it off.
    port, failures = _start_server(lambda conn: _handle_clickhouse(conn, reply_delay=1.5))
    db = _manager(tmp_path, monkeypatch, extra=(
        f"[ck-live]\ntype = clickhouse\nhost = 127.0.0.1\nport = {port}\n"
        f"user = x\npassword = x\nhandshake_timeout = 0.75\nsend_receive_timeout = 7\n"))
    client = getattr(db, "ck_live")
    assert client.connection.socket.gettimeout() == 7      # the socket is on the long timeout
    assert client.connection.send_receive_timeout == 7
    assert client.execute("SELECT 1") == []               # a reply slower than the handshake still lands
    assert failures == []


def test_mysql_keeps_the_long_read_timeout_after_the_handshake(tmp_path, monkeypatch):
    port, failures = _start_server(lambda conn: _handle_mysql(conn, reply_delay=1.5))
    db = _manager(tmp_path, monkeypatch, extra=(
        f"[mysql-live]\ntype = mysql\nhost = 127.0.0.1\nport = {port}\n"
        f"user = x\npassword = x\nhandshake_timeout = 0.75\nread_timeout = 7\n"))
    client = getattr(db, "mysql_live")
    assert client._sock.gettimeout() == 7
    assert client._read_timeout == 7
    assert client.query_rows("SELECT 1") == ([], [])
    assert failures == []
