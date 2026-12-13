# n2k Context

This is the short entry point for maintainers and coding agents. The README
explains the public product; [docs/architecture.md](docs/architecture.md)
explains the runtime design.

## Domain language

- **Frame**: one classical CAN 2.0 frame, with a 29-bit identifier and at most
  eight data bytes.
- **PGN**: an NMEA 2000 message type identified by its Parameter Group Number.
- **Message**: a typed `pgn.Message`; a message may occupy one frame, a fast
  packet, or an ISO transport transfer.
- **Physical JSON**: default JSON for generated PGN structs and repeating
  entries supplements raw fields with a derived `physical` object wherever
  physical-value accessors exist. Accessors determine schema units and validity;
  unavailable measurements are null. JSON input and wire encoding use raw fields.
- **Nested repeating set**: each outer record owns its inner slice and count.
  Encoding derives that count from the record’s own slice.
- **Decimal address**: DSC digit-pair fields use strings to retain leading
  zeros. A final padding zero is omitted for MMSIs; geographical addresses
  retain all ten digits, according to the schema's format selector.
- **Source / destination**: dynamic 8-bit bus addresses. Addresses 0–251 are
  claimable; 252–253 are reserved, 254 means unable to claim, and 255 is
  broadcast/global.
- **NAME**: stable 64-bit ISO 11783 device identity used for address claiming.
- **Commanded Address**: PGN 65240, a nine-byte broadcast ISO transport
  transfer that assigns a claimable address to the node with an exact NAME.
- **Pipeline**: frame metadata, passive ISO transport and fast-packet assembly,
  decode, filtering, and delivery. A live Client supplies active ISO transport
  completions through the same decode seam.
- **Observation**: an owned record at the frame, assembled-message, or decode-
  error layer carrying source/network identity, capture and receipt time, and
  receive/transmit direction.
- **System router**: protocol-only decode path for claiming, requests, group
  functions, correlation, and the device registry. Received device information
  is attached to its NAME before the next address claim. Transmit echoes are
  visible to subscribers and bypass protocol handling.
- **Protocol transmission**: the required and advisory priority lanes for
  automatic bus-citizenship traffic. Application writes cannot consume them.
- **Connection epoch**: identifies one physical connection. An Actisense
  capture can observe its handshake. A writable node can use that connection
  after mode verification and address claiming.
- **Claim epoch**: one local address-identity lifetime within a connection.
  Disconnect or address change cancels work registered to the old lifetime.
- **Write snapshot**: owned encoded payload and header captured before Write
  returns. Queued work never reads the caller's mutable message again.
- **Wire transmitter**: sole physical writer; selects required protocol records
  between application frames, independently of ISO transfer waits.
- **Bus**: the extension seam for physical or virtual read/write transports.
- **Adapter**: preserves the transport's record type in an owned Observation.
  An extended SocketCAN data record carries one frame. A gateway-assembled
  PGN carries one message.
- **BST datagram**: one owned Actisense binary record after BDTP framing and checksum validation.
- **Gateway session**: an Actisense-owned NMEA 2000 identity with a sole-reader
  BEM session, operating-mode readiness, serialized writes, and no virtual
  address claim.
- **Gateway identity epoch**: one verified gateway return-address lifetime.
  Remote Echo challenges establish the live address; stored CAN configuration
  never establishes it. Connection, mode, or verified address changes cancel
  pending remote operations.
- **BEM origin**: the local gateway or a remote Actisense source reached through
  addressed PGN 126720, retained in every typed response and correlation key.

## Non-negotiable invariants

1. Protocol handling runs before user delivery and cannot be stalled by an
   unread subscriber.
2. Every queue and reassembly table is bounded. Overflow is explicit; it is
   never silent backpressure or unbounded memory growth.
3. Each active transport receive session is unambiguous by source and
   destination because TP.DT packets do not carry the transported PGN.
4. Unmodified decoded PGNs re-encode to their original bytes. A field mutation
   invalidates that replay path and encodes the current fields.
5. Runtime bus failure reaches readers, writers, `Client.Err`, and
   `Client.Status`; a client never remains half-alive after `Bus.Run` exits.
6. Caller-owned frames, payloads, and registry snapshots are copied at
   ownership boundaries. Each typed subscriber and request reply owns a deep
   message clone; outgoing messages become snapshots at admission.
7. Generated PGN files and metadata change only through `just pgn-sync`.
8. Commanded Address changes state only after an exact nine-byte BAM transfer,
   an exact 64-bit NAME match, and a requested address in 0–251; the node then
   immediately reclaims that address before application writes resume.
9. Required protocol traffic has bounded priority admission; rejection,
   encoding failure, or transport failure is terminal and observable.
10. A reconnect creates a new connection epoch, clears stale topology,
    reclaims the address, waits through contention, then restarts enumeration
    and scheduled transmissions.
11. Schema-declared conditions, character encodings, signed widths, offsets,
    ranges, and sentinels are codec semantics, not documentation-only metadata.
    Signed quantities with a nonzero offset use unsigned wire ticks; only
    signed fields without an offset use two's-complement wire values.
12. An Actisense connection is not ready until its operating mode is
    acknowledged; a raw-CAN request never silently falls back to a
    gateway-owned message session.
13. Gateway-owned Actisense messages are never a `Client` Bus. Only a format
    that carries the complete CAN identifier may claim source-authoritative
    node semantics.
14. Actisense sends never mutate PGN lists implicitly. Persistent and rebooting
    BEM operations require a direct caller action; transactional volatile list
    changes are restored when the same connection epoch permits it.
15. Local BEM correlation includes response group, verb, and origin. Remote
    correlation also binds both addresses and connection/claim or gateway identity epochs; every
    pending table and response train is bounded.
16. Pending operations and partial assemblies cannot cross connection or claim
    epochs. Not-ready application writes fail immediately; no automatic retry
    follows an uncertain physical transmission.
    Client lifecycle rejection is local to that Client. Standalone multi-source
    readers and replay preserve independent/historical epochs; fast-packet keys
    include adapter and network IDs, both epochs, source, destination, PGN,
    direction and sequence. Passive ISO transport also keys by both IDs and
    epochs. Both assemblers check elapsed capture time during fast replay.
    Passive TCP sources stamp a new epoch on each successful reconnect.
17. Cancellation interrupts physical I/O, not merely its caller's wait. Close
    joins owned workers. Custom buses must interrupt I/O on Close; scheduled
    providers must honor their context and must not call blocking Close/stop
    from their own worker.

## Where to make changes

- Public lifecycle (`NewClient` or `NewUnstartedClient` + `Start`) and writes: `client.go`, `network_session.go`,
  `message_snapshot.go`, `status.go`, `writeresult.go`
- Read pipeline and fan-out: `pipeline.go`, `scanner.go`, `filter.go`,
  `observation.go`, `raw/`. The bounded hub in `hub.go` serves typed messages,
  observations and Actisense diagnostics.
- Protocol transmission policy: `protocoltx.go`, `transmission.go`, protocol writers
- Connection epochs: `network_session.go`, `client.go`, `pipeline.go`,
  `request.go`, `broadcast.go`, `internal/gateway/tcpbus.go`, `registry.go`
- Hardware/network seams: `bus.go`, `source*.go`, `internal/canbus/`,
  `internal/gateway/`
- Interruptible serial descriptor ownership: `internal/serialio/` (shared by
  USB-CAN and Actisense); Linux CAN descriptor setup: `internal/canbus/`
- Actisense public sessions, remote devices, serial configuration, and ASCII
  formats: `actisense_*.go`, `ebl_writer.go`
- Gateway remote address verification: `actisense_gateway_remote.go`; shared
  local-node/gateway remote correlation: `actisense_remote.go`. A single probe
  precedes registration; no probe or command changes PGN lists implicitly.
- Actisense BDTP/BST/BEM command Module: `internal/actisense/`; TCP, serial,
  custom-stream, and ASCII Adapters: `internal/gateway/`
- Actisense EBL capture parsing/writing: `internal/ebl/`, `source_ebl.go`,
  `ebl_writer.go`
- Fast-packet assembly: `internal/adapter/`
- ISO transport protocol: `internal/transport/`; passive capture assembly:
  `internal/transport/passive.go`, integrated before filters in `pipeline.go`
- Wire codec, variant selection and generated messages: `pgn/`. Shared
  schema rules for the generator and runtime: `internal/pgnschema/`
- Address claiming and Commanded Address: `internal/claiming/`, `client.go`
- Device discovery: `registry.go` and synchronous system decode in `system.go`

## Required verification

Run `go test ./...`, `just pgn-sync-check`, `just format-check`, `just lint`,
`just secure`, and `just release-check` (with current tags) before handoff.
Run `just test-race` for concurrency changes and `just
fuzz-smoke` for parser, codec, or framing changes. `just conformance-local`
produces the reproducible protocol evidence described in
[docs/conformance.md](docs/conformance.md); it is not a substitute for the
licensed NMEA certification run.
Use `just reliability-soak 1h 70m` for sustained software lifecycle/resource
qualification and `just fuzz-long` for longer parser campaigns. A skipped lab
test or generated type is never evidence of hardware verification.
