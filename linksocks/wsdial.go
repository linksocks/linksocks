package linksocks

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/gorilla/websocket"
	"github.com/linksocks/linksocks/linksocks/ech"
	"github.com/rs/zerolog"
)

// relayDialOptions configures how a client connects to a relay or coordinator.
type relayDialOptions struct {
	// Insecure skips TLS certificate verification.
	Insecure bool
	// ECHMode is ECHAuto (default) or ECHOff.
	ECHMode string
	// ECHConfig pins the ECH config list (--ech-config / LINKSOCKS_ECH_CONFIG).
	// It replaces every discovery source.
	ECHConfig []byte
	// echOverride replaces the discovered ECH config list; the dial layer sets
	// it when a server hands out retry configs, and tests use it directly.
	echOverride []byte
	// NoEnvProxy ignores proxy settings from the environment.
	NoEnvProxy bool
	RootCAs    *x509.CertPool
	Logger     zerolog.Logger
}

// newRelayDialer builds a WebSocket dialer for one URL. The TLS configuration
// is rebuilt per URL, so each redirect hop gets the ECH config published for
// its own host.
func newRelayDialer(ctx context.Context, rawURL string, opt relayDialOptions) (*websocket.Dialer, error) {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return nil, err
	}

	dialer := &websocket.Dialer{
		HandshakeTimeout: websocket.DefaultDialer.HandshakeTimeout,
		ReadBufferSize:   websocket.DefaultDialer.ReadBufferSize,
		WriteBufferSize:  websocket.DefaultDialer.WriteBufferSize,
	}
	if !opt.NoEnvProxy {
		dialer.Proxy = http.ProxyFromEnvironment
	}

	switch parsed.Scheme {
	case "wss", "https":
		echMode := opt.ECHMode
		if echMode == "" {
			echMode = ECHAuto
		}
		override := opt.echOverride
		if override == nil {
			override = opt.ECHConfig
		}
		dialer.TLSClientConfig = ech.Config(ctx, ech.Request{
			Host:     parsed.Hostname(),
			Insecure: opt.Insecure,
			Mode:     echMode,
			Pinned:   override,
			Logger:   opt.Logger,
		})
		if opt.RootCAs != nil {
			dialer.TLSClientConfig.RootCAs = opt.RootCAs
		}
	case "ws", "http":
		if opt.Insecure {
			dialer.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
		}
	}
	return dialer, nil
}

// dialRelayWebSocket opens a WebSocket connection, following up to MaxRedirects
// HTTP redirects.
//
// Entry points that front several relay backends (for example the linksocks.js
// load-balancer worker) answer the opening handshake with a redirect to a
// healthy backend. A client that does not follow it can never establish a
// connection, so every WebSocket mode must use this helper.
//
// ECH is offered when the target host publishes an ECH config. A rejected
// offer can be retried once with server-provided configs, then once without ECH.
func dialRelayWebSocket(ctx context.Context, rawURL string, opt relayDialOptions) (*websocket.Conn, error) {
	currentURL := rawURL
	baseOpt := opt
	echRetryHost := ""
	echConfigRetried := false
	plainRetried := false

	for redirectsLeft := MaxRedirects; redirectsLeft >= 0; redirectsLeft-- {
		parsed, err := url.Parse(currentURL)
		if err != nil {
			return nil, err
		}
		host := strings.ToLower(parsed.Hostname())
		if host != echRetryHost {
			echRetryHost = host
			echConfigRetried = false
			plainRetried = false
			opt = baseOpt
		}

		for {
			dialer, err := newRelayDialer(ctx, currentURL, opt)
			if err != nil {
				return nil, err
			}
			conn, resp, err := dialer.DialContext(ctx, currentURL, nil)
			if err == nil {
				return conn, nil
			}
			if resp != nil && resp.Body != nil {
				_ = resp.Body.Close()
			}

			if ech.Offered(dialer.TLSClientConfig) {
				var rejection *tls.ECHRejectionError
				if errors.As(err, &rejection) {
					if !echConfigRetried && len(rejection.RetryConfigList) > 0 {
						echConfigRetried = true
						opt.echOverride = rejection.RetryConfigList
						opt.Logger.Info().Str("host", currentURL).Msg("Relay rejected ECH and offered new configs; retrying with them")
						continue
					}
					if !plainRetried {
						plainRetried = true
						opt.ECHMode = ECHOff
						opt.echOverride = nil
						opt.Logger.Warn().Err(err).Msg("Encrypted Client Hello was rejected; retrying without ECH")
						continue
					}
				} else if !plainRetried && ech.HandshakeFailed(err) {
					plainRetried = true
					opt.ECHMode = ECHOff
					opt.echOverride = nil
					opt.Logger.Warn().Err(err).Msg("Encrypted Client Hello failed; retrying without ECH")
					continue
				}
			}

			if !errors.Is(err, websocket.ErrBadHandshake) || resp == nil ||
				resp.StatusCode < 301 || resp.StatusCode > 308 {
				return nil, err
			}

			location := resp.Header.Get("Location")
			if location == "" {
				return nil, errors.New("redirect response missing Location header")
			}
			if redirectsLeft == 0 {
				return nil, fmt.Errorf("too many redirects (maximum %d)", MaxRedirects)
			}

			next, parseErr := url.Parse(location)
			if parseErr != nil {
				return nil, parseErr
			}
			if !next.IsAbs() {
				base, baseErr := url.Parse(currentURL)
				if baseErr != nil {
					return nil, baseErr
				}
				next = base.ResolveReference(next)
			}
			secureCurrent := strings.EqualFold(parsed.Scheme, "https") || strings.EqualFold(parsed.Scheme, "wss")
			switch strings.ToLower(next.Scheme) {
			case "http":
				if secureCurrent {
					return nil, errors.New("refusing insecure WebSocket redirect from a secure connection")
				}
				next.Scheme = "ws"
			case "https":
				next.Scheme = "wss"
			case "ws":
				if secureCurrent {
					return nil, errors.New("refusing insecure WebSocket redirect from a secure connection")
				}
				next.Scheme = "ws"
			case "wss":
				next.Scheme = "wss"
			default:
				return nil, fmt.Errorf("unsupported WebSocket redirect scheme %q", next.Scheme)
			}

			opt.Logger.Debug().
				Str("from", currentURL).
				Str("to", next.String()).
				Int("status", resp.StatusCode).
				Int("redirects_left", redirectsLeft).
				Msg("Following WebSocket redirect")
			currentURL = next.String()
			if !strings.EqualFold(parsed.Hostname(), next.Hostname()) {
				echRetryHost = ""
			}
			break
		}
	}
	return nil, fmt.Errorf("too many redirects (maximum %d)", MaxRedirects)
}
