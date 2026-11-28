# Relay connection transport

How the Go client reaches a relay (or the zone coordinator), and what was
measured on the way there.

## Current: TLS over TCP with Encrypted Client Hello

Every relay connection is a WebSocket over TLS. On top of that the client
offers **Encrypted Client Hello** by default (`--ech auto`):

1. The client looks for an `ech` parameter in the relay hostname's HTTPS DNS
   record. Discovery queries the operating system's configured DNS resolvers and
   a global DoH pool (Cloudflare, Google Public DNS and Quad9) concurrently, then
   follows each resolver's own CNAME and HTTPS AliasMode chain. The first
   structurally valid ECH config wins; no country-specific resolver is preferred.
   Additional HTTPS DoH endpoints can be appended with the comma-separated
   `LINKSOCKS_ECH_DOH` environment variable. `--ech-config` /
   `LINKSOCKS_ECH_CONFIG` pins a supplied config instead.
2. Results are cached per hostname in memory using the minimum TTL across the
   CNAME and HTTPS AliasMode chain and the HTTPS service record. Cache lifetime
   is bounded to one minute through one hour; misses are cached for 30 seconds.
   Redirects trigger a separate
   discovery for each new hostname. Windows uses DNS servers from active network
   adapters; Unix systems read `/etc/resolv.conf`.
3. When the server rejects ECH the handshake ends with
   `*tls.ECHRejectionError`. The client retries once with the server's retry
   configs when they are available; otherwise auto mode falls back to a plain
   ClientHello so a stale or malformed config cannot take the connection down.
4. If no ECH config is found, auto mode uses standard Go TLS without ECH. The
   relay hostname remains visible as SNI. `--ech off` disables ECH.

Verified against the public relay (2026-11-09):
```
DBG Relay TLS handshake finished ech_accepted=true host=l.zetx.tech
DBG Relay TLS handshake finished ech_accepted=true host=cdn.team1.cc.cd
INF Authentication successful for reverse proxy
```

## Why not QUIC

`--protocol-version v2` and the zone protocol encrypt end-to-end, but the
transport to the relay is still TCP. Moving it to HTTP/3 would need the client
to speak WebSocket over HTTP/3 (RFC 9220), which requires the edge to advertise
`SETTINGS_ENABLE_CONNECT_PROTOCOL` (RFC 8441). Probing the deployed relay
(CNAME target `cfwsrc.zetx.tech`) over HTTP/2 shows the edge does not:

```
tls: version=304 alpn="h2" echAccepted=true
edge setting 0x3 = 256
edge setting 0x4 = 65536
edge setting 0x5 = 16777215
=> ENABLE_CONNECT_PROTOCOL NOT advertised: no extended CONNECT
```

Without extended CONNECT there is no standards-track way to run a WebSocket
(and therefore the relay link) over HTTP/3 against this edge, so the client
keeps TLS over TCP. Direct mode (peer-to-peer QUIC between provider and
connector) is unaffected and still the transport for direct connections.

Re-check after a Cloudflare change:

```bash
LINKSOCKS_EDGE_PROBE=l.zetx.tech:443 go test ./tests -run TestEdgeAdvertisesExtendedConnect -v
```

The test prints the edge's SETTINGS; `SETTINGS_ENABLE_CONNECT_PROTOCOL`
(`0x8`) is the gate. It also reports whether the TLS handshake negotiated ECH.
