# PandaFan Hysteria fork

Upstream: `apernet/hysteria`, master `503144a` (2026-12-14).
Publishing branch: `rankjie/hysteria`, `master`.

## Credential revocation

File authentication validates and registers each QUIC connection atomically with
respect to snapshot replacement. A successful file reload closes every registered
connection whose user was removed or whose password changed. Equivalent snapshots
keep sessions; malformed snapshots keep the last valid configuration and sessions.
The watcher and explicit reload use this same path.

Registration happens before traffic-logger registration. Thus a concurrent reload
cannot miss a connection that has authenticated but is not visible to `/kick` yet.
Disconnect cleanup unregisters sessions, and revocation callbacks run outside the
session lock. This works without a traffic logger and closes the whole QUIC
connection, including existing TCP streams and UDP sessions.

The existing `/kick` endpoint still closes all tracked connections for requested
IDs. It is useful for operational kicks; file credential invalidation no longer
depends on the endpoint being reachable or on its registration timing. Other
authentication backends retain their existing contracts.

Preserved fork behavior includes reloadable file authentication, upload/download
usage logs, active-session kick tracking, lower per-connection memory usage, and
stable-path CI artifact publishing. Control-plane RPC callers remain asynchronous.

## Server hot-path optimizations

Server traffic accounting, ACL evaluation, obfuscation, and packet I/O remove
cross-core lock contention and per-packet heap allocations while preserving
wire protocol compatibility and memory bounds:

- `extras/trafficlogger`: 64-way sharded stats and stream maps with lock-free
  per-connection atomic counters (`TrafficLoggerCounter`) and lock-free JSON
  encoding on `/traffic?clear=1`.
- `extras/outbounds/acl`: native allocation-free evaluator (`fastProgram`) for
  common rules without cache locking, 32-way sharded LRU cache for GeoIP/GeoSite
  and complex rules, and lazy DNS resolution so IP-independent rules (such as
  `reject(all, udp/443)`) reject without DNS lookups.
- `core/server`: lock-free UDP idle tracking, inline zero-slice fragmentation,
  reusable UDP message parsing, adaptive 16 KiB to 64 KiB pooled TCP copy
  buffers, zero-alloc `WriteMsgUDPAddrPort` / Darwin `ReadBatch` wrapper, and
  allocation-free atomic `StreamStats`.
- `core/internal/congestion/bbr`, `protocol`, `frag`: value-return BBR sampler
  and ring-buffer paths, lock-free `math/rand/v2` padding, pooled TCP request/
  response buffers, and reusable defragger slices.
- `extras/obfs`, `extras/outbounds`: lock-free Salamander with SIMD `XORBytes`
  and `UDPAddrPort` I/O, plus zero-alloc `stringUDPConn` direct UDP forwarding
  and IP-literal resolver fast paths.
- `github.com/rankjie/quic-go` (branch `v0.65.0-mod-rename-pandafan`, replacing
  `github.com/apernet/quic-go`): skips `ChangeRemoteAddr` work when the peer
  address and local `packetInfo` are unchanged under `DisablePathManager: true`,
  preserves spare OOB capacity across port hops, removes per-packet ECN/GSO OOB
  slice allocations, reuses `ackedPacketsInfo`/`lostPacketsInfo` slices, caches
  `StreamFrame.PutBackFunc`, adds an in-order `frameSorter` fast path, and
  stores 1-2 frames inline inside pooled `ackhandler.packet` structs.
  Its HTTP/3 server also keeps the connection when a client ends its control
  stream after SETTINGS. PandaCore before 1.9.6 does this right after
  authentication; upstream closes such sessions with
  `H3_CLOSED_CRITICAL_STREAM` (0x104).

## BBR startup

The server and Go client share the BBR sender. During startup, a sequence of
small responses can leave the connection well below capacity. If the sender
had room in the congestion window and ACK processing detects no loss, BBR uses
the remaining bytes in flight to detect application-limited traffic. This
keeps a later bulk transfer on the same connection eligible for rapid growth.
The bandwidth sampler also accounts for quic-go including the current packet
in the send callback's byte count.

## Build identification

`hysteria version` and `hysteria -v` print `PandaFan modified 2026-12-14`.
This source marker is independent of release ldflags. The date identifies the
fork source update; full version output also includes CI build date and commit.
The master build checks both commands before publishing artifacts.

## Validation

Regression tests reproduce the authentication-to-registration window using a real
QUIC connection. Real TCP tunnels verify that changed users disconnect while
unchanged users retain their connections, replacement credentials connect, old
credentials fail, and deletion disconnects all users. Session tests cover failed
reloads, equivalent reloads, concurrent registration, repeated cleanup, and old
cleanup after a new credential generation has registered.

These tests and CI builds do not establish which binary is running on production.
