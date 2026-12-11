# LinkSocks Python Bindings

[![PyPI version](https://badge.fury.io/py/linksocks.svg)](https://badge.fury.io/py/linksocks)
[![Python versions](https://img.shields.io/pypi/pyversions/linksocks.svg)](https://pypi.org/project/linksocks/)
[![License: MIT](https://img.shields.io/badge/License-MIT-yellow.svg)](https://opensource.org/licenses/MIT)

Python bindings for LinkSocks - a SOCKS5 over WebSocket proxy tool.

## Overview

LinkSocks is a SOCKS proxy implementation over WebSocket protocol that allows you to securely expose SOCKS proxy services under Web Application Firewall (WAF) protection. This package provides Python bindings for the Go implementation.

### Key Features

- 🔄 **Forward & Reverse Proxy**: Support both forward and reverse SOCKS5 proxy modes
- 🌐 **WebSocket Transport**: Works under WAF protection using standard WebSocket connections
- ⚖️ **Load Balancing**: Round-robin load balancing for reverse proxy with multiple clients
- 🔐 **Authentication**: SOCKS5 proxy authentication and secure token-based WebSocket authentication
- 🌍 **Protocol Support**: Full IPv6 over SOCKS5 and UDP over SOCKS5 support
- 🐍 **Pythonic API**: Both synchronous and asynchronous APIs with context manager support

## Installation

### Using pip (Recommended)

```bash
pip install linksocks
```

### Development Installation

```bash
git clone https://github.com/linksocks/linksocks.git
cd linksocks/_bindings/python
pip install -e .
```

### Requirements

- Python 3.9 or later
- Go 1.26.11 or later (for building from source; see `go.mod` for the minimum version)

## Quick Start

### Forward Proxy Example

```python
import asyncio
from linksocks import Server, Client

async def main():
    # Create server and client with async context managers
    async with Server(ws_port=8765) as server:
        # Add forward token asynchronously
        token = await server.async_add_forward_token()
        
        async with Client(token, ws_url="ws://localhost:8765", socks_port=9870, no_env_proxy=True) as client:
            print("✅ Forward proxy ready!")
            print("🌐 SOCKS5 proxy: 127.0.0.1:9870")
            print("🔧 Test: curl --socks5 127.0.0.1:9870 http://httpbin.org/ip")
            
            # Keep running
            await asyncio.sleep(3600)

if __name__ == "__main__":
    asyncio.run(main())
```

### Reverse Proxy Example

```python
import asyncio
from linksocks import Server, Client

async def main():
    # Create server and client with async context managers
    async with Server(ws_port=8765) as server:
        # Add reverse token (port is auto-allocated)
        result = server.add_reverse_token()
        print(f"🔑 Reverse token: {result.token}")
        print(f"🌐 SOCKS5 proxy will be available on: 127.0.0.1:{result.port}")
        
        # Create client in reverse mode
        async with Client(result.token, ws_url="ws://localhost:8765", reverse=True, no_env_proxy=True) as client:
            print("✅ Reverse proxy ready!")
            print(f"🔧 Test: curl --socks5 127.0.0.1:{result.port} http://httpbin.org/ip")
            
            # Keep running
            await asyncio.sleep(3600)

if __name__ == "__main__":
    asyncio.run(main())
```

### Web Site Example

The `Web` class publishes a local HTTP(S) site through a
[linksocks.js](https://github.com/linksocks/linksocks.js) relay. Requests reuse
the WebSocket tunnel, so the origin does not need a public IP or an inbound
port.

```python
from linksocks import Web

with Web(
    ["http://127.0.0.1:8080"],
    url="wss://l.zetx.tech",
) as site:
    host = site.wait_ready(timeout=30)
    print(f"Published at https://{host}")
```

Use `token="..."` for a dashboard token, `domain="blog.example.com"` for a
fixed hostname, and pass several backend URLs to balance across local origins.
`insecure=True` skips TLS verification for HTTPS backends.

The same provider is available from the installed CLI:

```bash
$ linksocks web -u wss://l.zetx.tech -l http://127.0.0.1:8080
[11/02 16:42] INFO     Welcome to LinkSocks.js relay server. This server is running in edge: AMS
                       (Amsterdam, Netherlands), relay: HKG (Hong Kong). Your connection comes from CN
                       (<client-ip>). After you connected, this relay group has 1 provider and 0
                       connectors.
Web site published: https://gden3eme.team1.cc.cd
              INFO     Web site published backends=1 expires=2026-11-02T22:42:28+08:00
                       host=gden3eme.team1.cc.cd temporary=True url=https://gden3eme.team1.cc.cd
              INFO     Temporary URL https://gden3eme.team1.cc.cd expires at 2026-11-02T22:42:28+08:00; it
                       will rotate automatically
```

The relay forwards requests to the local origin:

```bash
$ curl -sS https://gden3eme.team1.cc.cd/
<!doctype html>
<html><head><title>LinkSocks demo site</title></head>
<body><h1>Hello from a local origin</h1><p id="marker">linksocks-web-demo-20261102</p><script src="/assets/app.js"></script></body></html>

$ curl -sS -o /dev/null -w '%{http_code}\n' https://gden3eme.team1.cc.cd/assets/app.js
200
```

## API Reference

### Web Class

The `Web` class publishes local HTTP(S) backends through a linksocks.js relay.

```python
from linksocks import Web

site = Web(
    ["http://127.0.0.1:8080"],
    url="wss://l.zetx.tech",
    token="",
    domain=None,
    insecure=False,
    no_reconnect=False,
    reconnect_delay=None,
    logger=None,
)
```

| Parameter | Type | Default | Description |
|-----------|------|---------|-------------|
| `backends` | `list[str]` | Required | Local HTTP(S) origin URLs |
| `url` | `str` | `"ws://localhost:8765"` | linksocks.js server URL |
| `token` | `str` | `""` | Dashboard provider token |
| `domain` | `str \| None` | `None` | Fixed hostname under the relay's `WEB_ZONE` |
| `insecure` | `bool` | `False` | Skip TLS verification for HTTPS backends |
| `no_reconnect` | `bool` | `False` | Stop when the relay disconnects |
| `reconnect_delay` | `DurationLike` | `None` | Delay between reconnect attempts |
| `logger` | `logging.Logger` | `None` | Python logger for relay messages |

Methods:

- `wait_ready(timeout=None)` / `async_wait_ready(timeout=None)` — block until
  registration and return the assigned hostname.
- `host` — current hostname, updated when a temporary URL rotates.
- `close()` / `async_close()` — stop the provider and release the relay
  registration.
- `Web` supports both `with` and `async with`; the async context manager waits
  for registration before entering the block.

### Server Class

The `Server` class manages WebSocket connections and provides SOCKS5 proxy functionality.

```python
from linksocks import Server, AccessRule

# Create server with options
server = Server(
    ws_host="0.0.0.0",           # WebSocket listen address
    ws_port=8765,                # WebSocket listen port  
    socks_host="127.0.0.1",      # SOCKS5 listen address (reverse mode)
    buffer_size=32768,           # Buffer size for data transfer
    api_key="your_api_key",      # Enable HTTP API
    channel_timeout=30.0,        # WebSocket channel timeout (seconds)
    connect_timeout=10.0,        # Connection timeout (seconds)
    connector_wait_provider=5.0, # Connector wait for provider reconnect (seconds)
    fast_open=False,             # Enable fast open optimization
    upstream_proxy="socks5://proxy:1080",  # Upstream proxy
    upstream_username="user",    # Upstream proxy username
    upstream_password="pass",    # Upstream proxy password
    entry_access_control=[AccessRule(addrs=["192.168.1.0/24"], ports=[22, (90, 150)])],
    dial_access_control=[AccessRule(addrs=["10.0.0.0/8"], ports=[(8000, 9000)])],
)
```

#### Token Management

```python
# Add forward proxy token (synchronous)
token = server.add_forward_token("custom_token")  # or auto-generate with None

# Add forward proxy token (asynchronous - recommended)
token = await server.async_add_forward_token("custom_token")

# Add reverse proxy token
result = server.add_reverse_token(
    token="custom_token",        # optional, auto-generated if None
    port=9870,                   # optional, auto-allocated if None
    username="socks_user",       # optional, SOCKS5 auth username
    password="socks_pass",       # optional, SOCKS5 auth password
    allow_manage_connector=True, # optional, allow client connector management
    rules=[AccessRule(addrs=["192.168.1.1-255"], ports=[80])],  # optional, per-token access control
)
print(f"Token: {result.token}, Port: {result.port}")

# Add connector token  
connector_token = server.add_connector_token("connector_token", "reverse_token")

# Remove any token
success = server.remove_token("token_to_remove")
```

#### Running the Server

```python
# Asynchronous (recommended) - automatically waits for ready
async with server:
    print("Server is ready!")  # No need for async_wait_ready()
    # Server runs while in context

# Synchronous - requires manual wait
server.wait_ready()  # Blocks until ready
# Server runs in background
server.close()  # Clean shutdown

# Manual wait with timeout (only needed for synchronous usage)
server.wait_ready(timeout=30.0)  # 30 second timeout
await server.async_wait_ready(timeout="30s")  # Go duration string (rarely needed)
```

### Client Class

The `Client` class connects to WebSocket servers and provides SOCKS5 functionality.

```python
from linksocks import Client, AccessRule

# Create client with options
client = Client(
    token="your_token",          # Authentication token (required)
    ws_url="ws://localhost:8765", # WebSocket server URL
    reverse=False,               # Enable reverse proxy mode
    socks_host="127.0.0.1",      # SOCKS5 listen address (forward mode)
    socks_port=9870,             # SOCKS5 listen port (forward mode)
    socks_username="user",       # SOCKS5 auth username
    socks_password="pass",       # SOCKS5 auth password
    socks_wait_server=True,      # Wait for server before starting SOCKS5
    reconnect=True,              # Auto-reconnect on disconnect
    reconnect_delay=5.0,         # Reconnect delay (seconds)
    buffer_size=32768,           # Buffer size for data transfer
    channel_timeout=30.0,        # WebSocket channel timeout
    connect_timeout=10.0,        # Connection timeout
    threads=4,                   # Number of processing threads
    fast_open=False,             # Enable fast open optimization
    upstream_proxy="socks5://proxy:1080",  # Upstream proxy
    upstream_username="proxy_user",        # Upstream proxy username
    upstream_password="proxy_pass",        # Upstream proxy password
    no_env_proxy=False,          # Ignore proxy environment variables
    entry_access_control=[AccessRule(addrs=["192.168.1.0/24"], ports=[22])],
    dial_access_control=[AccessRule(addrs=["0.0.0.0/0"], ports=[443])],
)
```

#### Running the Client

```python
# Asynchronous (recommended) - automatically waits for ready
async with client:
    print(f"Client ready! SOCKS5 port: {client.socks_port}")
    print(f"Connected: {client.is_connected}")
    # Client runs while in context

# Synchronous - requires manual wait
client.wait_ready()
print(f"Connected: {client.is_connected}")
client.close()  # Clean shutdown
```

#### Connector Management (Reverse Mode)

```python
# Add connector token (reverse mode only)
connector_token = client.add_connector("my_connector")  # or auto-generate
connector_token = await client.async_add_connector(None)  # async version
```

### Logging

```python
import logging
from linksocks import set_log_level

# Set global log level
set_log_level(logging.DEBUG)
set_log_level("INFO")  # String format

# Use custom logger
logger = logging.getLogger("my_app")
logger.setLevel(logging.DEBUG)
handler = logging.StreamHandler()
handler.setFormatter(logging.Formatter('%(asctime)s - %(name)s - %(levelname)s - %(message)s'))
logger.addHandler(handler)

server = Server(logger=logger)
client = Client("token", logger=logger)
```

### Access Control

`Server`, `Client` and reverse tokens accept `AccessRule` objects that restrict which destinations can be reached. Each rule pairs an address range with a port range; rules are OR-ed together, and within a rule the address must match **and** the port must match. Empty rules allow everything.

```python
from linksocks import AccessRule, Server

rules = [
    AccessRule(addrs=["192.168.1.0/24", "192.168.1.1-255"], ports=[22, (90, 150)]),
    AccessRule(addrs=["10.0.0.0/8"], ports=[443]),
]

server = Server(entry_access_control=rules, dial_access_control=rules)
```

- `addrs`: CIDR blocks (`192.168.1.0/24`), bare IPs (`192.168.1.1`), or address ranges (`1.1.1.1-255` for `1.1.1.1`-`1.1.1.255`, `1.1.1.1-2.2.2.255` for `1.1.1.1`-`2.2.2.255`)
- `ports`: single numbers (`22`) or inclusive `(start, end)` tuples (`(90, 150)`)

Entry control (`entry_access_control`) restricts what the local SOCKS entry accepts; dial control (`dial_access_control`) restricts the destinations actually dialed outbound. On the server side, per-token `rules` override the server-level entry control for that token.

## Extended SDK Configuration

The same options are available in both the CFFI and gopy backends.

```python
from linksocks import AccessControl, AccessRule, Client, PortPool, ReverseTokenOptions, Server

rules = AccessControl([
    AccessRule(addrs=["192.0.2.0/24"], ports=[22, (8000, 8010)]),
])

pool = PortPool.from_range(20000, 20010)
server = Server(
    ws_host="0.0.0.0",
    ws_port=8765,
    port_pool=pool,
    api_key="primary",
    api_keys=["automation"],
    transport_grace="30s",
    ping_interval="30s",
    upstream_proxy="proxy.example:8080",
    upstream_proxy_type="http",
    entry_access_control=rules,
    dial_access_control=rules,
)

provider = Client(
    "provider-token",
    ws_url="wss://relay.example",
    reverse=True,
    protocol_version="v2",
    reconnect=True,
    retry_auth_failure=True,
    ech="auto",
    direct_mode="auto",
    direct_discovery="stun",
    stun_servers=["stun.example:3478"],
    stun_timeout="2s",
    direct_host_candidates="auto",
    direct_upnp=False,
    direct_only_action="exit",
    connector_token_secret="shared-connector-secret",
    dial_access_control=rules,
)

token = server.add_reverse_token(
    ReverseTokenOptions(
        token="managed-provider",
        allow_manage_connector=True,
        rules=rules,
    )
)
```

`PortPool` accepts an explicit list or `PortPool.from_range(start, end)`.
`AccessControl` provides `allow(host, port)`, `empty`, and `raw_rules()`.
`ReverseTokenOptions` groups reverse-token settings, including optional per-token entry rules.
`Client` also provides `add_connector_secret()` and `remove_connector()` for shared connector credentials.

Long-running operations have matching `async_*` methods, including token creation/removal and `wait_ready()`.
Both `Server`, `Client`, and `Web` support synchronous and asynchronous context managers.

## Advanced Examples

### Relay Proxy with Connector Management

```python
import asyncio
from linksocks import Server, Client

async def agent_proxy():
    # Server with connector autonomy enabled
    async with Server(ws_port=8765) as server:
        result = server.add_reverse_token(allow_manage_connector=True)
        print(f"🔑 Provider token: {result.token}")
        print(f"🌐 SOCKS5 proxy will be available on: 127.0.0.1:{result.port}")
        
        # Provider client (provides network access)
        async with Client(result.token, ws_url="ws://localhost:8765", reverse=True, no_env_proxy=True) as provider:
            print("✅ Agent proxy server and provider ready!")
            
            # Provider can manage its own connectors
            connector_token = await provider.async_add_connector("my_connector")
            print(f"🔑 Connector token: {connector_token}")
            
            # Now external connectors can use this token
            print(f"🔧 Start connector: linksocks connector -t {connector_token} -u ws://localhost:8765 -p 1180")
            
            await asyncio.sleep(3600)

asyncio.run(agent_proxy())
```

### Error Handling and Monitoring

```python
import asyncio
import logging
from linksocks import Client

async def robust_client():
    logger = logging.getLogger("robust_client")
    
    client = Client(
        "your_token",
        ws_url="ws://server:8765",
        reconnect=True,
        reconnect_delay=5.0,
        no_env_proxy=True,
        logger=logger
    )
    
    try:
        async with client:
            logger.info("✅ Client connected successfully")
            
            # Monitor connection status
            while True:
                if not client.is_connected:
                    logger.warning("⚠️  Connection lost, reconnecting...")
                    
                await asyncio.sleep(5)
                    
    except asyncio.TimeoutError:
        logger.error("❌ Connection timeout after 30 seconds")
    except Exception as e:
        logger.error(f"❌ Client error: {e}")
    finally:
        logger.info("🔄 Client shutting down")

asyncio.run(robust_client())
```

### HTTP API Integration

```python
import asyncio
import aiohttp
from linksocks import Server

async def api_server_example():
    # Start server with API enabled
    server = Server(ws_port=8765, api_key="secret_api_key")
    
    async with server:
        print("✅ Server with API ready!")
        
        # Use HTTP API to manage tokens
        async with aiohttp.ClientSession() as session:
            headers = {"X-API-Key": "secret_api_key"}
            
            # Add forward token via API
            async with session.post(
                "http://localhost:8765/api/token",
                headers=headers,
                json={"type": "forward", "token": "api_token"}
            ) as resp:
                result = await resp.json()
                print(f"📝 Added token via API: {result}")
            
            # Get server status
            async with session.get(
                "http://localhost:8765/api/status",
                headers=headers
            ) as resp:
                status = await resp.json()
                print(f"📊 Server status: {status}")
        
        await asyncio.sleep(3600)

asyncio.run(api_server_example())
```

## Type Hints

The package includes comprehensive type hints for better IDE support:

```python
from typing import Optional
from linksocks import Server, Client, ReverseTokenResult

def create_proxy_pair(token: str, port: Optional[int] = None) -> tuple[Server, Client]:
    server = Server(ws_port=8765)
    server.add_forward_token(token)
    
    client = Client(token, ws_url="ws://localhost:8765", socks_port=port or 9870, no_env_proxy=True)
    return server, client

# ReverseTokenResult is a dataclass
server = Server(ws_port=8765)
result: ReverseTokenResult = server.add_reverse_token()
print(f"Token: {result.token}, Port: {result.port}")
```

## Comparison with CLI Tool

| Feature | Python Bindings | Go CLI Tool |
|---------|-----------------|-------------|
| **Integration** | Library for Python apps | Standalone binary |
| **API Style** | Object-oriented, async/sync | Command-line flags |
| **Use Cases** | Embedded in applications | Quick setup, scripting |
| **Performance** | Same (uses Go backend) | Same |
| **Features** | Full feature parity | Full feature parity |

## Troubleshooting

### Common Issues

1. **Import Error**: Make sure the Go version specified in `go.mod` or newer is installed when building from source
2. **Connection Refused**: Check that server is running and ports are correct
3. **Authentication Failed**: Verify tokens match between server and client
4. **Port Already in Use**: Choose different ports or check for existing processes

### Debug Logging

```python
import logging
from linksocks import set_log_level

# Enable debug logging
set_log_level(logging.DEBUG)

# Or use environment variable
import os
os.environ["LINKSOCKS_LOG_LEVEL"] = "DEBUG"
```

### Performance Tuning

```python
# Increase buffer size for high-throughput scenarios
server = Server(buffer_size=65536)
client = Client("token", buffer_size=65536, threads=8)

# Enable fast open for lower latency
server = Server(fast_open=True)
client = Client("token", fast_open=True)
```

## Contributing

We welcome contributions! Please see the main [LinkSocks repository](https://github.com/linksocks/linksocks) for contribution guidelines.

## License

This project is licensed under the MIT License.

## Links

- 📚 [Full Documentation](https://linksocks.github.io/linksocks/)
- 🐛 [Issue Tracker](https://github.com/linksocks/linksocks/issues)
- 💬 [Discussions](https://github.com/linksocks/linksocks/discussions)
- 📦 [PyPI Package](https://pypi.org/project/linksocks/)
- 🐳 [Docker Hub](https://hub.docker.com/r/jackzzs/linksocks)
