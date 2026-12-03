# Message Protocol

LinkSocks uses a custom binary message protocol over WebSocket. This page details the message transmission mechanisms and protocol specifications.

### Protocol Version

Current Go protocol versions: `0x05` (major 0, minor 5) for the legacy generation, and `0x22` (major 2, minor 2) for the end-to-end encrypted generation. The `linksocks.js` relay remains on its legacy frame version `0x01` and does not implement generation-2 sealed channels.
The high four bits encode the major version; the low four bits encode the minor version.
Messages of an unsupported major version are rejected, while minor mismatches are allowed with a warning.
The connection does not negotiate a shared version: each side declares the generation it speaks and never downgrades silently.

Feature minimums are distinct from the current protocol version:

- Direct signaling: `0x01`; legacy direct peers that omit a capability version are still accepted.
- Channel migration: `0x02`, checked against the direct peer's advertised version.
- Web proxy: `0x03`, checked against the Worker response; registration must also succeed.
- WebSocket proxying over the web tunnel: `0x04`, required for `websocket_frame` and for WebSocket upgrade requests.
- Sealed channels: generation 2 (`0x20` or newer), required for `channel_open` and `sealed`.
- Sealed direct signaling: generation 2 minor 1 (`0x21`), required for `direct_sealed`.

Adding a message type requires a minor version bump. Before bumping the major version for an existing message format change that breaks old parsers, ask the project owner for approval.

### Generation 2: End-to-End Encrypted Channels

Generation 2 keeps the relay out of the data path. A connector opens a channel
with `channel_open` (which carries no destination), the relay binds it to a
provider, and the two peers run a Noise `XX` handshake inside `sealed` frames.
From then on the destination address, payloads, peer-issued errors and
connection decisions travel encrypted; the relay forwards `sealed` frames by
channel ID without parsing them.

What stays visible to the relay: which two connections are paired, each
channel ID, frame sizes and timing. Relay-generated messages (welcome log,
partners count, relay-side errors, web tunnel messages) are plaintext because
the relay is the sender.

Additional rules of the generation-2 protocol:

- Clients declare the generation in the connection query string (`version=0x22`); the relay stamps its own replies with the generation of the connection.
- A connection must not change generation mid-stream; the relay closes the connection if it does.
- Direct mode works on generation 2: peers first announce their session id and X25519 key in a key-only `direct_capabilities` frame, then exchange candidates, rendezvous and probing status inside `direct_sealed` envelopes encrypted with the ECDH-derived key. The relay routes those envelopes by role without seeing peer addresses. Once the peers agree on a path, the channel's data runs over QUIC authenticated by the same key, so the relay never carries it. That authentication is bound to the live QUIC/TLS connection (an RFC 5705 exporter mixed into the handshake MAC), so a mediator that terminates one QUIC connection per peer cannot relay the proof and read the payload. Each peer also reports which other peer a direct channel belongs to (`channel_bind`): a later resume is then routed to the machine that holds the dialed connection instead of a fresh pick, which matters when one token has several providers online. If a generation-2 direct path breaks, the entry side re-establishes that same channel through a fresh sealed session on the relay: a new `channel_open` plus `XX` handshake, then a sealed `connect` with the resume flag so the peer keeps the connection it already dialed, then the data that the dead transport had not acknowledged. Both sides sequence their payloads from the start and drop what they already consumed, so the byte stream survives the move exactly once. Datagram channels are excluded: they are reordered and lossy by design, so they are never held to a contiguous sequence. A sealed channel never falls back to the plaintext relay writer and a `direct-only` client never resumes through the relay at all: if its direct transport dies, the connection fails instead of quietly leaving the direct path.
- A connector token can be a shared secret between the provider and the connector instead of a literal relay-side token. The provider then registers only a derived handle (`HKDF` of the secret under the label `relay-token-id`), the connector authenticates with the same handle, and the relay never learns the secret; the token it stores and displays is one-way. Every sealed channel on such a pairing starts with a mutual `channel_auth` proof exchanged inside the ciphertext: each side proves knowledge of the key derived from the secret (`channel-auth-psk`) over the final Noise handshake hash, so a relay that terminates the transport on both sides cannot produce a verifying proof. The connector refuses to send the destination (`connect`) until the provider's proof verifies, and the responder verifies the connector's proof against the key it registered for that handle; a failed proof closes the channel. The direct-mode key material is salted with the same secret, so a relay that mediates the X25519 exchange cannot derive the probe or QUIC keys either. The relay still sees the handle (it routes the session by it) and can refuse or delay traffic, but it cannot impersonate either peer or read the channel. Both ends must derive handles; against a relay or provider that holds the literal token, the connector reports the mismatch and `--legacy-token` restores the plain credential semantics.
- Web publishing keeps using the legacy generation because the relay terminates HTTP, and encrypted channels do not survive relay-side channel migration.
- Destination access rules are enforced at the connector's local proxy entry and at the provider's outbound dial side after decryption. The relay does not enforce destination rules on connector traffic. Endpoint rules apply independently of the transport path.
- Both peers must support generation 2; a generation-2 peer never pairs with a legacy peer for channel traffic, and `--protocol-version v1` keeps a client on the legacy generation for old relays.

## Message Types

### Authentication Messages

**AuthMessage**: Initial authentication from client to server
```
Version(1) + Type(1) + TokenLen(1) + Token(N) + Reverse(1) + Instance(16) + [Capabilities(4) if supported]
```

**AuthResponseMessage**: Server response to authentication
```
Version(1) + Type(1) + Success(1) + [ErrorLen(1) + Error(N) if !Success] + [TokenLen(1) + Token(N) if token or capabilities are present] + [Capabilities(4) if negotiated]
```

### Connection Management

**ConnectMessage**: Request to establish a new connection
```
Version(1) + Type(1) + Protocol(1) + ChannelID(16) + [AddrLen(1) + Addr(N) + Port(2) if TCP]
```

**ConnectResponseMessage**: Response to connection request
```
Version(1) + Type(1) + Success(1) + ChannelID(16) + [ErrorLen(1) + Error(N) if !Success]
```

**DisconnectMessage**: Request to close a connection or one TCP direction
```
Version(1) + Type(1) + ChannelID(16) + [ErrorLen(1) + Error(N) if error or CloseWrite] + [CloseWrite(1) if half-closing]
```

`Capabilities` is a bit field negotiated during authentication; the server returns only capabilities also advertised by the client. `CapabilityTCPHalfClose` lets a peer distinguish a directional TCP write shutdown from a full disconnect. When set, `DisconnectMessage.CloseWrite` shuts down only the receiving side's write direction and keeps the reverse data stream open. Older peers that do not advertise this capability continue using full-close behavior.

### Data Transfer

**DataMessage**: Data transmission between client and server
```
Version(1) + Type(1) + Protocol(1) + ChannelID(16) + Compression(1) + DataLen(4) + Data(N) +
    [AddrLen(1) + Addr(N) + Port(2) if UDP]
```

### Sealed Channels (Generation 2)

**ChannelOpenMessage**: Request the relay to bind an encrypted channel
```
Version(1) + Type(1) + ChannelID(16) + [Resume(1) if resuming]
```

The message deliberately carries no protocol/address/port: the destination is
inside the sealed channel. The relay binds the channel to a provider and
forwards the open frame; a resume is forwarded to the provider the channel is
already bound to.

**SealedMessage**: One opaque frame of a channel's encrypted stream
```
Version(1) + Type(1) + ChannelID(16) + DataLen(4) + Data(N)
```

The relay routes it by channel ID only. `Data` contains the Noise handshake
messages and, once established, the encrypted stream of the channel: connect
requests (with destination), connect responses, payload bytes and peer errors.
Compression happens inside the channel, before encryption. `channel_open` and
`disconnect` frames are the only channel-related messages a generation-2 peer
sends in plaintext, and both carry nothing but the channel ID.

**ChannelAuthMessage**: one side's proof of the connector-token secret
```
Version(1) + Type(1) + DataLen(4) + JSON{channel_id, token_id?, role, proof}
```

It travels only inside `SealedMessage` payloads, so the relay never sees it.
The connector sends role `initiator` with the derived `token_id` and a
`proof` (HMAC of the secret's key over the final Noise handshake hash); the
provider looks the key up by `token_id`, verifies, and answers with role
`responder`. The connector sends no destination before that answer verifies.
A pairing without connector-token secrets never exchanges this message.

## Channel Management

### Channel Identification

Each proxy connection is assigned a unique `ChannelID` (UUID) that serves multiple purposes:

- Links related messages across the WebSocket connection
- Enables multiplexing multiple proxy connections over a single WebSocket
- Facilitates message routing in relay proxy mode

### Message Queuing

LinkSocks uses channel-specific message queues to handle asynchronous message delivery. Each channel gets its own message queue with a buffer size of 1000 messages. When the queue is full, new messages are dropped to prevent memory exhaustion.

### Channel Cleanup

When connections close, the system automatically:
- Removes the channel from active channel maps
- Closes and removes the associated message queue
- Cleans up any pending goroutines

## TCP Connection Flow

### Forward Proxy Mode

1. **Connection Request**: Client sends ConnectMessage with target address and port
2. **Server Processing**: Server attempts to establish connection to target
3. **Response**: Server sends ConnectResponseMessage indicating success or failure
4. **Data Exchange**: Bidirectional DataMessage exchange until connection closes
5. **Cleanup**: DisconnectMessage sent when either side closes

### Reverse Proxy Mode

In reverse proxy mode, the server initiates connections to the client:

1. **Server Request**: Server sends ConnectMessage with target address and port
2. **Client Processing**: Client attempts to establish connection to target
3. **Response**: Client sends ConnectResponseMessage indicating success or failure
4. **Data Exchange**: Bidirectional DataMessage exchange until connection closes
5. **Cleanup**: DisconnectMessage sent when either side closes

## UDP Handling

UDP over SOCKS5 requires special handling due to its connectionless nature. The process involves SOCKS5 UDP association and WebSocket message exchange.

### SOCKS5 UDP Association Process

When a SOCKS5 client requests UDP ASSOCIATE (cmd=0x03):

1. **Local UDP Listener Creation**
   - LinkSocks creates a local UDP listener on an available port
   - This listener will receive UDP packets from the SOCKS5 client
   - The listener address is returned to the SOCKS5 client

2. **WebSocket Connection Setup**
   - LinkSocks sends a ConnectMessage to the server with Protocol="udp"
   - The ChannelID identifies this UDP association
   - No target address is included in the initial ConnectMessage for UDP

3. **SOCKS5 Response**
   - LinkSocks responds to the SOCKS5 client with the local UDP listener address
   - The client will send UDP packets to this address for forwarding

### UDP Data Processing Flow

#### Client → Server Direction

1. **Packet Reception**
   - Local UDP listener receives packet from SOCKS5 client
   - Packet includes SOCKS5 UDP header with target address information

2. **SOCKS5 UDP Header Parsing**
   - Extract target address and port from SOCKS5 UDP header format:
     ```
     RSV(2) + FRAG(1) + ATYP(1) + DST.ADDR(var) + DST.PORT(2) + DATA(var)
     ```

3. **WebSocket Transmission**
   - Create DataMessage with extracted target address
   - Send via WebSocket to server with Protocol="udp"

#### Server → Client Direction

1. **Server Reception**
   - Server receives UDP packet from remote target
   - Server knows the source address of the incoming packet

2. **SOCKS5 UDP Header Construction**
   - Server constructs SOCKS5 UDP header with source address information
   - Format matches SOCKS5 specification

3. **WebSocket Transmission**
   - Create DataMessage with SOCKS5 UDP header + data
   - Send to client via WebSocket

4. **Client Forwarding**
   - Client receives DataMessage and forwards to local UDP listener
   - SOCKS5 client receives packet with proper source address information

### UDP Connection Lifecycle

- **Association**: Lasts until SOCKS5 TCP control connection closes
- **Timeout**: UDP associations may timeout if inactive
- **Cleanup**: When association ends, local UDP listener is closed and resources freed

## Performance

### Data Compression

DataMessage supports conditional compression when data size exceeds the compression threshold (default: 512KB, configurable via `WithCompressionThreshold`). Compression flag in DataMessage is set to 0x01 for gzip compression.

### Batch Processing

LinkSocks implements dynamic batching for network data reads:

**SendManager Batching**
- Network data is batched in a buffer before creating DataMessage
- Default batch wait time: 20ms minimum, 500ms maximum
- Adaptive batching adjusts delay based on connection speed
- Timer-based flushing when delay expires or buffer is full

**Batching Control**
- Dynamic batching can be disabled via `WithDynamicBatching(false)` for immediate sending
- High-speed connections increase batch delay
- Low-speed connections reduce batch delay
- Buffer size and timing limits are configurable via `WithBatchingTimeLimits`

## Error Handling

### Client-Server Connection Failures

**When token validation fails**
- Server sends `AuthResponseMessage{Success: false, Error: "invalid token"}`
- WebSocket connection is immediately closed
- Client receives nonRetriableError and stops reconnection attempts

**When WebSocket connection is lost**
- Client checks if reconnect is enabled and error is not nonRetriableError
- Waits ReconnectDelay (default: 5s; configurable via ClientOption.WithReconnectDelay) before attempting reconnection
- Existing channels remain in memory, DataMessages continue queuing
- Data transmission resumes after successful reconnection

**When no clients are available for load balancing**
- Server waits 10 seconds to find available reverse proxy clients
- Uses round-robin selection with ping liveness checks
- If ping fails, selects next available client
- After 10 seconds with no clients, sends error code 0x03 to SOCKS5 client

### Network Connection Failures

**When target server connection fails**
- Normal mode: immediately sends `ConnectResponseMessage{Success: false, Error: details}`
- SOCKS5 client receives error response (code 0x04) and connection is closed
- FastOpen mode: assumes success initially, detects failure on first data transmission
- FastOpen timeout: disconnects channel if no success confirmation after ConnectTimeout+5 seconds

**When remote peer closes connection**
- Sends `DisconnectMessage{ChannelID: channelID, Error: details}`
- Cleans up resources: removes message queue, deletes from channel maps, cancels context
- Closes SOCKS5 client connection to signal termination

**When connection closes abnormally**
- Channel cleaner checks activity every 60 seconds
- Channels inactive for 12 hours are automatically cleaned up
- RST packets or network timeouts trigger immediate resource cleanup
- Individual channel failures do not affect other channels on the same WebSocket