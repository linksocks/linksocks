// Package ech offers Encrypted Client Hello for relay connections.
//
// A client that offers ECH hides the relay hostname from the TLS ClientHello,
// which is what keeps the connection alive on networks that block specific
// hostnames by SNI. Because that network behaviour is exactly when the ECH
// config is hardest to fetch, discovery reads the host's HTTPS DNS record
// through the operating system's configured resolvers. A user can pin a config
// with --ech-config. Nothing is written to disk.
package ech

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/miekg/dns"
	"github.com/rs/zerolog"
)

// Modes accepted by --ech and LINKSOCKS_ECH.
const (
	// Auto looks up the ECH config list published in the relay host's HTTPS
	// DNS record and offers Encrypted Client Hello when one is found.
	Auto = "auto"
	// Off connects with a plain TLS ClientHello.
	Off = "off"
)

// ParseMode validates an ECH mode value.
func ParseMode(value string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "", Auto:
		return Auto, nil
	case Off, "none", "disable", "disabled":
		return Off, nil
	}
	return "", fmt.Errorf("invalid ech mode %q: use auto or off", value)
}

// ParseConfigList accepts a serialized ECHConfigList as base64 (standard or
// URL alphabet, padding optional) or as "@path" pointing at a file that
// contains it. It is the value of --ech-config / LINKSOCKS_ECH_CONFIG.
func ParseConfigList(value string) ([]byte, error) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return nil, nil
	}
	if path, ok := strings.CutPrefix(trimmed, "@"); ok {
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("read ech config file: %w", err)
		}
		trimmed = strings.TrimSpace(string(data))
	}
	for _, encoding := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		if decoded, err := encoding.DecodeString(trimmed); err == nil && len(decoded) > 0 {
			return decoded, nil
		}
	}
	return nil, errors.New("ech config must be a base64 ECHConfigList (or @file containing one)")
}

// echSystemLookup and systemDNSServers are swapped in tests.
var (
	echSystemLookup  = lookupECHViaSystemDNS
	systemDNSServers = configuredDNSServers
	maxCNAMEHops     = 8
	// systemDNSNames bounds how many names from a CNAME chain the system
	// resolver is asked about, because zones rotate the chain between queries.
	systemDNSNames = 6
	// systemDNSPasses bounds how many times the walk restarts from the
	// original name, catching a rotation that puts the record back in view.
	systemDNSPasses = 2
	// DNS discovery must not hold up the connection when the system resolver
	// has no ECH record.
	systemDNSBudget = 2 * time.Second
	discoveryBudget = 2 * time.Second
	// dnsQueryTimeout bounds a single query.
	dnsQueryTimeout = time.Second
	// maxDNSServers caps how many resolvers one walk asks.
	maxDNSServers = 6
)

const (
	echCacheMinTTL  = time.Minute
	echCacheMaxTTL  = time.Hour
	echCacheMissTTL = 30 * time.Second
)

type cacheEntry struct {
	list    []byte
	expires time.Time
}

var (
	echCacheMu sync.Mutex
	echCache   = map[string]cacheEntry{}
)

// discoverySources names the source that produced a config, for logging.
type discovery struct {
	list   []byte
	source string
	ttl    time.Duration
}

// echConfigListFor returns the serialized ECHConfigList published for host, or
// nil when nothing usable is found.
func echConfigListFor(ctx context.Context, host string, log zerolog.Logger) []byte {
	if host == "" {
		return nil
	}
	now := time.Now()
	echCacheMu.Lock()
	if entry, ok := echCache[host]; ok && now.Before(entry.expires) {
		echCacheMu.Unlock()
		return entry.list
	}
	echCacheMu.Unlock()

	discoveryCtx, cancel := context.WithTimeout(ctx, discoveryBudget)
	defer cancel()
	found := discoverECHConfigList(discoveryCtx, host, log)
	ttl := found.ttl
	if ttl <= 0 {
		ttl = echCacheMissTTL
	} else if ttl < echCacheMinTTL {
		ttl = echCacheMinTTL
	}
	if ttl > echCacheMaxTTL {
		ttl = echCacheMaxTTL
	}
	echCacheMu.Lock()
	echCache[host] = cacheEntry{list: found.list, expires: now.Add(ttl)}
	echCacheMu.Unlock()

	switch {
	case len(found.list) == 0:
		log.Trace().Str("host", host).Msg("No ECH config found for the relay host")
	case found.source == "":
		log.Debug().Str("host", host).Int("config_bytes", len(found.list)).Msg("Using Encrypted Client Hello for the relay connection")
	default:
		log.Debug().Str("host", host).Str("source", found.source).
			Int("config_bytes", len(found.list)).
			Str("ech_config", base64.StdEncoding.EncodeToString(found.list)).
			Msg("Using Encrypted Client Hello for the relay connection")
	}
	return found.list
}

// discoverECHConfigList reads the ECH configuration published for this host
// through the operating system's DNS resolvers.
func discoverECHConfigList(ctx context.Context, host string, log zerolog.Logger) discovery {
	if entry, ok := cachedEntry(host); ok {
		return discovery{list: entry, source: "cache"}
	}

	list, ttl, answered := echSystemLookup(ctx, host)
	if len(list) > 0 {
		return discovery{list: list, source: "system-dns", ttl: ttl}
	}

	if answered {
		log.Trace().Str("host", host).Msg("Relay host publishes no ECH config")
	}
	return discovery{}
}

func cachedEntry(host string) ([]byte, bool) {
	echCacheMu.Lock()
	defer echCacheMu.Unlock()
	entry, ok := echCache[host]
	if !ok || time.Now().After(entry.expires) || len(entry.list) == 0 {
		return nil, false
	}
	return entry.list, true
}

// lookupECHViaSystemDNS queries the operating system's configured resolvers for
// the host's HTTPS record and follows CNAME chains. answered reports whether a
// resolver replied at all.
func lookupECHViaSystemDNS(ctx context.Context, host string) (list []byte, ttl time.Duration, answered bool) {
	servers := dnsServers()
	if len(servers) == 0 {
		return nil, 0, false
	}
	ctx, cancel := context.WithTimeout(ctx, systemDNSBudget)
	defer cancel()

	// Providers disagree about which name in a CNAME chain carries the HTTPS
	// record, and zones rotate their chains between queries. Ask about the
	// original name and about every name the chain mentions.
	answeredAny := false
	for pass := 0; pass < systemDNSPasses; pass++ {
		queue := []string{dns.Fqdn(host)}
		seen := map[string]bool{queue[0]: true}
		for len(queue) > 0 && len(seen) <= systemDNSNames {
			name := queue[0]
			queue = queue[1:]
			list, ttl, answered, targets := queryHTTPSName(ctx, servers, name)
			if answered {
				answeredAny = true
			}
			if len(list) > 0 {
				return list, ttl, true
			}
			for _, target := range targets {
				target = dns.Fqdn(target)
				if !seen[target] {
					seen[target] = true
					queue = append(queue, target)
				}
			}
		}
	}
	return nil, 0, answeredAny
}

func dnsServers() []string {
	servers := systemDNSServers()
	if len(servers) > maxDNSServers {
		servers = servers[:maxDNSServers]
	}
	return servers
}

// queryHTTPSName asks each resolver in turn for one name, following the name's
// own CNAME chain. It returns the ECH config, the TTL, whether any resolver
// answered, and the CNAME targets seen along the way.
func queryHTTPSName(ctx context.Context, servers []string, host string) ([]byte, time.Duration, bool, []string) {
	client := &dns.Client{Timeout: dnsQueryTimeout}
	answered := false
	var targets []string
	name := host
	for hop := 0; hop < maxCNAMEHops; hop++ {
		message := new(dns.Msg)
		message.SetQuestion(name, dns.TypeHTTPS)
		var response *dns.Msg
		for _, server := range servers {
			if ctx.Err() != nil {
				return nil, 0, answered, targets
			}
			reply, _, err := client.ExchangeContext(ctx, message, server)
			// A truncated answer means the resolver wants TCP.
			if reply != nil && reply.Truncated {
				tcpClient := &dns.Client{Net: "tcp", Timeout: dnsQueryTimeout}
				if reply, _, err := tcpClient.ExchangeContext(ctx, message, server); err == nil && reply != nil && !reply.Truncated && reply.Rcode == dns.RcodeSuccess {
					response = reply
					break
				}
				continue
			}
			if err == nil && reply != nil && reply.Rcode == dns.RcodeSuccess {
				response = reply
				break
			}
		}
		if response == nil {
			return nil, 0, answered, targets
		}
		answered = true
		targets = append(targets, cnameTargets(response.Answer)...)
		if list, ttl := echFromRecords(response.Answer); len(list) > 0 {
			return list, ttl, true, targets
		}
		next, ok := lastCNAMETarget(response.Answer)
		if !ok {
			return nil, 0, answered, targets
		}
		name = next
	}
	return nil, 0, answered, targets
}

// cnameTargets lists every CNAME target in an answer.
func cnameTargets(records []dns.RR) []string {
	var targets []string
	for _, record := range records {
		if cname, ok := record.(*dns.CNAME); ok {
			targets = append(targets, cname.Target)
		}
	}
	return targets
}

// lastCNAMETarget returns the terminal name of a CNAME chain in an answer.
func lastCNAMETarget(records []dns.RR) (string, bool) {
	target := ""
	for _, record := range records {
		if cname, ok := record.(*dns.CNAME); ok {
			target = cname.Target
		}
	}
	return target, target != ""
}

// echFromRecords extracts the ECH config list from HTTPS records in an answer.
func echFromRecords(records []dns.RR) ([]byte, time.Duration) {
	for _, record := range records {
		https, ok := record.(*dns.HTTPS)
		if !ok {
			continue
		}
		for _, value := range https.Value {
			if ech, ok := value.(*dns.SVCBECHConfig); ok && len(ech.ECH) > 0 {
				return ech.ECH, time.Duration(https.Hdr.Ttl) * time.Second
			}
		}
	}
	return nil, 0
}

// Request describes one relay connection for ECH purposes.
type Request struct {
	// Host is the hostname being dialed.
	Host string
	// Insecure skips certificate verification for the TLS connection.
	Insecure bool
	// Mode is Auto or Off. An empty value is treated as Auto.
	Mode string
	// Pinned replaces discovery with this serialized ECHConfigList.
	Pinned []byte
	// Logger receives ECH discovery and handshake diagnostics.
	Logger zerolog.Logger
}

// Config builds the TLS configuration for a relay connection to req.Host.
// With ECH enabled and a config available, the ClientHello hides the relay
// hostname behind the ECH provider's public name. A server that rejects ECH
// ends the handshake with a *tls.ECHRejectionError; the dial layer decides
// whether to retry with the server's retry configs or without ECH.
func Config(ctx context.Context, req Request) *tls.Config {
	host := req.Host
	log := req.Logger
	config := &tls.Config{ServerName: host, InsecureSkipVerify: req.Insecure}
	if req.Mode == Off {
		return config
	}
	if net.ParseIP(host) != nil && len(req.Pinned) == 0 {
		// A connection to an IP literal carries no hostname, so there is
		// nothing for ECH to hide and no HTTPS record to look up. A pinned
		// config still applies, which is how tests drive the handshake against
		// a local server.
		return config
	}
	list := req.Pinned
	if list == nil {
		list = echConfigListFor(ctx, host, log)
	}
	if len(list) == 0 {
		return config
	}
	config.MinVersion = tls.VersionTLS13
	config.EncryptedClientHelloConfigList = list
	config.EncryptedClientHelloRejectionVerify = func(tls.ConnectionState) error {
		log.Warn().Str("host", host).Msg("Relay rejected Encrypted Client Hello; continuing with a plain ClientHello")
		return nil
	}
	config.VerifyConnection = func(state tls.ConnectionState) error {
		log.Debug().Str("host", host).Bool("ech_accepted", state.ECHAccepted).Msg("Relay TLS handshake finished")
		return nil
	}
	return config
}

// HandshakeFailed reports whether a dial error came from ECH negotiation or a
// malformed ECH config, in which case the caller should retry without ECH.
func HandshakeFailed(err error) bool {
	if err == nil {
		return false
	}
	text := strings.ToLower(err.Error())
	return strings.Contains(text, "ech") || strings.Contains(text, "encrypted client hello")
}

// Offered reports whether the TLS configuration carries an ECH config list.
func Offered(config *tls.Config) bool {
	return config != nil && len(config.EncryptedClientHelloConfigList) > 0
}

// ResetSuspected reports whether an error looks like a middlebox terminating
// the connection, which is what an SNI-based block produces.
func ResetSuspected(err error) bool {
	if err == nil {
		return false
	}
	text := strings.ToLower(err.Error())
	for _, marker := range []string{"connection reset", "forcibly closed", "broken pipe", "unexpected eof", "eof"} {
		if strings.Contains(text, marker) {
			return true
		}
	}
	return false
}
