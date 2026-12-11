package linksocks

import (
	"context"
	"net"
	"sync"
	"time"
)

const (
	maxConcurrentProxyHandshakes = 128
	defaultProxyHandshakeTimeout = 10 * time.Second
)

type proxyHandshakeContextKey struct{}
type proxyHandshakeTimeoutContextKey struct{}

type proxyHandshakeLease struct {
	once    sync.Once
	release func()
}

func (l *proxyHandshakeLease) releaseSlot() {
	if l == nil || l.release == nil {
		return
	}
	l.once.Do(l.release)
}

type proxyHandshakeLimiter struct {
	slots chan struct{}
}

func newProxyHandshakeLimiter(limit int) *proxyHandshakeLimiter {
	if limit <= 0 {
		limit = maxConcurrentProxyHandshakes
	}
	return &proxyHandshakeLimiter{slots: make(chan struct{}, limit)}
}

func (l *proxyHandshakeLimiter) tryAcquire() (func(), bool) {
	if l == nil {
		return func() {}, true
	}
	select {
	case l.slots <- struct{}{}:
		var once sync.Once
		return func() {
			once.Do(func() { <-l.slots })
		}, true
	default:
		return nil, false
	}
}

func withProxyHandshakeLease(ctx context.Context, release func()) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, proxyHandshakeContextKey{}, &proxyHandshakeLease{release: release})
}

func withProxyHandshakeTimeout(ctx context.Context, timeout time.Duration) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, proxyHandshakeTimeoutContextKey{}, timeout)
}

func releaseProxyHandshake(ctx context.Context) {
	if ctx == nil {
		return
	}
	lease, _ := ctx.Value(proxyHandshakeContextKey{}).(*proxyHandshakeLease)
	lease.releaseSlot()
}

func setProxyHandshakeDeadline(conn net.Conn, deadline time.Time) {
	if conn != nil {
		_ = conn.SetDeadline(deadline)
	}
}

func beginProxyHandshake(ctx context.Context, conn net.Conn) {
	timeout := defaultProxyHandshakeTimeout
	if ctx != nil {
		if override, ok := ctx.Value(proxyHandshakeTimeoutContextKey{}).(time.Duration); ok && override > 0 {
			timeout = override
		}
	}
	setProxyHandshakeDeadline(conn, time.Now().Add(timeout))
}

func completeProxyHandshake(ctx context.Context, conn net.Conn) {
	setProxyHandshakeDeadline(conn, time.Time{})
	releaseProxyHandshake(ctx)
}
