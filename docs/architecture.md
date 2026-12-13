# Architecture

`n2k` is split into deep modules with narrow seams. The public package owns
lifecycle and policy; internal packages own wire protocols.

```text
CAN / USB / TCP / UDP / serial / capture
              |
              v
       Bus or read-only source
              |
              v
      owned Observation Adapter
              |
      +-------+------------------+----------------+
      |                          |                |
      v                          v                v
system protocol path       user read pipeline   raw observation stream
claim / ISO request        metadata filter      frame / message / error
ISO transport              fast-packet assembly adapter / network / time
group functions            typed PGN decode     direction / owned bytes
registry / correlator      field filter
      |                          |                |
      +-----------+--------------+----------------+
                  v
          bounded subscriptions
```

## Runtime ownership

One `Client` owns one writable `Bus`, one address claimer, one ISO transport
manager, one system router, an application job worker, a protocol job worker,
and one physical wire writer. Separate bounded application, required, and
advisory queues preserve admission and priority. It also owns fixed discovery
and rejoin workers, up to 64 scheduled providers, and live typed and observation
subscriptions. `Receive`, `Scanner`, and `Observations` subscriptions are
independent.
The shared hub in `hub.go` closes only the slow subscriber. Typed readers get
`ErrReceiveOverflow`. Observation and diagnostic readers get
`ErrObservationOverflow`. When there are no subscribers, a bounded ring
retains the newest entries. The next subscriber receives them in order and
gets the corresponding overflow error if the ring overwrote older entries.
Each subscriber receives its own deep message clone, including pointer fields,
repeating fields, diagnostics, and retained wire bookkeeping. Registry ingress
and snapshots use the same generated clone implementation. The system decoder
attaches completed product and configuration messages before the receive loop
can process another address claim. Transmitted gateway echoes remain visible
in the read pipeline and bypass protocol ingress.

`NewUnstartedClient` prepares the runtime and idle workers without starting bus
I/O. `Client.Scanner` registers synchronously, allowing consumption during
`Start`'s transport readiness and address claim waits. `NewClient` composes
construction and `Start` for compatibility. One startup mutex serializes attempts
and lets `Close` join startup after canceling and closing physical I/O. Startup
failures use the same terminal-error and shutdown paths as runtime failures.
Replay clients are immediately ready and need no bus startup. `Replay` owns
a frame and timestamp per input and constructs observations on demand. Client
scanners reuse the validated CEL program. The system router always runs
without a user filter.

Standalone `Receive` and `NewScanner` own their read sources and one pipeline.
`internal/transport/passive.go` reconstructs ISO BAM and addressed transfers
before metadata filtering. Its 512-session table is keyed by adapter, network,
connection and claim epochs, source, and destination. It
requires an announcement and ordered DT frames, owns at most 1785 payload bytes
per session, and expires incomplete sessions after 1250 ms inactivity or an
absolute 30 seconds. Capture timestamps also expire inactive sessions during
accelerated replay. It never transmits and does not require peer CTS frames.
The active Client keeps its existing transport manager and injects completed
messages through the same decoder without duplicate passive assembly.

`Scanner.Close` cancels and joins the source worker, including descriptor
cleanup. Iterator exit does the same. Live-client scanners instead unsubscribe
from the Client's independently owned hub. `WithBus` is accepted only by
`NewClient`; standalone reader constructors return an actionable option error.

The observation Module is the ownership Seam between transport Adapters and
consumers. Its Interface preserves `AdapterID`, `NetworkID`, source time, host
receipt time, relative gateway time, and direction. Payloads and frames are
copied before publication, keeping failure Locality at the subscriber that
falls behind (`ErrObservationOverflow`). This Depth supports faithful capture,
multi-network diagnostics, and bridging without coupling the codec to a
specific transport Implementation.

Actisense transports first cross a bounded BDTP/BST Module. BST-95 becomes a
source-authoritative Frame; BST-93 and Type-A ASCII remain gateway-owned
assembled Messages; BST-D0 becomes an assembled Message directly. BEM records
stay in a control path and surface as typed diagnostics as well as gateway or
transport-error Observations. The session is the sole reader and serialized
writer for one connection epoch, so response correlation, mode readiness,
reset handling, wire tracing, and disconnect cancellation share that
connection's lifetime. Transmit traces record the bytes accepted by each
physical write, including a partial write that returns an error.

The public `ActisenseTCP` and `ActisenseSerial` Adapters apply role policy at
the existing source/Bus seam. Their `source.run` Interface passively receives
gateway-owned messages; their `busBacked.newBus` Interface, reached by
`NewClient`, requires source-authoritative raw CAN. Explicit gateway-owned
formats have no Bus implementation and are rejected by `NewClient`.

`ActisenseGatewaySession` is the separate Interface for BST-93/94 transmission.
It exposes observations, diagnostics, status, raw/typed PGN sends, and the full
typed local BEM command Module without pretending that the caller controls the
gateway's CAN source. The same command Module sits behind
`ActisenseRemoteDevice`; only its addressed PGN-126720 envelope Adapter and
correlation origin differ.

The system path receives frames first. It handles protocol traffic regardless
of a user's CEL filter or whether the application is currently reading. This
ordering prevents user code from breaking address defense, request correlation,
transport reassembly, or device discovery.

Commanded Address (PGN 65240) crosses a narrow transport-to-claiming seam. The
transport manager must first complete a broadcast ISO transport transfer. The
client retains the transfer metadata and exact payload long enough to require
nine bytes, compare the complete 64-bit NAME, and reject addressed or
fast-packet lookalikes. The claiming module owns the actual state transition,
contention-history reset, notification, and immediate Address Claim response.
Application writes wait through a fresh contention window after the move.

## Write selection

`Client.Write` validates the PGN, priority and destination and copies the
encoded payload before queueing. Workers use these scalar header values and
owned bytes directly. Admission captures both connection and claim epochs.
`WriteContext` also binds the job to caller cancellation. The payload and PGN
determine the wire format.

| Payload and PGN | Wire mechanism |
|---|---|
| Non-fast, at most 8 bytes | One CAN frame |
| Fast PGN, at most 223 bytes | NMEA 2000 fast packet |
| Larger broadcast, at most 1785 bytes | ISO TP BAM |
| Larger addressed, at most 1785 bytes | ISO TP RTS/CTS |

Message-oriented custom gateways may implement `MessageWriter` only when their
Bus contract can still honor the Client's source identity. Buses that open
asynchronously may implement `ReadyBus`; the client will not begin address
claiming until `Ready` closes. Actisense BST-93/94 is deliberately outside that
seam because its wire source is owned by the gateway. Actisense BST-95 and CAN
ASCII mode 6 are true `Bus` Adapters.

Automatic protocol writes enter a dedicated protocol-transmission Module.
Required traffic (heartbeat, claims, ISO and group-function responses) has a
bounded high-priority lane; enumeration and information probes have a bounded
advisory lane with admission retry. Application writes cannot starve either
lane while waiting for ISO pacing, CTS, or acknowledgement. The sole physical
writer selects protocol records between application frames; a framed gateway
record itself is indivisible. Every physical write has a deadline (default one
second, configurable with `WithWriteTimeout`). Queue saturation, encoding,
transport failure, retry policy, and metrics now share one implementation and
test seam.

`WriteError.CompletedRecords` counts accepted physical records (frames, or whole
messages for a custom MessageWriter) and retains transmission uncertainty;
neither success nor a count asserts that a remote application accepted the data.
`WaitContext` cancels only waiting. Use `WriteContext` to cancel the operation.
An interrupted physical record can leave a partial transfer, so the client does
not resend it. An RTS/CTS result waits for every admitted physical write to
return, including work a peer's CTS started on the receive goroutine. ISO
sessions additionally have an absolute 30-second deadline.

Unix serial transports share `internal/serialio`, which combines library line
configuration with an owned pollable writer. Linux CAN sockets are opened in
nonblocking mode and owned by Go's poller. The SocketCAN Adapter translates
between a bare 29-bit identifier and Linux's native-endian extended data-frame
record. It filters standard frames, remote requests, and error reports.
Custom legacy buses must make Close interrupt blocked I/O; context-aware buses can expose `ContextBus` and
`ContextMessageWriter` without closing an unrelated connection epoch.

## Connection epochs

Reconnect-capable buses implement `ConnectionLifecycleBus`. A connection is
not published to writers until Client installs a new readiness gate. After a
drop, stale registry topology is cleared. On the next epoch the client sends a
fresh Address Claim, waits through contention, then reopens writes, enumerates
the bus, and restarts the heartbeat. The network-session lifecycle Module
therefore owns both TCP connectivity and NMEA network citizenship instead of
leaving distributed reconnect checks at call sites.

`network_session.go` owns operation invalidation and bounded background work;
the Client serializes identity transitions with system-message delivery. Each
address change advances the claim epoch. Disconnect/claim changes immediately
cancel pending requests and queued/in-progress writes, clear partial fast
packets and ISO sessions, and reject queued system messages from older epochs.
Requests are capped at 64 and match the concrete PGN variant, source,
destination, and both epochs before buffering a reply. Their deadlines
include time queued behind other writes. Periodic providers and their writes
share the same epoch. A disconnect or address change cancels the provider
and pauses the schedule until the next successful claim.
Application admission fails with `ErrNotReady` until the current gate opens.
Historical user observations retain their epochs for diagnostics.

The stale-epoch gate belongs to a live Client, not to every read pipeline.
Standalone scanners and replay may combine independent networks or historical
connection epochs in any order. Their bounded fast-packet table includes the
adapter, network, both epochs, source, destination, direction, PGN and sequence
in each key. Frame zero allocates one exact-size payload. A bit mask tracks
the missing continuations, which may arrive in any order. Each fragment must
cover its declared share, with padding allowed only on the last frame.
Two seconds of inactivity on the capture or host clock expires an assembly.

An Actisense capture assigns its connection number at physical open, including
records that arrive during the handshake. The raw Client receives frames
after the gateway acknowledges the requested operating mode. Raw mode fails
closed when BEM is rejected or stripped. Volatile mode changes are best-effort restored on clean close. PGN
list changes are explicit serialized transactions with one activation and a
same-epoch restore. Originals are retained before the first mutation. A failed
transaction uses a separate command-timeout context for rollback and joins
rollback failures into its error. `Close` cancels any active transaction, waits
for its rollback, then retries restoration with another bounded cleanup context;
restoration errors reach the caller. No restore crosses a connection epoch; sends never change the list. EEPROM/flash commits and
reinitialization exist only as explicit caller methods. The role-aware public
constructors do not fall back from raw CAN to a gateway-owned message session.

## Failure model

Bus termination, address-claim failure, and receive overflow are data, not log
side effects. They propagate through iterators/scanners and write results.
`Client.Status` supplies a polling seam for health checks and metrics. Raw
Actisense Clients and gateway sessions add cumulative transport byte/call,
BDTP failure, per-BST, BEM correlation/error/timeout, latency, reconnect, and
gateway-reset metrics. `slog` supplies structured diagnostics. `Close` cancels
owned work, closes the bus to release blocked I/O, stops scheduled protocol
work, fails queued writes, and waits for owned goroutines.

## Codec fidelity

Decode stores both the original payload and a canonical encoding of decoded
fields. Encode compares current fields with the canonical bytes. If unchanged,
it returns a copy of the original payload, retaining reserved bits and trailing
bytes. If changed, it encodes the current fields. See
[ADR 0002](adr/0002-wire-fidelity.md).

The schema-semantic codec Module also owns field conditions, character
encodings, signed and offset wire representations, physical ranges, declared
sentinel values, and malformed versus truncated errors. Unknown condition
expressions fail during plan compilation instead of silently shifting subsequent fields. Centralizing these
rules across all generated PGNs is the primary codec Leverage point.
The same metadata selectors drive typed dispatch for direct decoding, capture,
and live traffic. Dispatch constructs a message after its selectors match.
Bit counts on binary fields retain their sub-byte widths, and STRING_LAU
decoding reads the encoding control before interpreting the data. The runtime
and code generator share the three GNSS 64-bit unavailable values omitted by
the pinned field definitions. Dynamic lengths include any header bytes named
by `DynamicFieldLengthOverhead`. Derived counts and lengths must represent
ordinary values and explicit selectors must match the chosen variant.

Schema scalars live in static shared storage. Callers must treat descriptors
and nested pointers as read-only. Codec plans cache field dependencies so
records without references need no per-record maps.

Decode uses a fresh value and commits only on success; malformed input cannot
leave partially updated fields or stale variable-length content. Raw
canonicalization preserves unchanged invalid measurements without describing
them as valid physical values. Accessors use float64 scale/offset metadata and
report unavailable for sentinel or out-of-range ticks.
For signed physical quantities with an additive offset, the wire count is
unsigned excess-K, retained in the schema-selected `*int64` field. Sign
extension and the signed null sentinel apply only without an offset. Typed
setters and runtime validation use the same wire range before scaling.

## Conformance lab

[`conformance/requirements.json`](../conformance/requirements.json) is the
machine-readable local evidence index. `just conformance-local` runs the
claiming, heartbeat, ISO request, group-function, fast-packet, BAM, RTS/CTS,
hostile-input, saturation, reconnect, timing, codec, and observation Seams.
Licensed review, hardware-in-the-loop evidence, and formal NMEA certification
remain external release activities described in
[`docs/conformance.md`](conformance.md).

Actisense additionally uses the SDK-pinned independent corpus in
[`conformance/actisense-golden.json`](../conformance/actisense-golden.json).
`just actisense-hardware <config>` runs the opt-in NGT/NGX matrix; a skipped
hardware test is never represented as a pass.

## Generated boundary

Category files under `pgn/`, `pgn/dispatch.go`, metadata, and the manifest are
generated from the checked-in v10.0.0 schema snapshot (schema format 2.9.0).
Change generator inputs or the generator, then run `just pgn-sync`; never
repair generated output by hand.
A repeating set belongs to the message or to one record of its parent set.
The generator puts each slice on its owner. The codec resolves counts, lengths,
and field indexes in that same scope. For a truncated nested table it retains
the declared count and every fully received value. Encoding an edited message
derives each count from the corresponding slice.

Generation verifies the snapshot's pinned checksum and needs no network.
All lookup families produce enums, with type-prefixed constants. Manifest
provenance, `DecodeComplete`, `EncodeComplete`, `CodecLimitations`, and
`HardwareVerified` keep generated coverage separate from verified support.
Runtime `MessageInfo.DecodeIssues` identifies unresolved conditional widths.
See [ADR 0005](adr/0005-reliability-boundaries.md) for the v1 contract changes.
