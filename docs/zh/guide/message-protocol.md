# 消息协议

LinkSocks 在 WebSocket 上使用自定义二进制消息协议。本页详细介绍了消息传输机制和协议规范。

### 协议版本

当前 Go 协议版本：旧版协议代为 `0x05`（主版本 0、子版本 5），端到端加密协议代为 `0x22`（主版本 2、子版本 2）。`linksocks.js` 转发器仍使用旧版帧版本 `0x01`，尚未实现协议代 2 的密封通道。
高 4 位表示主版本，低 4 位表示子版本。主版本不在支持范围内时拒绝消息；子版本不同时允许通信并告警。
连接不会协商出一个双方共同使用的版本：双方各自声明自己使用的协议代，且不会静默降级。

功能最低版本与当前协议版本分开定义：

- 直连信令：`0x01`；没有声明能力版本的旧直连客户端仍可连接。
- 通道迁移：`0x02`，根据直连对端声明的版本判断。
- 网站代理：`0x03`，根据 Worker 响应判断，且注册必须成功。
- 通过网站隧道的 WebSocket 代理：`0x04`，使用 `websocket_frame` 或发起 WebSocket 升级时需要。
- 密封通道：协议代 2（`0x20` 或更高），使用 `channel_open` 和 `sealed` 时需要。
- 密封直连协商：协议代 2 子版本 1（`0x21`），`direct_sealed` 需要。

新增消息类型必须提升子版本。修改现有消息格式导致旧解析器报错时，应先征求项目所有者同意，再提升主版本。

### 协议代 2：端到端加密通道

协议代 2 让转发器不再接触数据内容。连接方通过 `channel_open` 打开通道（消息中不含目标地址），转发器把它绑定到一个提供方，两端随即在 `sealed` 帧中完成 Noise `XX` 握手。
之后目标地址、数据载荷、对端产生的错误和连接决策都在加密通道中传输；转发器只按通道 ID 转发 `sealed` 帧，不解析内容。

转发器仍然可见的信息：哪两条连接互为一对、每个通道 ID、帧大小与时间。转发器自己生成的消息（欢迎日志、伙伴数量、转发器侧错误、网站隧道消息）保持明文，因为发送方就是转发器本身。

协议代 2 的附加规则：

- 客户端在连接查询串中声明协议代（`version=0x22`），转发器用该连接的协议代给自身消息打版本戳。
- 连接中途不允许更换协议代；一旦发生，转发器会关闭该连接。
- 协议代 2 支持直连模式：双方先用只含会话 ID 和 X25519 公钥的 `direct_capabilities` 帧公布密钥，再把候选地址、rendezvous 和探测状态放进用 ECDH 派生密钥加密的 `direct_sealed` 信封；转发器按角色转发信封，看不到对端地址。双方确定路径后，通道数据走用同一密钥认证的 QUIC，不再经过转发器。该认证与实际 QUIC/TLS 连接绑定（把 RFC 5705 exporter 混入握手的 MAC），因此中途分别终结两侧 QUIC 连接的中介无法转发认证证明去读取数据。双方还会各自上报直连通道归属哪个对端（`channel_bind`）：之后的续接会被路由到持有已拨号连接的那台机器，而不是重新随机选一台，这一点在同一个 token 有多个 provider 在线时尤其重要。协议代 2 的直连断开时，入口侧会为同一条通道在转发器上重新建一条密封会话（新的 `channel_open` 加 `XX` 握手，随后一条带 resume 标记的密封 `connect`，让对端沿用已经拨好的连接），再把失效通道上未确认的数据重放过去。两端从一开始就给数据编号，并丢弃已经消费过的数据，因此字节流只会恰好送达一次；数据报通道不在此列——它们本身允许乱序和丢失，不会被要求保持连续序号。密封通道永远不会退回明文转发器写入器，`direct-only` 客户端也永远不会经转发器续接：直连传输一旦失效，连接直接失败，而不会悄悄离开直连路径。
- connector token 可以是 provider 与 connector 之间的共享秘密，而不只是一个转发器可见的凭据。此时 provider 只登记一个派生句柄（秘密经 `HKDF` 按 `relay-token-id` 标签派生），connector 用同一个句柄认证，转发器永远拿不到秘密本身；它存储和展示的句柄是单向的。建立在这种配对上的每条密封通道都会先在密文内交换一次双向 `channel_auth` 证明：双方各自证明自己持有由该秘密派生的密钥（`channel-auth-psk`），证明覆盖最终 Noise 握手哈希，因此一个在两侧分别终结传输的转发器无法伪造出能通过校验的证明。connector 在确认 provider 的证明之前不会发送目标地址（`connect`），responder 则用登记在该句柄下的密钥校验 connector 的证明；校验失败即关闭通道。直连模式的密钥材料也会混入同一个秘密，因此即使转发器中转了 X25519 交换，也派生不出探测和 QUIC 的密钥。转发器仍然看得到句柄（它按句柄路由会话），也可以拒绝或延迟流量，但无法冒充任何一端或读取通道内容。两端都必须按句柄语义派生；如果转发器或 provider 仍持有字面 token，connector 会报告不匹配，此时用 `--legacy-token` 恢复旧的凭据语义。
- 网站发布继续使用旧协议代，因为转发器必须读取 HTTP；加密通道不参与转发器侧的通道迁移。
- 目标地址访问控制由 Connector 的本地代理入口以及 Provider 解密后的出站拨号端执行。中继服务器不对 Connector 转发流量执行目标规则。端点访问控制不受传输路径影响。
- 两端都必须支持协议代 2；协议代 2 的对端不会与旧协议代的对端配对传输通道数据，`--protocol-version v1` 可以让客户端保持旧协议代以便连接未升级的转发器。

## 消息类型

### 身份验证消息

**AuthMessage**：客户端到服务器的初始身份验证
```
Version(1) + Type(1) + TokenLen(1) + Token(N) + Reverse(1) + Instance(16) + [Capabilities(4) if supported]
```

**AuthResponseMessage**：服务器对身份验证的响应
```
Version(1) + Type(1) + Success(1) + [ErrorLen(1) + Error(N) if !Success] + [TokenLen(1) + Token(N) if token or capabilities are present] + [Capabilities(4) if negotiated]
```

### 连接管理

**ConnectMessage**：请求建立新连接
```
Version(1) + Type(1) + Protocol(1) + ChannelID(16) + [AddrLen(1) + Addr(N) + Port(2) if TCP]
```

**ConnectResponseMessage**：对连接请求的响应
```
Version(1) + Type(1) + Success(1) + ChannelID(16) + [ErrorLen(1) + Error(N) if !Success]
```

**DisconnectMessage**：请求关闭连接或单向 TCP 数据流
```
Version(1) + Type(1) + ChannelID(16) + [ErrorLen(1) + Error(N) if error or CloseWrite] + [CloseWrite(1) if half-closing]
```

`Capabilities` 是在身份验证阶段协商的位字段；服务器只返回客户端也声明支持的能力。`CapabilityTCPHalfClose` 允许对端区分单向 TCP 写入关闭与完整断开。启用后，`DisconnectMessage.CloseWrite` 只关闭接收端对应方向的写入，反向数据流仍可继续。未声明该能力的旧版本对端继续使用完整关闭行为。

### 数据传输

**DataMessage**：客户端和服务器之间的数据传输
```
Version(1) + Type(1) + Protocol(1) + ChannelID(16) + Compression(1) + DataLen(4) + Data(N) +
    [AddrLen(1) + Addr(N) + Port(2) if UDP]
```

### 密封通道（协议代 2）

**ChannelOpenMessage**：请求转发器绑定一条加密通道
```
Version(1) + Type(1) + ChannelID(16) + [Resume(1) if resuming]
```

该消息刻意不带协议、地址和端口：目标地址在密封通道内部。转发器把通道绑定到一个提供方并转发该消息；续传请求会转发给通道已绑定的提供方。

**SealedMessage**：通道加密流中的一个不透明帧
```
Version(1) + Type(1) + ChannelID(16) + DataLen(4) + Data(N)
```

转发器只按通道 ID 转发。`Data` 中依次是 Noise 握手消息和加密后的通道数据流：连接请求（含目标地址）、连接响应、载荷数据和对端错误。压缩在通道内部、加密之前完成。协议代 2 的对端以明文发送的通道相关消息只有 `channel_open` 和 `disconnect`，两者除通道 ID 外不携带任何信息。

**ChannelAuthMessage**：某一端对 connector token 秘密的证明
```
Version(1) + Type(1) + DataLen(4) + JSON{channel_id, token_id?, role, proof}
```

它只出现在 `SealedMessage` 的载荷内部，转发器看不到。connector 以 `initiator` 角色发送，带上派生句柄 `token_id` 和覆盖最终 Noise 握手哈希的 `proof`（用秘密派生密钥做 HMAC）；provider 按 `token_id` 找到密钥校验后，以 `responder` 角色回复。connector 在校验通过该回复之前不会发送目标地址。没有配置 connector token 秘密的配对不会交换这条消息。

## 通道管理

### 通道标识

每个代理连接都被分配一个唯一的 `ChannelID`（UUID），它有多个用途：

- 在 WebSocket 连接中链接相关消息
- 通过单个 WebSocket 启用多个代理连接的多路复用
- 在中继代理模式下促进消息路由

### 消息队列

LinkSocks 使用特定于通道的消息队列来处理异步消息传递。每个通道都有自己的消息队列，缓冲区大小为 1000 条消息。当队列满时，新消息将被丢弃以防止内存耗尽。

### 通道清理

当连接关闭时，系统会自动：
- 从活动通道映射中删除通道
- 关闭并删除关联的消息队列
- 清理任何待处理的 goroutine

## TCP 连接流程

### 正向代理模式

1. **连接请求**：客户端发送带有目标地址和端口的 ConnectMessage
2. **服务器处理**：服务器尝试建立到目标的连接
3. **响应**：服务器发送 ConnectResponseMessage 指示成功或失败
4. **数据交换**：双向 DataMessage 交换直到连接关闭
5. **清理**：任何一方关闭时发送 DisconnectMessage

### 反向代理模式

在反向代理模式下，服务器向客户端发起连接：

1. **服务器请求**：服务器发送带有目标地址和端口的 ConnectMessage
2. **客户端处理**：客户端尝试建立到目标的连接
3. **响应**：客户端发送 ConnectResponseMessage 指示成功或失败
4. **数据交换**：双向 DataMessage 交换直到连接关闭
5. **清理**：任何一方关闭时发送 DisconnectMessage

## UDP 处理

由于 UDP 的无连接性质，UDP over SOCKS5 需要特殊处理。该过程涉及 SOCKS5 UDP 关联和 WebSocket 消息交换。

### SOCKS5 UDP 关联过程

当 SOCKS5 客户端请求 UDP ASSOCIATE（cmd=0x03）时：

1. **本地 UDP 监听器创建**
   - LinkSocks 在可用端口上创建本地 UDP 监听器
   - 此监听器将从 SOCKS5 客户端接收 UDP 数据包
   - 监听器地址返回给 SOCKS5 客户端

2. **WebSocket 连接设置**
   - LinkSocks 使用 Protocol="udp" 向服务器发送 ConnectMessage
   - ChannelID 标识此 UDP 关联
   - UDP 的初始 ConnectMessage 中不包含目标地址

3. **SOCKS5 响应**
   - LinkSocks 使用本地 UDP 监听器地址响应 SOCKS5 客户端
   - 客户端将 UDP 数据包发送到此地址进行转发

### UDP 数据处理流程

#### 客户端 → 服务器方向

1. **数据包接收**
   - 本地 UDP 监听器从 SOCKS5 客户端接收数据包
   - 数据包包含带有目标地址信息的 SOCKS5 UDP 头

2. **SOCKS5 UDP 头解析**
   - 从 SOCKS5 UDP 头格式中提取目标地址和端口：
     ```
     RSV(2) + FRAG(1) + ATYP(1) + DST.ADDR(var) + DST.PORT(2) + DATA(var)
     ```

3. **WebSocket 传输**
   - 使用提取的目标地址创建 DataMessage
   - 通过 WebSocket 发送到服务器，Protocol="udp"

#### 服务器 → 客户端方向

1. **服务器接收**
   - 服务器从远程目标接收 UDP 数据包
   - 服务器知道传入数据包的源地址

2. **SOCKS5 UDP 头构造**
   - 服务器使用源地址信息构造 SOCKS5 UDP 头
   - 格式符合 SOCKS5 规范

3. **WebSocket 传输**
   - 使用 SOCKS5 UDP 头 + 数据创建 DataMessage
   - 通过 WebSocket 发送到客户端

4. **客户端转发**
   - 客户端接收 DataMessage 并转发到本地 UDP 监听器
   - SOCKS5 客户端接收具有正确源地址信息的数据包

### UDP 连接生命周期

- **关联**：持续到 SOCKS5 TCP 控制连接关闭
- **超时**：UDP 关联如果不活动可能会超时
- **清理**：关联结束时，本地 UDP 监听器关闭并释放资源

## 性能

### 数据压缩

当数据大小超过压缩阈值时（默认：512KB，可通过 `WithCompressionThreshold` 配置），DataMessage 支持条件压缩。DataMessage 中的压缩标志设置为 0x01 表示 gzip 压缩。

### 批处理

LinkSocks 为网络数据读取实现动态批处理：

**SendManager 批处理**
- 网络数据在创建 DataMessage 之前在缓冲区中批处理
- 默认批处理等待时间：最少 20ms，最多 500ms
- 自适应批处理根据连接速度调整延迟
- 延迟到期或缓冲区满时基于定时器的刷新

**批处理控制**
- 可以通过 `WithDynamicBatching(false)` 禁用动态批处理以立即发送
- 高速连接增加批处理延迟
- 低速连接减少批处理延迟
- 缓冲区大小和时间限制可通过 `WithBatchingTimeLimits` 配置

## 错误处理

### 客户端-服务器连接失败

**当令牌验证失败时**
- 服务器发送 `AuthResponseMessage{Success: false, Error: "invalid token"}`
- WebSocket 连接立即关闭
- 客户端接收 nonRetriableError 并停止重连尝试

**当 WebSocket 连接丢失时**
- 客户端检查是否启用重连且错误不是 nonRetriableError
- 在尝试重连之前等待 ReconnectDelay（默认：5s；可通过 ClientOption.WithReconnectDelay 配置）
- 现有通道保留在内存中，DataMessage 继续排队
- 成功重连后数据传输恢复

**当没有可用客户端进行负载均衡时**
- 服务器等待 10 秒寻找可用的反向代理客户端
- 使用轮询选择和 ping 活跃性检查
- 如果 ping 失败，选择下一个可用客户端
- 10 秒后没有客户端，向 SOCKS5 客户端发送错误代码 0x03

### 网络连接失败

**当目标服务器连接失败时**
- 正常模式：立即发送 `ConnectResponseMessage{Success: false, Error: details}`
- SOCKS5 客户端接收错误响应（代码 0x04）并关闭连接
- FastOpen 模式：最初假设成功，在第一次数据传输时检测失败
- FastOpen 超时：如果在 ConnectTimeout+5 秒后没有成功确认则断开通道

**当远程对等方关闭连接时**
- 发送 `DisconnectMessage{ChannelID: channelID, Error: details}`
- 清理资源：删除消息队列，从通道映射中删除，取消上下文
- 关闭 SOCKS5 客户端连接以发出终止信号

**当连接异常关闭时**
- 通道清理器每 60 秒检查一次活动
- 12 小时不活动的通道自动清理
- RST 数据包或网络超时触发立即资源清理
- 单个通道故障不影响同一 WebSocket 上的其他通道
