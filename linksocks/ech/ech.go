// Package ech offers Encrypted Client Hello for relay connections.
//
// A client that offers ECH hides the relay hostname from the TLS ClientHello,
// which is what keeps the connection alive on networks that block specific
// hostnames by SNI. Discovery checks the operating system's DNS resolvers and
// globally operated DNS-over-HTTPS resolvers in parallel. A user can pin a
// config with --ech-config. Nothing is written to disk.
package ech

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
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

// echSystemLookup, systemDNSServers, and dohResolversForLookup are swapped in tests.
var (
	echSystemLookup       = lookupECHViaSystemDNSResult
	systemDNSServers      = configuredDNSServers
	dohResolversForLookup = configuredDoHResolvers
	maxCNAMEHops          = 8
	systemDNSBudget       = 2 * time.Second
	discoveryBudget       = 3 * time.Second
	dnsQueryTimeout       = 1500 * time.Millisecond
	maxDNSServers         = 6
	maxDoHResolvers       = 8
)

const maxDNSMessageSize = 65535

type dohResolver struct {
	name     string
	endpoint string
}

var defaultDoHResolvers = []dohResolver{
	{name: "cloudflare", endpoint: "https://cloudflare-dns.com/dns-query"},
	{name: "google", endpoint: "https://dns.google/dns-query"},
	{name: "quad9", endpoint: "https://dns.quad9.net/dns-query"},
}

var dohHTTPClient = &http.Client{
	Timeout: dnsQueryTimeout,
	CheckRedirect: func(request *http.Request, via []*http.Request) error {
		if request.URL.Scheme != "https" {
			return http.ErrUseLastResponse
		}
		if len(via) >= 3 {
			return errors.New("too many DoH redirects")
		}
		return nil
	},
}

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

// discovery records the ECH config and resolver that produced it.
type discovery struct {
	list   []byte
	source string
	ttl    time.Duration
	reason string
}

type lookupResult struct {
	list     []byte
	ttl      time.Duration
	answered bool
	reason   string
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
		log.Warn().Str("host", host).Str("reason", found.reason).Msg("No ECH config found for the relay host")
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

// discoverECHConfigList races the system resolver against a global pool of DoH
// resolvers. No country-specific resolver is preferred; the first valid ECH
// result wins and cancels the remaining lookups.
func discoverECHConfigList(ctx context.Context, host string, log zerolog.Logger) discovery {
	if entry, ok := cachedEntry(host); ok {
		return discovery{list: entry, source: "cache"}
	}

	type lookupSource struct {
		name string
		fn   func(context.Context, string) lookupResult
	}
	sources := []lookupSource{{
		name: "system-dns",
		fn: func(ctx context.Context, host string) lookupResult {
			return echSystemLookup(ctx, host)
		},
	}}
	for _, resolver := range dohResolversForLookup() {
		resolver := resolver
		sources = append(sources, lookupSource{
			name: "doh:" + resolver.name,
			fn: func(ctx context.Context, host string) lookupResult {
				return lookupECHViaDoHResult(ctx, host, resolver)
			},
		})
	}

	type sourceResult struct {
		source string
		result lookupResult
	}
	lookupCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	results := make(chan sourceResult, len(sources))
	for _, source := range sources {
		source := source
		go func() {
			results <- sourceResult{source: source.name, result: source.fn(lookupCtx, host)}
		}()
	}

	log.Debug().Str("host", host).Dur("budget", discoveryBudget).
		Str("doh_proxy", dohProxyDescription()).
		Strs("resolvers", func() []string {
			names := make([]string, 0, len(sources))
			for _, source := range sources {
				names = append(names, source.name)
			}
			return names
		}()).Msg("Starting ECH discovery")

	answeredAny := false
	completed := 0
	for remaining := len(sources); remaining > 0; remaining-- {
		select {
		case result := <-results:
			completed++
			answeredAny = answeredAny || result.result.answered
			if len(result.result.list) > 0 {
				cancel()
				log.Debug().Str("host", host).Str("resolver", result.source).
					Int("config_bytes", len(result.result.list)).Dur("ttl", result.result.ttl).
					Msg("ECH config discovered")
				return discovery{list: result.result.list, source: result.source, ttl: result.result.ttl}
			}
			log.Debug().Str("host", host).Str("resolver", result.source).
				Bool("dns_answered", result.result.answered).Str("reason", result.result.reason).
				Msg("ECH discovery source returned no config")
		case <-ctx.Done():
			cancel()
			drainTimer := time.NewTimer(250 * time.Millisecond)
			drainExpired := false
			for completed < len(sources) && !drainExpired {
				select {
				case result := <-results:
					completed++
					log.Debug().Str("host", host).Str("resolver", result.source).
						Bool("dns_answered", result.result.answered).Str("reason", result.result.reason).
						Msg("ECH discovery source returned no config")
				case <-drainTimer.C:
					drainExpired = true
				}
			}
			if !drainTimer.Stop() {
				select {
				case <-drainTimer.C:
				default:
				}
			}
			reason := fmt.Sprintf("discovery deadline exceeded after %s (%d/%d sources completed)", discoveryBudget, completed, len(sources))
			log.Warn().Str("host", host).Str("reason", reason).Msg("ECH discovery timed out")
			return discovery{reason: reason}
		}
	}

	reason := "all DNS sources completed without a valid ECH config"
	if answeredAny {
		reason = "DNS queries succeeded, but no resolver published a valid ECH config"
	}
	return discovery{reason: reason}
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

// lookupECHViaSystemDNS queries every configured resolver independently and
// follows each resolver's own CNAME and HTTPS AliasMode chain.
func lookupECHViaSystemDNS(ctx context.Context, host string) (list []byte, ttl time.Duration, answered bool) {
	result := lookupECHViaSystemDNSResult(ctx, host)
	return result.list, result.ttl, result.answered
}

func lookupECHViaSystemDNSResult(ctx context.Context, host string) lookupResult {
	servers := dnsServers()
	if len(servers) == 0 {
		return lookupResult{reason: "no DNS servers are configured on active network adapters"}
	}
	ctx, cancel := context.WithTimeout(ctx, systemDNSBudget)
	defer cancel()
	list, ttl, answered, paths := queryHTTPSName(ctx, servers, dns.Fqdn(host))
	result := lookupResult{list: list, ttl: ttl, answered: answered}
	if len(list) > 0 {
		return result
	}
	switch {
	case ctx.Err() != nil && len(paths) > 0:
		result.reason = ctx.Err().Error() + "; resolver paths: " + strings.Join(paths, "; ")
	case ctx.Err() != nil:
		result.reason = ctx.Err().Error()
	case len(paths) > 0:
		result.reason = "no valid ECH parameter found in system DNS responses: " + strings.Join(paths, "; ")
	case answered:
		result.reason = "system DNS returned HTTPS records without a valid ECH parameter"
	default:
		result.reason = fmt.Sprintf("system DNS query failed or timed out (servers: %s)", strings.Join(servers, ", "))
	}
	return result
}

// lookupECHViaDoH queries one DNS-over-HTTPS resolver for the host's HTTPS
// record and follows aliases within that resolver's DNS view.
func lookupECHViaDoH(ctx context.Context, host string, resolver dohResolver) (list []byte, ttl time.Duration, answered bool) {
	result := lookupECHViaDoHResult(ctx, host, resolver)
	return result.list, result.ttl, result.answered
}

func lookupECHViaDoHResult(ctx context.Context, host string, resolver dohResolver) lookupResult {
	var failures []string
	list, ttl, answered := lookupECHWithResolver(ctx, host, func(ctx context.Context, name string) ([]byte, time.Duration, bool, []string) {
		return queryHTTPSNameDoHWithObserver(ctx, resolver.endpoint, name, func(query string, err error) {
			failures = append(failures, fmt.Sprintf("%s: %v", query, err))
		})
	})
	result := lookupResult{list: list, ttl: ttl, answered: answered}
	if len(list) > 0 {
		return result
	}
	switch {
	case ctx.Err() != nil:
		result.reason = ctx.Err().Error()
	case len(failures) > 0:
		result.reason = fmt.Sprintf("%s (DoH proxy: %s)", strings.Join(failures, "; "), dohProxyDescription())
	case answered:
		result.reason = "DNS answered successfully, but HTTPS records contained no structurally valid ECH parameter"
	default:
		result.reason = "DoH resolver returned no successful DNS response"
	}
	return result
}

func lookupECHWithResolver(ctx context.Context, host string, query func(context.Context, string) ([]byte, time.Duration, bool, []string)) (list []byte, ttl time.Duration, answered bool) {
	if ctx.Err() != nil {
		return nil, 0, false
	}
	list, ttl, answered, _ = query(ctx, dns.Fqdn(host))
	return list, ttl, answered
}

func dnsServers() []string {
	servers := systemDNSServers()
	if len(servers) > maxDNSServers {
		servers = servers[:maxDNSServers]
	}
	return servers
}

func dohProxyDescription() string {
	request := &http.Request{URL: &url.URL{Scheme: "https", Host: "cloudflare-dns.com"}}
	proxyURL, err := http.ProxyFromEnvironment(request)
	if err != nil {
		return "invalid: " + err.Error()
	}
	if proxyURL == nil {
		return "direct"
	}
	return proxyURL.Scheme + "://" + proxyURL.Host
}

func configuredDoHResolvers() []dohResolver {
	resolvers := append([]dohResolver(nil), defaultDoHResolvers...)
	seen := make(map[string]bool, len(resolvers))
	for _, resolver := range resolvers {
		seen[resolver.endpoint] = true
	}
	for _, raw := range strings.Split(os.Getenv("LINKSOCKS_ECH_DOH"), ",") {
		endpoint := strings.TrimSpace(raw)
		if endpoint == "" {
			continue
		}
		parsed, err := url.Parse(endpoint)
		if err != nil || parsed.Scheme != "https" || parsed.Host == "" || parsed.User != nil || parsed.Fragment != "" {
			continue
		}
		endpoint = parsed.String()
		if seen[endpoint] {
			continue
		}
		seen[endpoint] = true
		resolvers = append(resolvers, dohResolver{name: parsed.Host, endpoint: endpoint})
		if len(resolvers) >= maxDoHResolvers {
			break
		}
	}
	return resolvers
}

// queryHTTPSName asks every configured DNS server for the host's HTTPS
// record. Each server follows its own alias chain so a stale resolver cannot
// hide a valid ECH record published in another resolver's view.
func queryHTTPSName(ctx context.Context, servers []string, host string) ([]byte, time.Duration, bool, []string) {
	if len(servers) == 0 {
		return nil, 0, false, nil
	}
	type serverResult struct {
		server   string
		list     []byte
		ttl      time.Duration
		answered bool
		targets  []string
		failures []string
	}
	lookupCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	results := make(chan serverResult, len(servers))
	for _, server := range servers {
		server := server
		go func() {
			var failures []string
			list, ttl, answered, targets := queryHTTPSNameWithObserver(lookupCtx, host, func(ctx context.Context, message *dns.Msg) (*dns.Msg, error) {
				return exchangeDNSServer(ctx, server, message)
			}, func(name string, err error) {
				failures = append(failures, fmt.Sprintf("%s: %v", name, err))
			})
			results <- serverResult{server: server, list: list, ttl: ttl, answered: answered, targets: targets, failures: failures}
		}()
	}
	answeredAny := false
	var paths []string
	for remaining := len(servers); remaining > 0; remaining-- {
		select {
		case result := <-results:
			answeredAny = answeredAny || result.answered
			path := result.server + " aliases=[" + strings.Join(result.targets, " -> ") + "]"
			if len(result.failures) > 0 {
				path += " errors=[" + strings.Join(result.failures, "; ") + "]"
			}
			if len(result.list) > 0 {
				cancel()
				return result.list, result.ttl, true, append(paths, path)
			}
			paths = append(paths, path)
		case <-ctx.Done():
			cancel()
			return nil, 0, answeredAny, paths
		}
	}
	return nil, 0, answeredAny, paths
}

func exchangeDNSServer(ctx context.Context, server string, message *dns.Msg) (*dns.Msg, error) {
	client := &dns.Client{Timeout: dnsQueryTimeout}
	reply, _, err := client.ExchangeContext(ctx, message, server)
	if reply != nil && reply.Truncated {
		tcpClient := &dns.Client{Net: "tcp", Timeout: dnsQueryTimeout}
		tcpReply, _, tcpErr := tcpClient.ExchangeContext(ctx, message, server)
		if tcpErr != nil {
			return nil, tcpErr
		}
		if tcpReply == nil || tcpReply.Truncated {
			return nil, errors.New("truncated DNS response over TCP")
		}
		if tcpReply.Rcode != dns.RcodeSuccess {
			return nil, fmt.Errorf("DNS response code %s", dns.RcodeToString[tcpReply.Rcode])
		}
		return tcpReply, nil
	}
	if err != nil {
		return nil, err
	}
	if reply == nil {
		return nil, errors.New("DNS exchange returned an empty response")
	}
	if reply.Rcode != dns.RcodeSuccess {
		return nil, fmt.Errorf("DNS response code %s", dns.RcodeToString[reply.Rcode])
	}
	return reply, nil
}
func queryHTTPSNameDoH(ctx context.Context, endpoint, host string) ([]byte, time.Duration, bool, []string) {
	return queryHTTPSNameDoHWithObserver(ctx, endpoint, host, nil)
}

func queryHTTPSNameDoHWithObserver(ctx context.Context, endpoint, host string, onError func(string, error)) ([]byte, time.Duration, bool, []string) {
	return queryHTTPSNameWithObserver(ctx, host, func(ctx context.Context, message *dns.Msg) (*dns.Msg, error) {
		return exchangeDoH(ctx, endpoint, message)
	}, onError)
}

func queryHTTPSNameWith(ctx context.Context, host string, exchange func(context.Context, *dns.Msg) (*dns.Msg, error)) ([]byte, time.Duration, bool, []string) {
	return queryHTTPSNameWithObserver(ctx, host, exchange, nil)
}

func queryHTTPSNameWithObserver(ctx context.Context, host string, exchange func(context.Context, *dns.Msg) (*dns.Msg, error), onError func(string, error)) ([]byte, time.Duration, bool, []string) {
	answered := false
	var targets []string
	var chainTTL time.Duration
	hasChainTTL := false
	name := dns.Fqdn(host)
	for hop := 0; hop < maxCNAMEHops; hop++ {
		if ctx.Err() != nil {
			if onError != nil {
				onError(name, ctx.Err())
			}
			return nil, 0, answered, targets
		}
		message := new(dns.Msg)
		message.SetQuestion(name, dns.TypeHTTPS)
		response, err := exchange(ctx, message)
		if err == nil && response == nil {
			err = errors.New("DNS exchange returned an empty response")
		}
		if err == nil && response.Rcode != dns.RcodeSuccess {
			err = fmt.Errorf("DNS response code %s", dns.RcodeToString[response.Rcode])
		}
		if err != nil {
			if onError != nil {
				onError(name, err)
			}
			return nil, 0, answered, targets
		}
		answered = true
		targets = append(targets, cnameTargets(response.Answer)...)
		targets = append(targets, httpsAliasTargets(response.Answer)...)
		if ttl, ok := minimumRecordTTL(response.Answer); ok && (!hasChainTTL || ttl < chainTTL) {
			chainTTL = ttl
			hasChainTTL = true
		}
		if list, ttl := echFromRecords(response.Answer); len(list) > 0 {
			if hasChainTTL && (ttl <= 0 || chainTTL < ttl) {
				ttl = chainTTL
			}
			return list, ttl, true, targets
		}
		next, ok := lastCNAMETarget(response.Answer)
		if !ok {
			next, ok = lastHTTPSAliasTarget(response.Answer)
		}
		if !ok {
			return nil, 0, answered, targets
		}
		name = dns.Fqdn(next)
	}
	return nil, 0, answered, targets
}

func exchangeDoH(ctx context.Context, endpoint string, message *dns.Msg) (*dns.Msg, error) {
	payload, err := message.Pack()
	if err != nil {
		return nil, fmt.Errorf("encode DoH query: %w", err)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("create DoH request: %w", err)
	}
	request.Header.Set("Accept", "application/dns-message")
	request.Header.Set("Content-Type", "application/dns-message")
	response, err := dohHTTPClient.Do(request)
	if err != nil {
		return nil, fmt.Errorf("DoH request to %s: %w", endpoint, err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("DoH request to %s returned HTTP %d", endpoint, response.StatusCode)
	}
	contentType := strings.ToLower(strings.TrimSpace(strings.Split(response.Header.Get("Content-Type"), ";")[0]))
	if contentType != "" && contentType != "application/dns-message" {
		return nil, fmt.Errorf("DoH request to %s returned content type %q", endpoint, contentType)
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, maxDNSMessageSize+1))
	if err != nil {
		return nil, fmt.Errorf("read DoH response from %s: %w", endpoint, err)
	}
	if len(body) == 0 || len(body) > maxDNSMessageSize {
		return nil, fmt.Errorf("DoH response from %s has invalid size %d", endpoint, len(body))
	}
	reply := new(dns.Msg)
	if err := reply.Unpack(body); err != nil {
		return nil, fmt.Errorf("decode DoH response from %s: %w", endpoint, err)
	}
	questionMatches := len(reply.Question) == 1 && len(message.Question) == 1 &&
		strings.EqualFold(reply.Question[0].Name, message.Question[0].Name) &&
		reply.Question[0].Qtype == message.Question[0].Qtype &&
		reply.Question[0].Qclass == message.Question[0].Qclass
	if reply.Id != message.Id || !reply.Response || !questionMatches {
		return nil, fmt.Errorf("DoH response from %s does not match the query", endpoint)
	}
	return reply, nil
}

func minimumRecordTTL(records []dns.RR) (time.Duration, bool) {
	var ttl uint32
	found := false
	for _, record := range records {
		switch rr := record.(type) {
		case *dns.CNAME:
			if !found || rr.Hdr.Ttl < ttl {
				ttl = rr.Hdr.Ttl
				found = true
			}
		case *dns.HTTPS:
			if !found || rr.Hdr.Ttl < ttl {
				ttl = rr.Hdr.Ttl
				found = true
			}
		}
	}
	if !found {
		return 0, false
	}
	return time.Duration(ttl) * time.Second, true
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

func httpsAliasTargets(records []dns.RR) []string {
	var targets []string
	for _, record := range records {
		https, ok := record.(*dns.HTTPS)
		if ok && https.Priority == 0 && https.Target != "." {
			targets = append(targets, https.Target)
		}
	}
	return targets
}

func lastHTTPSAliasTarget(records []dns.RR) (string, bool) {
	target := ""
	for _, record := range records {
		https, ok := record.(*dns.HTTPS)
		if ok && https.Priority == 0 && https.Target != "." {
			target = https.Target
		}
	}
	return target, target != ""
}

func validECHConfigList(list []byte) bool {
	if len(list) < 6 {
		return false
	}
	listLength := int(list[0])<<8 | int(list[1])
	if listLength != len(list)-2 {
		return false
	}
	for offset := 2; offset < len(list); {
		if len(list)-offset < 4 {
			return false
		}
		configLength := int(list[offset+2])<<8 | int(list[offset+3])
		offset += 4
		if configLength == 0 || configLength > len(list)-offset {
			return false
		}
		offset += configLength
	}
	return true
}

// echFromRecords extracts the ECH config list from HTTPS records in an answer.
func echFromRecords(records []dns.RR) ([]byte, time.Duration) {
	for _, record := range records {
		https, ok := record.(*dns.HTTPS)
		if !ok {
			continue
		}
		for _, value := range https.Value {
			if ech, ok := value.(*dns.SVCBECHConfig); ok && validECHConfigList(ech.ECH) {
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
	var rejection *tls.ECHRejectionError
	if errors.As(err, &rejection) {
		return true
	}
	for cause := err; cause != nil; cause = errors.Unwrap(cause) {
		message := strings.ToLower(cause.Error())
		if strings.HasPrefix(message, "tls: ") &&
			(strings.Contains(message, "echconfig") ||
				strings.Contains(message, "encryptedclienthelloconfiglist") ||
				strings.Contains(message, "encrypted client hello") ||
				strings.Contains(message, "encrypted_client_hello") ||
				strings.HasSuffix(message, " for ech")) {
			return true
		}
	}
	return false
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
