# Captured MySQL query-phase packets

Wire payloads (command byte + body, framing header stripped)
captured from real clients through a logging TCP tap — seed
material for `FuzzDecodeQuery` (`../queryPacket_test.go`), whose
`go test` seed execution runs every file here. The same bytes are
installed under `../fuzz/FuzzDecodeQuery/` in Go's corpus encoding
so `-fuzz` exploration starts from real client packets.

## How these were captured

Docker topology on one bridge network: `mysql:8.0` (throwaway
root password; user `keploy`/`tapw0rd` with `mysql_native_password`
on a throwaway `testdb`), a Python tap forwarding
`tap:3306 → mysqld:3306` and logging both directions, and two
clients against the tap:

- **mysql CLI** (`cli-*.bin`): `SELECT 1`, CREATE/INSERT,
  `PREPARE s FROM 'SELECT ?'`, `SET @a=7`, `EXECUTE s USING @a`,
  `DEALLOCATE PREPARE s`, SELECT. Sent with `--ssl-mode=DISABLED`
  so the capture stays in plain protocol. The CLI also emits a
  `select @@version_comment` probe (`cli-query-1`) — a real client
  packet, kept.
- **Go driver** (`godriver-*.bin`): a `database/sql` program
  (go-sql-driver/mysql, one open connection) doing CREATE/DELETE,
  `Prepare("INSERT INTO t VALUES (?, ?)")` + two Execs, a prepared
  `SELECT ... WHERE id = ?`, `SELECT ? + ?` prepared, and a plain
  `SELECT 1` — i.e. real `COM_STMT_PREPARE`/`COM_STMT_EXECUTE`
  binary-protocol packets the CLI cannot produce.

## What is excluded, and why

Handshake and auth packets (the first client packet of each
connection) are **not** in this corpus: seeds carry only
command-phase packets (`COM_QUERY`, `COM_STMT_PREPARE`,
`COM_STMT_EXECUTE`), which contain no credential material — the
auth scramble from the throwaway account never leaves the tap
logs, and the tap logs themselves are not committed. COM_QUIT /
COM_STMT_CLOSE are likewise omitted (no decode surface).
