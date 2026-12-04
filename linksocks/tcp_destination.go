package linksocks

import (
	"context"
	"fmt"
	"net"
	"strconv"
)

// dialTCPDestination resolves restricted destinations once and connects only
// to addresses that satisfy every applicable dial rule. Unrestricted requests
// retain the normal hostname resolution behavior of the selected transport.
func (r *Relay) dialTCPDestination(ctx context.Context, host string, port int) (net.Conn, error) {
	return r.dialTCPDestinationWithResolver(ctx, host, port, net.DefaultResolver)
}

func (r *Relay) dialTCPDestinationWithResolver(ctx context.Context, host string, port int, resolver accessIPResolver) (net.Conn, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if r.option.ConnectTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, r.option.ConnectTimeout)
		defer cancel()
	}

	tokenAC := dialAccessControlFromContext(ctx)
	globalAC := r.DialAccessControl()
	targets := []string{host}
	if !tokenAC.allowsAnyAddress(port) || !globalAC.allowsAnyAddress(port) {
		resolveCtx, cancel := context.WithTimeout(ctx, accessResolveTimeout)
		addresses, err := resolver.LookupIPAddr(resolveCtx, host)
		cancel()
		if err != nil {
			return nil, fmt.Errorf("resolve destination %s: %w", host, err)
		}
		targets = nil
		for _, address := range addresses {
			if address.IP == nil {
				continue
			}
			ip := address.IP.String()
			if tokenAC.Allow(ip, port) && globalAC.Allow(ip, port) {
				targets = append(targets, address.String())
			}
		}
		if len(targets) == 0 {
			return nil, fmt.Errorf("destination %s:%d blocked by access control", host, port)
		}
	}

	var lastErr error
	for _, target := range targets {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		address := net.JoinHostPort(target, strconv.Itoa(port))
		var conn net.Conn
		var err error
		switch {
		case r.option.UpstreamProxy == "":
			conn, err = (&net.Dialer{}).DialContext(ctx, "tcp", address)
		case r.option.UpstreamProxyType == ProxyTypeHTTP:
			conn, err = r.dialViaHTTPContext(ctx, address)
		case r.option.UpstreamProxyType == ProxyTypeNone || r.option.UpstreamProxyType == ProxyTypeSocks5:
			conn, err = r.dialViaSocks5Context(ctx, address)
		default:
			return nil, fmt.Errorf("unsupported upstream proxy type %q", r.option.UpstreamProxyType)
		}
		if err == nil {
			return conn, nil
		}
		lastErr = err
	}
	return nil, lastErr
}
