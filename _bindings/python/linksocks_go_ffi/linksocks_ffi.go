package main

/*
#include <stdint.h>
#include <stdlib.h>

typedef struct linksocks_buf {
    uint8_t* data;
    int64_t len;
} linksocks_buf;
*/
import "C"

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"
	"unsafe"

	"github.com/google/uuid"
	linksocks "github.com/linksocks/linksocks/linksocks"
)

func writeBuf(out *C.linksocks_buf, b []byte) *C.char {
	if out == nil {
		return errStr(errors.New("out is nil"))
	}
	if len(b) == 0 {
		out.data = nil
		out.len = 0
		return nil
	}
	ptr := C.malloc(C.size_t(len(b)))
	if ptr == nil {
		return errStr(errors.New("malloc failed"))
	}
	buf := unsafe.Slice((*byte)(ptr), len(b))
	copy(buf, b)
	out.data = (*C.uint8_t)(ptr)
	out.len = C.int64_t(len(b))
	return nil
}

type handle uint64

var (
	mu         sync.RWMutex
	nextHandle handle = 1

	serverHandles = map[handle]*linksocks.LinkSocksServer{}
	clientHandles = map[handle]*linksocks.LinkSocksClient{}
	webHandles    = map[handle]*webHandle{}
)

type webHandle struct {
	cancel            context.CancelFunc
	done              chan struct{}
	registered        chan struct{}
	register          sync.Once
	hostUpdateSignal  chan struct{}
	notifyHostUpdates bool

	mu          sync.Mutex
	host        string
	hostUpdates []string
	err         error
}

func newWebHandle(v *webHandle) handle {
	mu.Lock()
	h := nextHandle
	nextHandle++
	webHandles[h] = v
	mu.Unlock()
	return h
}

func getWeb(h handle) (*webHandle, error) {
	mu.RLock()
	v := webHandles[h]
	mu.RUnlock()
	if v == nil {
		return nil, errors.New("invalid web handle")
	}
	return v, nil
}

func delWeb(h handle) {
	mu.Lock()
	delete(webHandles, h)
	mu.Unlock()
}

func (w *webHandle) setHost(host string) {
	w.mu.Lock()
	w.host = host
	if w.notifyHostUpdates {
		w.hostUpdates = append(w.hostUpdates, host)
	}
	w.mu.Unlock()
	if w.notifyHostUpdates {
		select {
		case w.hostUpdateSignal <- struct{}{}:
		default:
		}
	}
	w.register.Do(func() { close(w.registered) })
}

func (w *webHandle) waitHostUpdate(timeout time.Duration) (string, error) {
	if !w.notifyHostUpdates {
		return "", errors.New("host update notifications are disabled")
	}
	var timer *time.Timer
	var timeoutCh <-chan time.Time
	if timeout > 0 {
		timer = time.NewTimer(timeout)
		defer timer.Stop()
		timeoutCh = timer.C
	}
	for {
		w.mu.Lock()
		if len(w.hostUpdates) > 0 {
			host := w.hostUpdates[0]
			w.hostUpdates[0] = ""
			w.hostUpdates = w.hostUpdates[1:]
			w.mu.Unlock()
			return host, nil
		}
		w.mu.Unlock()
		select {
		case <-w.hostUpdateSignal:
		case <-w.done:
			w.mu.Lock()
			err := w.err
			w.mu.Unlock()
			if err == nil {
				err = errors.New("web provider stopped before host update")
			}
			return "", err
		case <-timeoutCh:
			return "", nil
		}
	}
}
func newServerHandle(v *linksocks.LinkSocksServer) handle {
	mu.Lock()
	h := nextHandle
	nextHandle++
	serverHandles[h] = v
	mu.Unlock()
	return h
}

func newClientHandle(v *linksocks.LinkSocksClient) handle {
	mu.Lock()
	h := nextHandle
	nextHandle++
	clientHandles[h] = v
	mu.Unlock()
	return h
}

func getServer(h handle) (*linksocks.LinkSocksServer, error) {
	mu.RLock()
	v := serverHandles[h]
	mu.RUnlock()
	if v == nil {
		return nil, errors.New("invalid server handle")
	}
	return v, nil
}

func getClient(h handle) (*linksocks.LinkSocksClient, error) {
	mu.RLock()
	v := clientHandles[h]
	mu.RUnlock()
	if v == nil {
		return nil, errors.New("invalid client handle")
	}
	return v, nil
}

func delServer(h handle) {
	mu.Lock()
	delete(serverHandles, h)
	mu.Unlock()
}

func delClient(h handle) {
	mu.Lock()
	delete(clientHandles, h)
	mu.Unlock()
}

func errStr(err error) *C.char {
	if err == nil {
		return nil
	}
	return C.CString(err.Error())
}

func cstr(s string) *C.char {
	return C.CString(s)
}

//export linksocks_free
func linksocks_free(p unsafe.Pointer) {
	if p != nil {
		C.free(p)
	}
}

//export linksocks_buf_free
func linksocks_buf_free(b C.linksocks_buf) {
	if b.data != nil {
		C.free(unsafe.Pointer(b.data))
	}
}

//export linksocks_version
func linksocks_version() *C.char {
	return cstr(linksocks.Version)
}

//export linksocks_seconds
func linksocks_seconds() C.int64_t {
	return C.int64_t(int64(time.Second))
}

//export linksocks_parse_duration
func linksocks_parse_duration(s *C.char, out *C.int64_t) *C.char {
	if out == nil {
		return errStr(errors.New("out is nil"))
	}
	d, err := time.ParseDuration(C.GoString(s))
	if err != nil {
		return errStr(err)
	}
	*out = C.int64_t(int64(d))
	return nil
}

type serverConfig struct {
	WSHost               string           `json:"ws_host"`
	WSPort               int              `json:"ws_port"`
	SocksHost            string           `json:"socks_host"`
	SocksWaitClient      *bool            `json:"socks_wait_client"`
	BufferSize           *int             `json:"buffer_size"`
	APIKey               string           `json:"api_key"`
	APIKeys              []string         `json:"api_keys"`
	PortPool             *[]int           `json:"port_pool"`
	ChannelTimeoutNs     *int64           `json:"channel_timeout_ns"`
	ConnectTimeoutNs     *int64           `json:"connect_timeout_ns"`
	ConnectorWaitNs      *int64           `json:"connector_wait_ns"`
	TransportGraceNs     *int64           `json:"transport_grace_ns"`
	PingIntervalNs       *int64           `json:"ping_interval_ns"`
	FastOpen             *bool            `json:"fast_open"`
	UpstreamProxy        string           `json:"upstream_proxy"`
	UpstreamProxyType    string           `json:"upstream_proxy_type"`
	UpstreamUsername     string           `json:"upstream_username"`
	UpstreamPassword     string           `json:"upstream_password"`
	DirectEnable         *bool            `json:"direct_enable"`
	DirectRendezvousUDP  *bool            `json:"direct_rendezvous_udp"`
	DirectRendezvousHost string           `json:"direct_rendezvous_host"`
	DirectRendezvousPort *int             `json:"direct_rendezvous_port"`
	LoggerID             string           `json:"logger_id"`
	EntryAccessControl   []accessRuleJSON `json:"entry_access_control"`
	DialAccessControl    []accessRuleJSON `json:"dial_access_control"`
}

type reverseTokenOptions struct {
	Token                string           `json:"token"`
	Port                 *int             `json:"port"`
	Username             string           `json:"username"`
	Password             string           `json:"password"`
	AllowManageConnector *bool            `json:"allow_manage_connector"`
	Rules                []accessRuleJSON `json:"rules"`
}

type accessRuleJSON struct {
	Addrs []string             `json:"addrs"`
	Ports []linksocks.PortSpec `json:"ports"`
}

func toAccessControl(rules []accessRuleJSON) (*linksocks.AccessControl, error) {
	goRules := make([]linksocks.AccessRule, 0, len(rules))
	for _, r := range rules {
		goRules = append(goRules, linksocks.AccessRule{Addrs: r.Addrs, Ports: r.Ports})
	}
	return linksocks.NewAccessControl(goRules)
}

//export linksocks_access_control_validate
func linksocks_access_control_validate(rulesJSON *C.char) *C.char {
	rules := []accessRuleJSON{}
	if rulesJSON != nil && C.GoString(rulesJSON) != "" {
		if err := json.Unmarshal([]byte(C.GoString(rulesJSON)), &rules); err != nil {
			return errStr(err)
		}
	}
	_, err := toAccessControl(rules)
	return errStr(err)
}

//export linksocks_access_control_allow
func linksocks_access_control_allow(rulesJSON *C.char, host *C.char, port C.int, out *C.int) *C.char {
	if out == nil {
		return errStr(errors.New("out is nil"))
	}
	*out = 0
	rules := []accessRuleJSON{}
	if rulesJSON != nil && C.GoString(rulesJSON) != "" {
		if err := json.Unmarshal([]byte(C.GoString(rulesJSON)), &rules); err != nil {
			return errStr(err)
		}
	}
	ac, err := toAccessControl(rules)
	if err != nil {
		return errStr(err)
	}
	if ac.Allow(C.GoString(host), int(port)) {
		*out = 1
	}
	return nil
}

type clientConfig struct {
	WSURL                        string           `json:"ws_url"`
	Reverse                      *bool            `json:"reverse"`
	SocksHost                    string           `json:"socks_host"`
	SocksPort                    *int             `json:"socks_port"`
	SocksUsername                string           `json:"socks_username"`
	SocksPassword                string           `json:"socks_password"`
	SocksWaitServer              *bool            `json:"socks_wait_server"`
	Reconnect                    *bool            `json:"reconnect"`
	ReconnectDelayNs             *int64           `json:"reconnect_delay_ns"`
	RetryAuthFailure             *bool            `json:"retry_auth_failure"`
	BufferSize                   *int             `json:"buffer_size"`
	ChannelTimeoutNs             *int64           `json:"channel_timeout_ns"`
	ConnectTimeoutNs             *int64           `json:"connect_timeout_ns"`
	TransportGraceNs             *int64           `json:"transport_grace_ns"`
	ChannelCleanupDelayNs        *int64           `json:"channel_cleanup_delay_ns"`
	Threads                      *int             `json:"threads"`
	FastOpen                     *bool            `json:"fast_open"`
	UpstreamProxy                string           `json:"upstream_proxy"`
	UpstreamProxyType            string           `json:"upstream_proxy_type"`
	UpstreamUsername             string           `json:"upstream_username"`
	UpstreamPassword             string           `json:"upstream_password"`
	NoEnvProxy                   *bool            `json:"no_env_proxy"`
	ProtocolVersion              string           `json:"protocol_version"`
	ECH                          string           `json:"ech"`
	ECHConfig                    string           `json:"ech_config"`
	ConnectorTokenSecret         string           `json:"connector_token_secret"`
	DirectMode                   string           `json:"direct_mode"`
	DirectDiscovery              string           `json:"direct_discovery"`
	DirectHostCands              string           `json:"direct_host_candidates"`
	StunServers                  []string         `json:"stun_servers"`
	StunTimeoutNs                *int64           `json:"stun_timeout_ns"`
	DirectOnlyAction             string           `json:"direct_only_action"`
	DirectUPnP                   *bool            `json:"direct_upnp"`
	DirectUPnPLease              *int64           `json:"direct_upnp_lease_ns"`
	DirectUPnPKeep               *bool            `json:"direct_upnp_keep"`
	DirectUPnPExtPort            *int             `json:"direct_upnp_external_port"`
	DirectProbeBackoffBaseNs     *int64           `json:"direct_probe_backoff_base_ns"`
	DirectQUICHandshakeTimeoutNs *int64           `json:"direct_quic_handshake_timeout_ns"`
	LoggerID                     string           `json:"logger_id"`
	EntryAccessControl           []accessRuleJSON `json:"entry_access_control"`
	DialAccessControl            []accessRuleJSON `json:"dial_access_control"`
}

//export linksocks_server_new
func linksocks_server_new(cfgJSON *C.char, out *C.uint64_t) *C.char {
	if out == nil {
		return errStr(errors.New("out is nil"))
	}
	cfg := serverConfig{}
	if cfgJSON != nil && C.GoString(cfgJSON) != "" {
		if err := json.Unmarshal([]byte(C.GoString(cfgJSON)), &cfg); err != nil {
			return errStr(err)
		}
	}
	opt := linksocks.DefaultServerOption()
	if cfg.LoggerID != "" {
		opt.WithLogger(linksocks.NewLoggerWithID(cfg.LoggerID))
	}
	if cfg.WSHost != "" {
		opt.WithWSHost(cfg.WSHost)
	}
	if cfg.WSPort != 0 {
		opt.WithWSPort(cfg.WSPort)
	}
	if cfg.SocksHost != "" {
		opt.WithSocksHost(cfg.SocksHost)
	}
	if cfg.SocksWaitClient != nil {
		opt.WithSocksWaitClient(*cfg.SocksWaitClient)
	}
	if cfg.PortPool != nil {
		opt.WithPortPool(linksocks.NewPortPool(*cfg.PortPool))
	}
	if cfg.BufferSize != nil {
		opt.WithBufferSize(*cfg.BufferSize)
	}
	if cfg.APIKey != "" {
		opt.WithAPI(cfg.APIKey)
	}
	if len(cfg.APIKeys) > 0 {
		opt.WithAPIKeys(cfg.APIKeys...)
	}
	if cfg.ChannelTimeoutNs != nil {
		opt.WithChannelTimeout(time.Duration(*cfg.ChannelTimeoutNs))
	}
	if cfg.ConnectTimeoutNs != nil {
		opt.WithConnectTimeout(time.Duration(*cfg.ConnectTimeoutNs))
	}
	if cfg.ConnectorWaitNs != nil {
		opt.WithConnectorWait(time.Duration(*cfg.ConnectorWaitNs))
	}
	if cfg.TransportGraceNs != nil {
		opt.WithTransportGrace(time.Duration(*cfg.TransportGraceNs))
	}
	if cfg.PingIntervalNs != nil {
		opt.WithPingInterval(time.Duration(*cfg.PingIntervalNs))
	}
	if cfg.FastOpen != nil {
		opt.WithFastOpen(*cfg.FastOpen)
	}
	if cfg.DirectEnable != nil {
		opt.WithDirectEnable(*cfg.DirectEnable)
	}
	if cfg.DirectRendezvousUDP != nil {
		opt.WithDirectRendezvousUDP(*cfg.DirectRendezvousUDP)
	}
	if cfg.DirectRendezvousHost != "" {
		opt.WithDirectRendezvousHost(cfg.DirectRendezvousHost)
	}
	if cfg.DirectRendezvousPort != nil {
		opt.WithDirectRendezvousPort(*cfg.DirectRendezvousPort)
	}
	if cfg.UpstreamProxy != "" {
		opt.WithUpstreamProxy(cfg.UpstreamProxy)
	}
	if cfg.UpstreamProxyType != "" {
		opt.WithUpstreamProxyType(linksocks.ProxyType(cfg.UpstreamProxyType))
	}
	if cfg.UpstreamUsername != "" || cfg.UpstreamPassword != "" {
		opt.WithUpstreamAuth(cfg.UpstreamUsername, cfg.UpstreamPassword)
	}
	if len(cfg.EntryAccessControl) > 0 {
		ac, err := toAccessControl(cfg.EntryAccessControl)
		if err != nil {
			return errStr(err)
		}
		opt.WithEntryAccessControl(ac)
	}
	if len(cfg.DialAccessControl) > 0 {
		ac, err := toAccessControl(cfg.DialAccessControl)
		if err != nil {
			return errStr(err)
		}
		opt.WithDialAccessControl(ac)
	}
	srv := linksocks.NewLinkSocksServer(opt)
	h := newServerHandle(srv)
	*out = C.uint64_t(h)
	return nil
}

//export linksocks_server_wait_ready
func linksocks_server_wait_ready(h C.uint64_t, timeoutNs C.int64_t) *C.char {
	srv, err := getServer(handle(h))
	if err != nil {
		return errStr(err)
	}
	err = srv.WaitReady(context.Background(), time.Duration(int64(timeoutNs)))
	return errStr(err)
}

//export linksocks_server_close
func linksocks_server_close(h C.uint64_t) *C.char {
	srv, err := getServer(handle(h))
	if err != nil {
		return errStr(err)
	}
	srv.Close()
	delServer(handle(h))
	return nil
}

//export linksocks_server_add_forward_token
func linksocks_server_add_forward_token(h C.uint64_t, token *C.char) *C.char {
	var result *C.char
	if err := linksocks_server_add_forward_token_checked(h, token, &result); err != nil {
		return err
	}
	return result
}

//export linksocks_server_add_forward_token_checked
func linksocks_server_add_forward_token_checked(h C.uint64_t, token *C.char, out **C.char) *C.char {
	if out == nil {
		return errStr(errors.New("out is nil"))
	}
	*out = nil
	srv, err := getServer(handle(h))
	if err != nil {
		return errStr(err)
	}
	tok, err := srv.AddForwardToken(C.GoString(token))
	if err != nil {
		return errStr(err)
	}
	*out = cstr(tok)
	return nil
}

//export linksocks_server_add_reverse_token
func linksocks_server_add_reverse_token(h C.uint64_t, optsJSON *C.char) *C.char {
	var result *C.char
	if err := linksocks_server_add_reverse_token_checked(h, optsJSON, &result); err != nil {
		return err
	}
	return result
}

//export linksocks_server_add_reverse_token_checked
func linksocks_server_add_reverse_token_checked(h C.uint64_t, optsJSON *C.char, out **C.char) *C.char {
	if out == nil {
		return errStr(errors.New("out is nil"))
	}
	*out = nil
	srv, err := getServer(handle(h))
	if err != nil {
		return errStr(err)
	}

	opts := reverseTokenOptions{}
	if optsJSON != nil && C.GoString(optsJSON) != "" {
		if err := json.Unmarshal([]byte(C.GoString(optsJSON)), &opts); err != nil {
			return errStr(err)
		}
	}

	goOpts := linksocks.DefaultReverseTokenOptions()
	if opts.Token != "" {
		goOpts.Token = opts.Token
	}
	if opts.Port != nil {
		goOpts.Port = *opts.Port
	}
	if opts.Username != "" {
		goOpts.Username = opts.Username
	}
	if opts.Password != "" {
		goOpts.Password = opts.Password
	}
	if opts.AllowManageConnector != nil {
		goOpts.AllowManageConnector = *opts.AllowManageConnector
	}
	if len(opts.Rules) != 0 {
		ac, err := toAccessControl(opts.Rules)
		if err != nil {
			return errStr(err)
		}
		goOpts.AccessControl = ac
	}

	res, err := srv.AddReverseToken(goOpts)
	if err != nil {
		return errStr(err)
	}

	b, err := json.Marshal(res)
	if err != nil {
		return errStr(err)
	}
	*out = cstr(string(b))
	return nil
}

//export linksocks_server_remove_token
func linksocks_server_remove_token(h C.uint64_t, token *C.char, out *C.int) *C.char {
	if out == nil {
		return errStr(errors.New("out is nil"))
	}
	srv, err := getServer(handle(h))
	if err != nil {
		return errStr(err)
	}
	if srv.RemoveToken(C.GoString(token)) {
		*out = 1
	} else {
		*out = 0
	}
	return nil
}

//export linksocks_server_add_connector_token
func linksocks_server_add_connector_token(h C.uint64_t, connector *C.char, reverseToken *C.char) *C.char {
	var result *C.char
	if err := linksocks_server_add_connector_token_checked(h, connector, reverseToken, &result); err != nil {
		return err
	}
	return result
}

//export linksocks_server_add_connector_token_checked
func linksocks_server_add_connector_token_checked(h C.uint64_t, connector *C.char, reverseToken *C.char, out **C.char) *C.char {
	if out == nil {
		return errStr(errors.New("out is nil"))
	}
	*out = nil
	srv, err := getServer(handle(h))
	if err != nil {
		return errStr(err)
	}
	tok, err := srv.AddConnectorToken(C.GoString(connector), C.GoString(reverseToken))
	if err != nil {
		return errStr(err)
	}
	*out = cstr(tok)
	return nil
}

//export linksocks_server_add_forward_token_with_rules
func linksocks_server_add_forward_token_with_rules(h C.uint64_t, token *C.char, rulesJSON *C.char) *C.char {
	var result *C.char
	if err := linksocks_server_add_forward_token_with_rules_checked(h, token, rulesJSON, &result); err != nil {
		return err
	}
	return result
}

//export linksocks_server_add_forward_token_with_rules_checked
func linksocks_server_add_forward_token_with_rules_checked(h C.uint64_t, token *C.char, rulesJSON *C.char, out **C.char) *C.char {
	if out == nil {
		return errStr(errors.New("out is nil"))
	}
	*out = nil
	srv, err := getServer(handle(h))
	if err != nil {
		return errStr(err)
	}
	rules := []accessRuleJSON{}
	if rulesJSON != nil && C.GoString(rulesJSON) != "" {
		if err := json.Unmarshal([]byte(C.GoString(rulesJSON)), &rules); err != nil {
			return errStr(err)
		}
	}
	goRules := make([]linksocks.AccessRule, 0, len(rules))
	for _, rule := range rules {
		goRules = append(goRules, linksocks.AccessRule{Addrs: rule.Addrs, Ports: rule.Ports})
	}
	tok, err := srv.AddForwardTokenWithRules(C.GoString(token), goRules)
	if err != nil {
		return errStr(err)
	}
	*out = cstr(tok)
	return nil
}

//export linksocks_server_add_connector_token_with_rules
func linksocks_server_add_connector_token_with_rules(h C.uint64_t, connector *C.char, reverseToken *C.char, rulesJSON *C.char) *C.char {
	var result *C.char
	if err := linksocks_server_add_connector_token_with_rules_checked(h, connector, reverseToken, rulesJSON, &result); err != nil {
		return err
	}
	return result
}

//export linksocks_server_add_connector_token_with_rules_checked
func linksocks_server_add_connector_token_with_rules_checked(h C.uint64_t, connector *C.char, reverseToken *C.char, rulesJSON *C.char, out **C.char) *C.char {
	if out == nil {
		return errStr(errors.New("out is nil"))
	}
	*out = nil
	srv, err := getServer(handle(h))
	if err != nil {
		return errStr(err)
	}
	rules := []accessRuleJSON{}
	if rulesJSON != nil && C.GoString(rulesJSON) != "" {
		if err := json.Unmarshal([]byte(C.GoString(rulesJSON)), &rules); err != nil {
			return errStr(err)
		}
	}
	goRules := make([]linksocks.AccessRule, 0, len(rules))
	for _, rule := range rules {
		goRules = append(goRules, linksocks.AccessRule{Addrs: rule.Addrs, Ports: rule.Ports})
	}
	tok, err := srv.AddConnectorTokenWithRules(C.GoString(connector), C.GoString(reverseToken), goRules)
	if err != nil {
		return errStr(err)
	}
	*out = cstr(tok)
	return nil
}

//export linksocks_server_connector_wait_count
func linksocks_server_connector_wait_count(h C.uint64_t, token *C.char, out *C.int) *C.char {
	if out == nil {
		return errStr(errors.New("out is nil"))
	}
	srv, err := getServer(handle(h))
	if err != nil {
		return errStr(err)
	}
	*out = C.int(srv.GetConnectorWaitCount(C.GoString(token)))
	return nil
}

//export linksocks_server_client_count
func linksocks_server_client_count(h C.uint64_t, out *C.int) *C.char {
	if out == nil {
		return errStr(errors.New("out is nil"))
	}
	srv, err := getServer(handle(h))
	if err != nil {
		return errStr(err)
	}
	*out = C.int(srv.GetClientCount())
	return nil
}

//export linksocks_server_has_clients
func linksocks_server_has_clients(h C.uint64_t, out *C.int) *C.char {
	if out == nil {
		return errStr(errors.New("out is nil"))
	}
	srv, err := getServer(handle(h))
	if err != nil {
		return errStr(err)
	}
	if srv.HasClients() {
		*out = 1
	} else {
		*out = 0
	}
	return nil
}

//export linksocks_server_token_client_count
func linksocks_server_token_client_count(h C.uint64_t, token *C.char, out *C.int) *C.char {
	if out == nil {
		return errStr(errors.New("out is nil"))
	}
	srv, err := getServer(handle(h))
	if err != nil {
		return errStr(err)
	}
	*out = C.int(srv.GetTokenClientCount(C.GoString(token)))
	return nil
}

//export linksocks_client_new
func linksocks_client_new(token *C.char, cfgJSON *C.char, out *C.uint64_t) *C.char {
	if out == nil {
		return errStr(errors.New("out is nil"))
	}
	cfg := clientConfig{}
	if cfgJSON != nil && C.GoString(cfgJSON) != "" {
		if err := json.Unmarshal([]byte(C.GoString(cfgJSON)), &cfg); err != nil {
			return errStr(err)
		}
	}
	opt := linksocks.DefaultClientOption()
	if cfg.LoggerID != "" {
		opt.WithLogger(linksocks.NewLoggerWithID(cfg.LoggerID))
	}
	if cfg.WSURL != "" {
		opt.WithWSURL(cfg.WSURL)
	}
	if cfg.Reverse != nil {
		opt.WithReverse(*cfg.Reverse)
	}
	if cfg.SocksHost != "" {
		opt.WithSocksHost(cfg.SocksHost)
	}
	if cfg.SocksPort != nil {
		opt.WithSocksPort(*cfg.SocksPort)
	}
	if cfg.SocksUsername != "" {
		opt.WithSocksUsername(cfg.SocksUsername)
	}
	if cfg.SocksPassword != "" {
		opt.WithSocksPassword(cfg.SocksPassword)
	}
	if cfg.SocksWaitServer != nil {
		opt.WithSocksWaitServer(*cfg.SocksWaitServer)
	}
	if cfg.Reconnect != nil {
		opt.WithReconnect(*cfg.Reconnect)
	}
	if cfg.RetryAuthFailure != nil {
		opt.WithRetryAuthFailure(*cfg.RetryAuthFailure)
	}
	if cfg.ReconnectDelayNs != nil {
		opt.WithReconnectDelay(time.Duration(*cfg.ReconnectDelayNs))
	}
	if cfg.BufferSize != nil {
		opt.WithBufferSize(*cfg.BufferSize)
	}
	if cfg.ChannelTimeoutNs != nil {
		opt.WithChannelTimeout(time.Duration(*cfg.ChannelTimeoutNs))
	}
	if cfg.ConnectTimeoutNs != nil {
		opt.WithConnectTimeout(time.Duration(*cfg.ConnectTimeoutNs))
	}
	if cfg.TransportGraceNs != nil {
		opt.WithTransportGrace(time.Duration(*cfg.TransportGraceNs))
	}
	if cfg.ChannelCleanupDelayNs != nil {
		opt.WithChannelCleanupDelay(time.Duration(*cfg.ChannelCleanupDelayNs))
	}
	if cfg.Threads != nil {
		opt.WithThreads(*cfg.Threads)
	}
	if cfg.FastOpen != nil {
		opt.WithFastOpen(*cfg.FastOpen)
	}
	if cfg.UpstreamProxy != "" {
		opt.WithUpstreamProxy(cfg.UpstreamProxy)
	}
	if cfg.UpstreamProxyType != "" {
		opt.WithUpstreamProxyType(linksocks.ProxyType(cfg.UpstreamProxyType))
	}
	if cfg.UpstreamUsername != "" || cfg.UpstreamPassword != "" {
		opt.WithUpstreamAuth(cfg.UpstreamUsername, cfg.UpstreamPassword)
	}
	if cfg.DirectMode != "" {
		mode, err := linksocks.ParseDirectMode(cfg.DirectMode)
		if err != nil {
			return errStr(err)
		}
		opt.WithDirectMode(mode)
	}
	if cfg.DirectDiscovery != "" {
		discovery, err := linksocks.ParseDirectDiscovery(cfg.DirectDiscovery)
		if err != nil {
			return errStr(err)
		}
		opt.WithDirectDiscovery(discovery)
	}
	if len(cfg.StunServers) > 0 {
		opt.WithStunServers(cfg.StunServers)
	}
	if cfg.DirectOnlyAction != "" {
		action, err := linksocks.ParseDirectOnlyAction(cfg.DirectOnlyAction)
		if err != nil {
			return errStr(err)
		}
		opt.WithDirectOnlyAction(action)
	}
	if cfg.DirectHostCands != "" {
		mode, err := linksocks.ParseDirectHostCandidatesMode(cfg.DirectHostCands)
		if err != nil {
			return errStr(err)
		}
		opt.WithDirectHostCandidatesMode(mode)
	}
	if cfg.DirectUPnP != nil {
		opt.WithDirectUPnP(*cfg.DirectUPnP)
	}
	if cfg.DirectUPnPLease != nil {
		opt.WithDirectUPnPLease(time.Duration(*cfg.DirectUPnPLease))
	}
	if cfg.DirectUPnPKeep != nil {
		opt.WithDirectUPnPKeep(*cfg.DirectUPnPKeep)
	}
	if cfg.DirectUPnPExtPort != nil {
		opt.WithDirectUPnPExtPort(*cfg.DirectUPnPExtPort)
	}
	if cfg.NoEnvProxy != nil {
		opt.WithNoEnvProxy(*cfg.NoEnvProxy)
	}
	if cfg.ProtocolVersion != "" {
		version, err := linksocks.ParseProtocolGeneration(cfg.ProtocolVersion)
		if err != nil {
			return errStr(err)
		}
		opt.WithProtocolVersion(version)
	}
	if cfg.ECH != "" {
		mode, err := linksocks.ParseECHMode(cfg.ECH)
		if err != nil {
			return errStr(err)
		}
		opt.WithECH(mode)
	}
	if cfg.ECHConfig != "" {
		config, err := linksocks.ParseECHConfig(cfg.ECHConfig)
		if err != nil {
			return errStr(err)
		}
		opt.WithECHConfig(config)
	}
	if cfg.ConnectorTokenSecret != "" {
		opt.WithConnectorTokenSecret(cfg.ConnectorTokenSecret)
	}
	if cfg.StunTimeoutNs != nil {
		opt.WithStunTimeout(time.Duration(*cfg.StunTimeoutNs))
	}
	if cfg.DirectProbeBackoffBaseNs != nil {
		opt.WithDirectProbeBackoffBase(time.Duration(*cfg.DirectProbeBackoffBaseNs))
	}
	if cfg.DirectQUICHandshakeTimeoutNs != nil {
		opt.WithDirectQUICHandshakeTimeout(time.Duration(*cfg.DirectQUICHandshakeTimeoutNs))
	}
	if len(cfg.EntryAccessControl) > 0 {
		ac, err := toAccessControl(cfg.EntryAccessControl)
		if err != nil {
			return errStr(err)
		}
		opt.WithEntryAccessControl(ac)
	}
	if len(cfg.DialAccessControl) > 0 {
		ac, err := toAccessControl(cfg.DialAccessControl)
		if err != nil {
			return errStr(err)
		}
		opt.WithDialAccessControl(ac)
	}
	cli := linksocks.NewLinkSocksClient(C.GoString(token), opt)
	h := newClientHandle(cli)
	*out = C.uint64_t(h)
	return nil
}

//export linksocks_client_wait_ready
func linksocks_client_wait_ready(h C.uint64_t, timeoutNs C.int64_t) *C.char {
	cli, err := getClient(handle(h))
	if err != nil {
		return errStr(err)
	}
	err = cli.WaitReady(context.Background(), time.Duration(int64(timeoutNs)))
	return errStr(err)
}

//export linksocks_client_close
func linksocks_client_close(h C.uint64_t) *C.char {
	cli, err := getClient(handle(h))
	if err != nil {
		return errStr(err)
	}
	cli.Close()
	delClient(handle(h))
	return nil
}

//export linksocks_client_add_connector
func linksocks_client_add_connector(h C.uint64_t, token *C.char) *C.char {
	var result *C.char
	if err := linksocks_client_add_connector_checked(h, token, &result); err != nil {
		return err
	}
	return result
}

//export linksocks_client_add_connector_checked
func linksocks_client_add_connector_checked(h C.uint64_t, token *C.char, out **C.char) *C.char {
	if out == nil {
		return errStr(errors.New("out is nil"))
	}
	*out = nil
	cli, err := getClient(handle(h))
	if err != nil {
		return errStr(err)
	}
	tok, err := cli.AddConnector(C.GoString(token))
	if err != nil {
		return errStr(err)
	}
	*out = cstr(tok)
	return nil
}

//export linksocks_client_add_connector_secret_checked
func linksocks_client_add_connector_secret_checked(h C.uint64_t, secret *C.char, out **C.char) *C.char {
	if out == nil {
		return errStr(errors.New("out is nil"))
	}
	*out = nil
	cli, err := getClient(handle(h))
	if err != nil {
		return errStr(err)
	}
	value, err := cli.AddConnectorSecret(C.GoString(secret))
	if err != nil {
		return errStr(err)
	}
	*out = cstr(value)
	return nil
}

//export linksocks_client_remove_connector
func linksocks_client_remove_connector(h C.uint64_t, token *C.char) *C.char {
	cli, err := getClient(handle(h))
	if err != nil {
		return errStr(err)
	}
	return errStr(cli.RemoveConnector(C.GoString(token)))
}

//export linksocks_client_data_path
func linksocks_client_data_path(h C.uint64_t) *C.char {
	cli, err := getClient(handle(h))
	if err != nil {
		return errStr(err)
	}
	return cstr(cli.DataPath())
}

//export linksocks_client_channel_path
func linksocks_client_channel_path(h C.uint64_t, channelID *C.char) *C.char {
	var result *C.char
	if err := linksocks_client_channel_path_checked(h, channelID, &result); err != nil {
		return err
	}
	return result
}

//export linksocks_client_channel_path_checked
func linksocks_client_channel_path_checked(h C.uint64_t, channelID *C.char, out **C.char) *C.char {
	if out == nil {
		return errStr(errors.New("out is nil"))
	}
	*out = nil
	cli, err := getClient(handle(h))
	if err != nil {
		return errStr(err)
	}
	id, err := uuid.Parse(C.GoString(channelID))
	if err != nil {
		return errStr(err)
	}
	*out = cstr(cli.ChannelPath(id))
	return nil
}

//export linksocks_client_is_connected
func linksocks_client_is_connected(h C.uint64_t, out *C.int) *C.char {
	if out == nil {
		return errStr(errors.New("out is nil"))
	}
	cli, err := getClient(handle(h))
	if err != nil {
		return errStr(err)
	}
	*out = 0
	if cli.IsServerConnected() {
		*out = 1
	}
	return nil
}

//export linksocks_client_socks_port
func linksocks_client_socks_port(h C.uint64_t, out *C.int) *C.char {
	if out == nil {
		return errStr(errors.New("out is nil"))
	}
	cli, err := getClient(handle(h))
	if err != nil {
		return errStr(err)
	}
	*out = C.int(cli.GetSocksPort())
	return nil
}

//export linksocks_client_server_token
func linksocks_client_server_token(h C.uint64_t) *C.char {
	cli, err := getClient(handle(h))
	if err != nil {
		return errStr(err)
	}
	return cstr(cli.GetServerToken())
}

//export linksocks_client_rtt
func linksocks_client_rtt(h C.uint64_t, out *C.int64_t) *C.char {
	if out == nil {
		return errStr(errors.New("out is nil"))
	}
	cli, err := getClient(handle(h))
	if err != nil {
		return errStr(err)
	}
	*out = C.int64_t(cli.GetRTT())
	return nil
}

//export linksocks_client_direct_rtt
func linksocks_client_direct_rtt(h C.uint64_t, out *C.int64_t) *C.char {
	if out == nil {
		return errStr(errors.New("out is nil"))
	}
	cli, err := getClient(handle(h))
	if err != nil {
		return errStr(err)
	}
	*out = C.int64_t(cli.GetDirectRTT())
	return nil
}

//export linksocks_client_partners_count
func linksocks_client_partners_count(h C.uint64_t, out *C.int) *C.char {
	if out == nil {
		return errStr(errors.New("out is nil"))
	}
	cli, err := getClient(handle(h))
	if err != nil {
		return errStr(err)
	}
	*out = C.int(cli.GetPartnersCount())
	return nil
}

//export linksocks_client_remote_protocol_version
func linksocks_client_remote_protocol_version(h C.uint64_t, out *C.uint8_t) *C.char {
	if out == nil {
		return errStr(errors.New("out is nil"))
	}
	cli, err := getClient(handle(h))
	if err != nil {
		return errStr(err)
	}
	*out = C.uint8_t(cli.GetRemoteProtocolVersion())
	return nil
}

//export linksocks_web_new
func linksocks_web_new(cfgJSON *C.char, out *C.uint64_t) *C.char {
	if out == nil {
		return errStr(errors.New("out is nil"))
	}
	if cfgJSON == nil {
		return errStr(errors.New("config is nil"))
	}
	var cfg struct {
		URL               string   `json:"url"`
		Token             string   `json:"token"`
		HostPrefix        string   `json:"host_prefix"`
		ErrorPage         string   `json:"error_page"`
		Backends          []string `json:"backends"`
		Insecure          bool     `json:"insecure"`
		NoReconnect       bool     `json:"no_reconnect"`
		ReconnectDelayNs  int64    `json:"reconnect_delay_ns"`
		ECH               string   `json:"ech"`
		ECHConfig         string   `json:"ech_config"`
		LoggerID          string   `json:"logger_id"`
		NotifyHostUpdates bool     `json:"notify_host_updates"`
	}
	if err := json.Unmarshal([]byte(C.GoString(cfgJSON)), &cfg); err != nil {
		return errStr(err)
	}
	if len(cfg.Backends) == 0 {
		return errStr(errors.New("at least one backend is required"))
	}
	var echMode string
	if cfg.ECH != "" {
		mode, err := linksocks.ParseECHMode(cfg.ECH)
		if err != nil {
			return errStr(err)
		}
		echMode = mode
	}
	var echConfig []byte
	if cfg.ECHConfig != "" {
		config, err := linksocks.ParseECHConfig(cfg.ECHConfig)
		if err != nil {
			return errStr(err)
		}
		echConfig = config
	}
	ctx, cancel := context.WithCancel(context.Background())
	w := &webHandle{cancel: cancel, done: make(chan struct{}), registered: make(chan struct{}), hostUpdateSignal: make(chan struct{}, 1), notifyHostUpdates: cfg.NotifyHostUpdates}
	h := newWebHandle(w)
	go func() {
		err := linksocks.RunWeb(ctx, linksocks.WebOption{
			URL: cfg.URL, Token: cfg.Token, HostPrefix: cfg.HostPrefix,
			ErrorPage: cfg.ErrorPage, Backends: cfg.Backends,
			Insecure: cfg.Insecure, NoReconnect: cfg.NoReconnect,
			ECH: echMode, ECHConfig: echConfig,
			ReconnectDelay: time.Duration(cfg.ReconnectDelayNs),
			Logger:         linksocks.NewLoggerWithID(cfg.LoggerID), OnRegistered: w.setHost,
		})
		if ctx.Err() != nil {
			err = nil
		}
		w.mu.Lock()
		w.err = err
		w.mu.Unlock()
		close(w.done)
	}()
	*out = C.uint64_t(h)
	return nil
}
func linksocks_web_wait_registered(h C.uint64_t, timeoutMs C.int64_t) *C.char {
	var result *C.char
	if err := linksocks_web_wait_registered_checked(h, timeoutMs, &result); err != nil {
		return err
	}
	return result
}

//export linksocks_web_wait_registered_checked
func linksocks_web_wait_registered_checked(h C.uint64_t, timeoutMs C.int64_t, out **C.char) *C.char {
	if out == nil {
		return errStr(errors.New("out is nil"))
	}
	*out = nil
	w, err := getWeb(handle(h))
	if err != nil {
		return errStr(err)
	}
	var timeout <-chan time.Time
	if timeoutMs > 0 {
		timer := time.NewTimer(time.Duration(timeoutMs) * time.Millisecond)
		defer timer.Stop()
		timeout = timer.C
	}
	select {
	case <-w.registered:
		w.mu.Lock()
		host := w.host
		w.mu.Unlock()
		*out = cstr(host)
		return nil
	case <-w.done:
		w.mu.Lock()
		err := w.err
		w.mu.Unlock()
		if err == nil {
			err = errors.New("web provider stopped before registration")
		}
		return errStr(err)
	case <-timeout:
		return errStr(fmt.Errorf("timed out waiting for web registration after %dms", int64(timeoutMs)))
	}
}

//export linksocks_web_wait_host_update_checked
func linksocks_web_wait_host_update_checked(h C.uint64_t, timeoutMs C.int64_t, out **C.char) *C.char {
	if out == nil {
		return errStr(errors.New("out is nil"))
	}
	*out = nil
	w, err := getWeb(handle(h))
	if err != nil {
		return errStr(err)
	}
	host, err := w.waitHostUpdate(time.Duration(timeoutMs) * time.Millisecond)
	if err != nil {
		return errStr(err)
	}
	*out = cstr(host)
	return nil
}

//export linksocks_web_host
func linksocks_web_host(h C.uint64_t) *C.char {
	w, err := getWeb(handle(h))
	if err != nil {
		return errStr(err)
	}
	w.mu.Lock()
	host := w.host
	w.mu.Unlock()
	return cstr(host)
}

//export linksocks_web_close
func linksocks_web_close(h C.uint64_t) *C.char {
	w, err := getWeb(handle(h))
	if err != nil {
		return errStr(err)
	}
	w.cancel()
	<-w.done
	delWeb(handle(h))
	return nil
}

//export linksocks_wait_for_log_entries
func linksocks_wait_for_log_entries(timeoutMs C.int64_t, out *C.linksocks_buf) *C.char {
	entries := linksocks.WaitForLogEntries(int64(timeoutMs))
	if entries == nil {
		return writeBuf(out, nil)
	}
	b, err := json.Marshal(entries)
	if err != nil {
		return errStr(err)
	}
	return writeBuf(out, b)
}

//export linksocks_cancel_log_waiters
func linksocks_cancel_log_waiters() {
	linksocks.CancelLogWaiters()
}

func main() {}
