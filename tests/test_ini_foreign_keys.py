"""Writer/reader independence: db.ini is shared with other tools (db-tunnel).

Receipt (2026-12-02): db-tunnel started requiring `persistent_port` in every
sql-buddy section of ~/.config/sql-buddy/db.ini. sql-buddy handed the whole
section to the driver, so every connection died with
`Connection() got an unexpected keyword argument 'persistent_port'`.

Contract pinned here: sql-buddy passes a section key to the driver ONLY when
that driver accepts it. Keys belonging to other tools are dropped (logged by
name). The accepted-key set is read from the drivers' own signatures, so a
driver upgrade needs no sql-buddy change and no foreign key can break it.
"""

import inspect
import logging

import pytest
from clickhouse_driver.connection import Connection

from connections.manager import DBManager


class _Offline:
    """What _create_* touches after construction — the driver handshake and
    its timeouts — without a network."""

    class _Socket:
        def settimeout(self, timeout):
            self.timeout = timeout

    class _Connection:
        def __init__(self):
            self.socket = _Offline._Socket()
            self.send_receive_timeout = None

        def connect(self):
            self.socket.settimeout(self.send_receive_timeout)

    def __init__(self):
        self.connection = _Offline._Connection()
        self.connections = []      # alt_hosts; none in these sections
        self._read_timeout = None
        self._sock = _Offline._Socket()

    def get_connection(self):
        return self.connection


def _bind(real_callable, *prefix):
    """Stand-in for the driver constructor: strict as the real one, no network.

    `inspect.Signature.bind` raises the same TypeError on an unknown keyword
    that the real constructor would, without opening a socket.
    """
    sig = inspect.signature(real_callable)

    def strict(*args, **kw):
        sig.bind(*prefix, *args, **kw)
        return _Offline()

    return staticmethod(strict)


@pytest.fixture
def manager(tmp_path, monkeypatch):
    ini = tmp_path / "db.ini"
    ini.write_text(
        "[ck]\n"
        "type = clickhouse\n"
        "host = db.example\n"
        "local_port = 10021\n"
        "persistent_port = 20021\n"
        "some_future_tool_key = whatever\n"
        "connect_timeout = 3\n"
        "\n"
        "[mysql]\n"
        "type = mysql\n"
        "host = db.example\n"
        "persistent_port = 20095\n"
        "some_future_tool_key = whatever\n"
        "typo_key = S3CRET-value-must-not-leak\n"
        "password = S3CRET-value-must-not-leak\n"
        "read_timeout = 30\n"
    )
    import connections.manager as m
    monkeypatch.setattr(m, "_get_tunnel_manager",
                        lambda: type("T", (), {"block_for": staticmethod(lambda s: None),
                                               "local_port_for": staticmethod(lambda s: None),
                                               "generation": staticmethod(lambda b: 0)})())
    return DBManager(str(ini))


def test_clickhouse_ignores_foreign_keys(manager, monkeypatch, caplog):
    monkeypatch.setattr("connections.manager.Client", _bind(Connection))
    with caplog.at_level(logging.INFO, logger="connections.manager"):
        manager._create_clickhouse_client("ck")  # raises TypeError before the fix
    dropped = [r for r in caplog.records if "persistent_port" in r.getMessage()]
    assert dropped, "dropped keys must be logged by name"
    assert "some_future_tool_key" in dropped[0].getMessage()


def test_clickhouse_keeps_driver_keys(manager, monkeypatch):
    seen = {}

    def record(**kw):
        seen.update(kw)
        return _Offline()

    monkeypatch.setattr("connections.manager.Client", record)
    manager._create_clickhouse_client("ck")
    assert seen["connect_timeout"] == 3
    assert seen["port"] == 9000  # the documented default port
    assert "local_port" not in seen and "type" not in seen


def test_mysql_ignores_foreign_keys(manager, monkeypatch):
    import pymysql
    monkeypatch.setattr("connections.manager.pymysql",
                        type("P", (), {"connect": _bind(pymysql.connect)}))
    manager._create_mysql_client("mysql")  # raises TypeError before the fix


def test_dropped_log_never_carries_values(manager, monkeypatch, caplog):
    """The log names dropped keys; values may be passwords, so never values."""
    import pymysql
    monkeypatch.setattr("connections.manager.pymysql",
                        type("P", (), {"connect": _bind(pymysql.connect)}))
    with caplog.at_level(logging.INFO, logger="connections.manager"):
        manager._create_mysql_client("mysql")
    assert "typo_key" in caplog.text          # the dropped key is named
    assert "S3CRET" not in caplog.text        # its value is not


@pytest.mark.parametrize("factory", ["_create_clickhouse_client", "_create_mysql_client"])
def test_real_db_ini_sections_build(manager, monkeypatch, factory):
    """Regression guard on the shipped artifact shape (no network)."""
    import pymysql
    monkeypatch.setattr("connections.manager.Client", _bind(Connection))
    monkeypatch.setattr("connections.manager.pymysql",
                        type("P", (), {"connect": _bind(pymysql.connect)}))
    getattr(manager, factory)("ck" if "clickhouse" in factory else "mysql")
