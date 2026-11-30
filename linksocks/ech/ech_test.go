package ech

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/linksocks/linksocks/internal/echtest"
	"github.com/miekg/dns"
	"github.com/rs/zerolog"
)

// cloudflareECHConfig is a real ech parameter published by the public relay's
// zone (cdn.team1.cc.cd), captured from its HTTPS record.
const cloudflareECHConfig = "AEX+DQBBhgAgACApicgSg55B7bwTgKQhGqzHNCmwYJY3zl7OGJ6OeRmHIAAEAAEAAQASY2xvdWRmbGFyZS1lY2guY29tAAA="

func resetECHState(t *testing.T) {
	t.Helper()
	echCacheMu.Lock()
	previousCache := echCache
	echCache = map[string]cacheEntry{}
	echCacheMu.Unlock()
	t.Cleanup(func() {
		echCacheMu.Lock()
		echCache = previousCache
		echCacheMu.Unlock()
	})
}

func TestParseMode(t *testing.T) {
	cases := map[string]string{
		"":         Auto,
		"auto":     Auto,
		"AUTO":     Auto,
		"off":      Off,
		"none":     Off,
		"disabled": Off,
	}
	for input, want := range cases {
		got, err := ParseMode(input)
		if err != nil || got != want {
			t.Errorf("ParseMode(%q) = %q, %v; want %q", input, got, err, want)
		}
	}
	if _, err := ParseMode("sometimes"); err == nil {
		t.Fatal("ParseMode accepted an invalid value")
	}
}

func TestParseConfigList(t *testing.T) {
	raw, err := base64.StdEncoding.DecodeString(cloudflareECHConfig)
	if err != nil {
		t.Fatal(err)
	}
	for name, input := range map[string]string{
		"std":     cloudflareECHConfig,
		"raw-url": base64.RawURLEncoding.EncodeToString(raw),
		"padded":  "  " + cloudflareECHConfig + "\n",
	} {
		list, err := ParseConfigList(input)
		if err != nil || string(list) != string(raw) {
			t.Fatalf("%s: ParseConfigList returned %d bytes, err=%v", name, len(list), err)
		}
	}

	path := filepath.Join(t.TempDir(), "ech.txt")
	if err := os.WriteFile(path, []byte(cloudflareECHConfig+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if list, err := ParseConfigList("@" + path); err != nil || string(list) != string(raw) {
		t.Fatalf("file form: %d bytes, err=%v", len(list), err)
	}
	if _, err := ParseConfigList("not-base64!!!"); err == nil {
		t.Fatal("ParseConfigList accepted garbage")
	}
	if empty, err := ParseConfigList("  "); err != nil || empty != nil {
		t.Fatalf("empty input: %v, %v", empty, err)
	}
}

func TestValidECHConfigList(t *testing.T) {
	valid, err := base64.StdEncoding.DecodeString(cloudflareECHConfig)
	if err != nil {
		t.Fatal(err)
	}
	if !validECHConfigList(valid) {
		t.Fatal("valid ECHConfigList was rejected")
	}
	for _, invalid := range [][]byte{
		nil,
		{0, 0},
		{0, 4, 0xfe, 0x0d, 0, 0},
		{0, 5, 0xfe, 0x0d, 0, 2, 0x01},
	} {
		if validECHConfigList(invalid) {
			t.Errorf("invalid ECHConfigList %x was accepted", invalid)
		}
	}
}

func TestECHFromRecords(t *testing.T) {
	raw, err := base64.StdEncoding.DecodeString(cloudflareECHConfig)
	if err != nil {
		t.Fatal(err)
	}
	record, err := dns.NewRR(`edge.example.net. 120 IN HTTPS 1 . alpn="h2" ech="` + cloudflareECHConfig + `"`)
	if err != nil {
		t.Fatal(err)
	}
	list, ttl := echFromRecords([]dns.RR{record})
	if string(list) != string(raw) {
		t.Fatalf("echFromRecords returned %d bytes, want %d", len(list), len(raw))
	}
	if ttl != 120*time.Second {
		t.Fatalf("ttl = %v, want 2m", ttl)
	}
}

// A local resolver returns a CNAME chain in separate answers, so discovery
// must follow the chain to find the terminal HTTPS record.
func startChainResolver(t *testing.T, echConfig string) string {
	t.Helper()
	packetConn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := &dns.Server{PacketConn: packetConn, Handler: dns.HandlerFunc(func(w dns.ResponseWriter, r *dns.Msg) {
		reply := new(dns.Msg)
		reply.SetReply(r)
		name := r.Question[0].Name
		switch name {
		case "relay.example.com.":
			reply.Answer = []dns.RR{&dns.CNAME{Hdr: dns.RR_Header{Name: name, Rrtype: dns.TypeCNAME, Ttl: 42}, Target: "edge.example.net."}}
		case "edge.example.net.":
			record, err := dns.NewRR(`edge.example.net. 60 IN HTTPS 1 . alpn="h2" ech="` + echConfig + `"`)
			if err == nil {
				reply.Answer = []dns.RR{record}
			}
		default:
			reply.Rcode = dns.RcodeNameError
		}
		_ = w.WriteMsg(reply)
	})}
	go func() { _ = server.ActivateAndServe() }()
	t.Cleanup(func() { _ = server.Shutdown() })
	return packetConn.LocalAddr().String()
}

func startResolverWithECHChain(t *testing.T, target, echConfig string) string {
	t.Helper()
	packetConn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := &dns.Server{PacketConn: packetConn, Handler: dns.HandlerFunc(func(w dns.ResponseWriter, r *dns.Msg) {
		reply := new(dns.Msg)
		reply.SetReply(r)
		name := r.Question[0].Name
		switch name {
		case "relay.example.com.":
			reply.Answer = []dns.RR{&dns.CNAME{Hdr: dns.RR_Header{Name: name, Rrtype: dns.TypeCNAME, Ttl: 42}, Target: dns.Fqdn(target)}}
		case dns.Fqdn(target):
			var recordText string
			if echConfig == "" {
				recordText = target + ` 60 IN HTTPS 1 . alpn="h2"`
			} else {
				recordText = target + ` 60 IN HTTPS 1 . alpn="h2" ech="` + echConfig + `"`
			}
			record, err := dns.NewRR(recordText)
			if err == nil {
				reply.Answer = []dns.RR{record}
			}
		default:
			reply.Rcode = dns.RcodeNameError
		}
		_ = w.WriteMsg(reply)
	})}
	go func() { _ = server.ActivateAndServe() }()
	t.Cleanup(func() { _ = server.Shutdown() })
	return packetConn.LocalAddr().String()
}

func startDoHResolver(t *testing.T, echConfig string) *httptest.Server {
	return startDoHResolverWithAlias(t, echConfig, false)
}

func startDoHResolverWithAlias(t *testing.T, echConfig string, aliasMode bool) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		payload, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "invalid request body", http.StatusBadRequest)
			return
		}
		query := new(dns.Msg)
		if err := query.Unpack(payload); err != nil || len(query.Question) != 1 {
			http.Error(w, "invalid DNS message", http.StatusBadRequest)
			return
		}
		reply := new(dns.Msg)
		reply.SetReply(query)
		switch query.Question[0].Name {
		case "relay.example.com.":
			if aliasMode {
				record, err := dns.NewRR("relay.example.com. 42 IN HTTPS 0 edge.example.net.")
				if err != nil {
					http.Error(w, "invalid alias record", http.StatusInternalServerError)
					return
				}
				reply.Answer = []dns.RR{record}
			} else {
				reply.Answer = []dns.RR{&dns.CNAME{
					Hdr:    dns.RR_Header{Name: "relay.example.com.", Rrtype: dns.TypeCNAME, Ttl: 42},
					Target: "edge.example.net.",
				}}
			}
		case "edge.example.net.":
			record, err := dns.NewRR(`edge.example.net. 60 IN HTTPS 1 . alpn="h2" ech="` + echConfig + `"`)
			if err != nil {
				http.Error(w, "invalid test record", http.StatusInternalServerError)
				return
			}
			reply.Answer = []dns.RR{record}
		default:
			reply.Rcode = dns.RcodeNameError
		}
		body, err := reply.Pack()
		if err != nil {
			http.Error(w, "failed to encode DNS response", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/dns-message")
		_, _ = w.Write(body)
	}))
}

func stubDNSServers(t *testing.T, servers []string) {
	t.Helper()
	previous := systemDNSServers
	systemDNSServers = func() []string { return servers }
	t.Cleanup(func() { systemDNSServers = previous })
}

func TestSystemDNSFollowsCNAMEChain(t *testing.T) {
	resetECHState(t)
	raw, err := base64.StdEncoding.DecodeString(cloudflareECHConfig)
	if err != nil {
		t.Fatal(err)
	}
	address := startChainResolver(t, base64.StdEncoding.EncodeToString(raw))
	stubDNSServers(t, []string{address})

	list, _, answered := lookupECHViaSystemDNS(context.Background(), "relay.example.com")
	if !answered {
		t.Fatal("the walk reported no answer")
	}
	if string(list) != string(raw) {
		t.Fatalf("followed chain returned %d bytes, want %d", len(list), len(raw))
	}
}

func TestSystemDNSTriesOtherResolversWhenFirstHasNoECH(t *testing.T) {
	raw, err := base64.StdEncoding.DecodeString(cloudflareECHConfig)
	if err != nil {
		t.Fatal(err)
	}
	staleResolver := startResolverWithECHChain(t, "stale.example.net.", "")
	currentResolver := startResolverWithECHChain(t, "edge.example.net.", cloudflareECHConfig)

	list, _, answered, paths := queryHTTPSName(context.Background(), []string{staleResolver, currentResolver}, "relay.example.com")
	if !answered {
		t.Fatal("the DNS walk reported no answer")
	}
	if string(list) != string(raw) {
		t.Fatalf("resolver fallback returned %d bytes, want %d; paths=%v", len(list), len(raw), paths)
	}
}

func TestSystemDNSRetriesTruncatedAnswerOverTCP(t *testing.T) {
	var packetConn net.PacketConn
	var listener net.Listener
	var err error
	for attempt := 0; attempt < 10; attempt++ {
		packetConn, err = net.ListenPacket("udp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		listener, err = net.Listen("tcp", packetConn.LocalAddr().String())
		if err == nil {
			break
		}
		packetConn.Close()
	}
	if err != nil {
		t.Fatal(err)
	}
	udp := &dns.Server{PacketConn: packetConn, Handler: dns.HandlerFunc(func(w dns.ResponseWriter, req *dns.Msg) {
		reply := new(dns.Msg)
		reply.SetReply(req)
		reply.Truncated = true
		_ = w.WriteMsg(reply)
	})}
	tcp := &dns.Server{Listener: listener, Handler: dns.HandlerFunc(func(w dns.ResponseWriter, req *dns.Msg) {
		reply := new(dns.Msg)
		reply.SetReply(req)
		record, err := dns.NewRR(`relay.example.com. 60 IN HTTPS 1 . ech="` + cloudflareECHConfig + `"`)
		if err == nil {
			reply.Answer = []dns.RR{record}
		}
		_ = w.WriteMsg(reply)
	})}
	go func() { _ = udp.ActivateAndServe() }()
	go func() { _ = tcp.ActivateAndServe() }()
	t.Cleanup(func() { _ = udp.Shutdown(); _ = tcp.Shutdown() })

	list, _, answered, _ := queryHTTPSName(context.Background(), []string{packetConn.LocalAddr().String()}, "relay.example.com.")
	want, err := base64.StdEncoding.DecodeString(cloudflareECHConfig)
	if err != nil {
		t.Fatal(err)
	}
	if !answered || string(list) != string(want) {
		t.Fatalf("truncated response: answered=%v, config bytes=%d, want %d", answered, len(list), len(want))
	}
}

func TestDNSServersUsesOnlyOperatingSystemResolvers(t *testing.T) {
	want := []string{"192.0.2.53:53", "2001:db8::53:53"}
	stubDNSServers(t, want)
	if got := dnsServers(); !reflect.DeepEqual(got, want) {
		t.Fatalf("dnsServers = %v, want system resolver list %v", got, want)
	}

	stubDNSServers(t, nil)
	if got := dnsServers(); len(got) != 0 {
		t.Fatalf("dnsServers = %v, want no implicit public resolver", got)
	}
}

func TestDefaultDoHResolversAreGlobal(t *testing.T) {
	t.Setenv("LINKSOCKS_ECH_DOH", "")
	resolvers := configuredDoHResolvers()
	want := []string{"cloudflare", "google", "quad9"}
	if len(resolvers) != len(want) {
		t.Fatalf("default DoH resolver count = %d, want %d", len(resolvers), len(want))
	}
	for i, name := range want {
		if resolvers[i].name != name {
			t.Errorf("resolver %d = %q, want %q", i, resolvers[i].name, name)
		}
	}
	for _, resolver := range resolvers {
		switch resolver.endpoint {
		case "https://dns.alidns.com/dns-query", "https://doh.pub/dns-query", "https://doh.360.cn/dns-query":
			t.Fatalf("regional resolver %q must not be in the global defaults", resolver.endpoint)
		}
	}
}

func TestConfiguredDoHResolversAppendsCustomEndpoints(t *testing.T) {
	t.Setenv("LINKSOCKS_ECH_DOH", "https://resolver.example/dns-query,not-a-url")
	resolvers := configuredDoHResolvers()
	if len(resolvers) != len(defaultDoHResolvers)+1 {
		t.Fatalf("configured DoH resolver count = %d, want %d", len(resolvers), len(defaultDoHResolvers)+1)
	}
	if got := resolvers[len(resolvers)-1].endpoint; got != "https://resolver.example/dns-query" {
		t.Fatalf("custom resolver = %q", got)
	}
}

func TestDoHDiscoveryFollowsCNAMEChainAndUsesMinimumTTL(t *testing.T) {
	configList, err := base64.StdEncoding.DecodeString(cloudflareECHConfig)
	if err != nil {
		t.Fatal(err)
	}
	server := startDoHResolver(t, cloudflareECHConfig)
	defer server.Close()

	list, ttl, answered := lookupECHViaDoH(context.Background(), "relay.example.com", dohResolver{
		name:     "test",
		endpoint: server.URL,
	})
	if !answered || string(list) != string(configList) {
		t.Fatalf("DoH lookup: answered=%v config_bytes=%d, want %d", answered, len(list), len(configList))
	}
	if ttl != 42*time.Second {
		t.Fatalf("DoH chain TTL = %v, want 42s", ttl)
	}
}

func TestDoHDiscoveryFollowsHTTPSAliasMode(t *testing.T) {
	configList, err := base64.StdEncoding.DecodeString(cloudflareECHConfig)
	if err != nil {
		t.Fatal(err)
	}
	server := startDoHResolverWithAlias(t, cloudflareECHConfig, true)
	defer server.Close()

	list, ttl, answered := lookupECHViaDoH(context.Background(), "relay.example.com", dohResolver{
		name:     "test",
		endpoint: server.URL,
	})
	if !answered || string(list) != string(configList) {
		t.Fatalf("DoH alias lookup: answered=%v config_bytes=%d, want %d", answered, len(list), len(configList))
	}
	if ttl != 42*time.Second {
		t.Fatalf("DoH alias TTL = %v, want 42s", ttl)
	}
}

func TestDoHDiscoveryReportsHTTPFailures(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "resolver unavailable", http.StatusServiceUnavailable)
	}))
	defer server.Close()

	result := lookupECHViaDoHResult(context.Background(), "relay.example.com", dohResolver{
		name:     "unavailable",
		endpoint: server.URL,
	})
	if result.reason == "" || !strings.Contains(result.reason, "HTTP 503") {
		t.Fatalf("DoH failure reason = %q, want HTTP 503 detail", result.reason)
	}
}

func TestDiscoveryUsesGlobalDoHWhenSystemDNSHasNoECH(t *testing.T) {
	resetECHState(t)
	restoreSystemLookup(t, func(context.Context, string) lookupResult {
		return lookupResult{answered: true}
	})
	server := startDoHResolver(t, cloudflareECHConfig)
	defer server.Close()
	restoreDoHResolvers(t, []dohResolver{{name: "test", endpoint: server.URL}})

	found := discoverECHConfigList(context.Background(), "relay.example.com", zerolog.Nop())
	if found.source != "doh:test" || len(found.list) == 0 {
		t.Fatalf("discovery source=%q config_bytes=%d", found.source, len(found.list))
	}
}

func TestDiscoveryRunsDoHAlongsideSystemDNS(t *testing.T) {
	resetECHState(t)
	systemStarted := make(chan struct{})
	systemCanceled := make(chan struct{})
	restoreSystemLookup(t, func(ctx context.Context, _ string) lookupResult {
		close(systemStarted)
		<-ctx.Done()
		close(systemCanceled)
		return lookupResult{}
	})
	server := startDoHResolver(t, cloudflareECHConfig)
	defer server.Close()
	restoreDoHResolvers(t, []dohResolver{{name: "test", endpoint: server.URL}})

	found := discoverECHConfigList(context.Background(), "relay.example.com", zerolog.Nop())
	if found.source != "doh:test" || len(found.list) == 0 {
		t.Fatalf("discovery source=%q config_bytes=%d", found.source, len(found.list))
	}
	select {
	case <-systemStarted:
	case <-time.After(time.Second):
		t.Fatal("system DNS lookup did not start")
	}
	select {
	case <-systemCanceled:
	case <-time.After(time.Second):
		t.Fatal("system DNS lookup was not canceled after DoH succeeded")
	}
}

func TestLastCNAMETarget(t *testing.T) {
	records := []dns.RR{
		&dns.CNAME{Hdr: dns.RR_Header{Name: "a.", Rrtype: dns.TypeCNAME}, Target: "b."},
		&dns.CNAME{Hdr: dns.RR_Header{Name: "b.", Rrtype: dns.TypeCNAME}, Target: "c."},
	}
	if target, ok := lastCNAMETarget(records); !ok || target != "c." {
		t.Fatalf("lastCNAMETarget = %q, %v", target, ok)
	}
	if _, ok := lastCNAMETarget(nil); ok {
		t.Fatal("lastCNAMETarget found a target in an empty answer")
	}
}

func TestDiscoveryCachesPerHost(t *testing.T) {
	resetECHState(t)
	configList, _, err := echtest.ConfigAndKey("ech.test")
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	restoreSystemLookup(t, func(context.Context, string) lookupResult {
		calls++
		return lookupResult{list: configList, ttl: time.Minute, answered: true}
	})

	for i := 0; i < 3; i++ {
		if list := echConfigListFor(context.Background(), "relay.example.com", zerolog.Nop()); string(list) != string(configList) {
			t.Fatalf("call %d returned %d bytes", i, len(list))
		}
	}
	if calls != 1 {
		t.Fatalf("lookup ran %d times, want once", calls)
	}
}

func TestDiscoveryDoesNotReuseConfigAcrossHosts(t *testing.T) {
	resetECHState(t)
	configList, _, err := echtest.ConfigAndKey("ech.test")
	if err != nil {
		t.Fatal(err)
	}
	restoreSystemLookup(t, func(_ context.Context, host string) lookupResult {
		if host == "with-ech.example.com" {
			return lookupResult{list: configList, ttl: time.Minute, answered: true}
		}
		return lookupResult{answered: true}
	})

	if got := echConfigListFor(context.Background(), "with-ech.example.com", zerolog.Nop()); string(got) != string(configList) {
		t.Fatalf("first host returned %d bytes, want %d", len(got), len(configList))
	}
	if got := echConfigListFor(context.Background(), "without-ech.example.com", zerolog.Nop()); len(got) != 0 {
		t.Fatalf("second host inherited %d bytes from another host", len(got))
	}
}

func TestConfigOffSkipsLookup(t *testing.T) {
	resetECHState(t)
	called := false
	restoreSystemLookup(t, func(context.Context, string) lookupResult {
		called = true
		return lookupResult{}
	})
	cfg := Config(context.Background(), Request{Host: "example.com", Mode: Off, Logger: zerolog.Nop()})
	if called {
		t.Fatal("Config looked up an ECH config with ECH off")
	}
	if Offered(cfg) || cfg.MinVersion != 0 {
		t.Fatal("Config changed TLS settings with ECH off")
	}
}

func TestConfigUsesPinnedList(t *testing.T) {
	resetECHState(t)
	configList, _, err := echtest.ConfigAndKey("ech.test")
	if err != nil {
		t.Fatal(err)
	}
	restoreSystemLookup(t, func(context.Context, string) lookupResult {
		t.Fatal("discovery ran although a config was pinned")
		return lookupResult{}
	})
	cfg := Config(context.Background(), Request{Host: "example.com", Mode: Auto, Pinned: configList, Logger: zerolog.Nop()})
	if !Offered(cfg) || cfg.MinVersion != tls.VersionTLS13 {
		t.Fatal("pinned config was not applied")
	}
}

func TestECHHandshakeAgainstLocalServer(t *testing.T) {
	resetECHState(t)
	const publicName = "ech.test"
	configList, key, err := echtest.ConfigAndKey(publicName)
	if err != nil {
		t.Fatal(err)
	}

	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("ok"))
	}))
	server.TLS = &tls.Config{
		GetEncryptedClientHelloKeys: func(*tls.ClientHelloInfo) ([]tls.EncryptedClientHelloKey, error) {
			return []tls.EncryptedClientHelloKey{key}, nil
		},
	}
	server.StartTLS()
	defer server.Close()

	cfg := Config(context.Background(), Request{Host: "127.0.0.1", Insecure: true, Mode: Auto, Pinned: configList, Logger: zerolog.Nop()})
	conn, err := tls.Dial("tcp", server.Listener.Addr().String(), cfg)
	if err != nil {
		t.Fatalf("ECH handshake failed: %v", err)
	}
	defer conn.Close()
	if !conn.ConnectionState().ECHAccepted {
		t.Fatal("ECH was offered but not accepted")
	}
}

// A server that does not support ECH rejects the offer; Go reports that as a
// *tls.ECHRejectionError so the caller can retry without ECH.
func TestECHRejectionIsReported(t *testing.T) {
	resetECHState(t)
	configList, _, err := echtest.ConfigAndKey("example.com")
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("ok"))
	}))
	defer server.Close()

	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	cfg := Config(context.Background(), Request{Host: "127.0.0.1", Mode: Auto, Pinned: configList, Logger: zerolog.Nop()})
	cfg.RootCAs = roots
	conn, err := tls.Dial("tcp", server.Listener.Addr().String(), cfg)
	if conn != nil {
		conn.Close()
	}
	var rejection *tls.ECHRejectionError
	if !errors.As(err, &rejection) {
		t.Fatalf("handshake error = %v, want *tls.ECHRejectionError", err)
	}
}

func TestECHRejectionRejectsUntrustedProviderCertificate(t *testing.T) {
	resetECHState(t)
	configList, _, err := echtest.ConfigAndKey("example.com")
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("ok"))
	}))
	defer server.Close()

	cfg := Config(context.Background(), Request{Host: "127.0.0.1", Mode: Auto, Pinned: configList, Logger: zerolog.Nop()})
	conn, err := tls.Dial("tcp", server.Listener.Addr().String(), cfg)
	if conn != nil {
		conn.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "certificate signed by unknown authority") {
		t.Fatalf("handshake error = %v, want an untrusted ECH provider certificate error", err)
	}
	var rejection *tls.ECHRejectionError
	if errors.As(err, &rejection) {
		t.Fatalf("untrusted provider certificate was accepted as an ECH rejection: %v", err)
	}
}

func TestHandshakeFailedMatchesECHErrors(t *testing.T) {
	if !HandshakeFailed(echoErr("tls: malformed ECHConfigList")) {
		t.Fatal("HandshakeFailed missed an ECH error")
	}
	if HandshakeFailed(echoErr("dial tcp: connection refused")) {
		t.Fatal("HandshakeFailed matched an unrelated error")
	}
	for _, message := range []string{
		"tls: server did not echo the legacy session ID",
		"tls: failed to verify certificate: x509: certificate is valid for other.example, not cloudflare-ech.com",
		"Get https://relay.tech/info: context deadline exceeded",
	} {
		if HandshakeFailed(echoErr(message)) {
			t.Fatalf("HandshakeFailed matched unrelated error %q", message)
		}
	}
	if HandshakeFailed(nil) {
		t.Fatal("HandshakeFailed(nil) = true")
	}
}

func TestResetSuspected(t *testing.T) {
	if !ResetSuspected(echoErr("read tcp 10.0.0.1:443: read: connection reset by peer")) {
		t.Fatal("ResetSuspected missed a reset")
	}
	if !ResetSuspected(echoErr("An existing connection was forcibly closed by the remote host")) {
		t.Fatal("ResetSuspected missed a Windows reset message")
	}
	if ResetSuspected(echoErr("context deadline exceeded")) {
		t.Fatal("ResetSuspected matched a timeout")
	}
}

type echoErr string

func (e echoErr) Error() string { return string(e) }

func restoreSystemLookup(t *testing.T, lookup func(context.Context, string) lookupResult) {
	t.Helper()
	previous := echSystemLookup
	previousResolvers := dohResolversForLookup
	echSystemLookup = lookup
	dohResolversForLookup = func() []dohResolver { return nil }
	t.Cleanup(func() {
		echSystemLookup = previous
		dohResolversForLookup = previousResolvers
	})
}

func restoreDoHResolvers(t *testing.T, resolvers []dohResolver) {
	t.Helper()
	previous := dohResolversForLookup
	dohResolversForLookup = func() []dohResolver { return append([]dohResolver(nil), resolvers...) }
	t.Cleanup(func() { dohResolversForLookup = previous })
}

// A connection to an IP literal must not run the discovery walk: it would
// spend the whole budget on a name that cannot carry an HTTPS record.
func TestConfigSkipsDiscoveryForIPLiterals(t *testing.T) {
	resetECHState(t)
	restoreSystemLookup(t, func(context.Context, string) lookupResult {
		t.Fatal("discovery ran for an IP literal")
		return lookupResult{}
	})
	cfg := Config(context.Background(), Request{Host: "203.0.113.7", Mode: Auto, Logger: zerolog.Nop()})
	if Offered(cfg) || cfg.MinVersion != 0 {
		t.Fatal("an IP literal received ECH settings")
	}
	if cfg.ServerName != "203.0.113.7" {
		t.Fatalf("ServerName = %q", cfg.ServerName)
	}
}

// A stalled system DNS query stays inside the discovery budget.
func TestDiscoveryRespectsBudget(t *testing.T) {
	resetECHState(t)
	restoreSystemLookup(t, func(ctx context.Context, _ string) lookupResult {
		<-ctx.Done()
		return lookupResult{}
	})

	started := time.Now()
	list := echConfigListFor(context.Background(), "no-config.example", zerolog.Nop())
	elapsed := time.Since(started)
	if len(list) != 0 {
		t.Fatalf("discovery returned %d bytes from a black hole", len(list))
	}
	if elapsed > discoveryBudget+2*time.Second {
		t.Fatalf("discovery took %v, want it bounded by %v", elapsed, discoveryBudget)
	}
}
