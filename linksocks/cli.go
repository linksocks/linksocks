package linksocks

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/linksocks/linksocks/linksocks/zone"
	"github.com/rs/zerolog"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// CLI represents the command-line interface for LinkSocks
type CLI struct {
	rootCmd *cobra.Command
}

type cliHelpConfig struct {
	Overview   string
	KeyFlags   []string
	OtherFlags []string
	Examples   []string
}

// NewCLI creates a new CLI instance
func NewCLI() *CLI {
	cli := &CLI{}
	cli.initCommands()
	return cli
}

// Execute runs the CLI application
func (cli *CLI) Execute() error {
	// Disable cobra's default error handling
	cli.rootCmd.SilenceErrors = true
	cli.applyEnvModeAlias()
	parent := cli.rootCmd.Context()
	if parent == nil {
		parent = context.Background()
	}
	ctx, stop := signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM)
	defer stop()
	err := cli.rootCmd.ExecuteContext(ctx)
	if ctx.Err() != nil && parent.Err() == nil {
		fmt.Fprintln(cli.rootCmd.ErrOrStderr(), "Stopped.")
		return nil
	}
	return err
}

// initCommands initializes all CLI commands and flags
func (cli *CLI) initCommands() {
	// Root command
	cli.rootCmd = &cobra.Command{
		Use:   "linksocks",
		Short: "SOCKS5 over WebSocket proxy tool",
		Long:  "LinkSocks relays SOCKS5 and HTTP proxy traffic, publishes local sites, and connects machines in shared virtual networks.",
		Example: strings.TrimLeft(`
  # Offer this machine's network as an exit, and use it from another machine
  linksocks provider -t my_token -u wss://l.zetx.tech
  linksocks connector -t my_token -u wss://l.zetx.tech -p 1080

  # Publish a local website
  linksocks web -t my_token -u wss://l.zetx.tech -l http://127.0.0.1:8080

  # Join machines into a shared virtual network
  linksocks zone join <zone-id>`, "\n"),
		SilenceUsage: true,
	}

	// Version command
	versionCmd := &cobra.Command{
		Use:   "version",
		Short: "Print the version number",
		Run: func(cmd *cobra.Command, args []string) {
			fmt.Printf("linksocks version %s %s\n", Version, Platform)
		},
	}

	// Client command
	clientCmd := &cobra.Command{
		Use:          "client",
		Short:        "Start SOCKS5 over WebSocket proxy client",
		RunE:         cli.runClient,
		SilenceUsage: true,
	}

	// Connector command (alias for client)
	connectorCmd := &cobra.Command{
		Use:          "connector",
		Short:        "Start a SOCKS5 entry that sends traffic out through the server or another machine",
		RunE:         cli.runClient,
		SilenceUsage: true,
	}

	// Provider command (alias for client -r)
	providerCmd := &cobra.Command{
		Use:          "provider",
		Short:        "Share this machine's network as an exit for other machines",
		RunE:         cli.runProvider,
		SilenceUsage: true,
	}

	// Server command
	serverCmd := &cobra.Command{
		Use:          "server",
		Short:        "Start the service others connect to: a relay, a SOCKS5 entry or a network exit",
		RunE:         cli.runServer,
		SilenceUsage: true,
	}

	// Web command
	webCmd := &cobra.Command{
		Use:          "web",
		Short:        "Expose a local HTTP(S) website through a linksocks.js web relay",
		RunE:         cli.runWeb,
		SilenceUsage: true,
	}
	webCmd.Flags().StringP("token", "t", "", "Provider token from the linksocks.js dashboard (default: anonymous)")
	webCmd.Flags().StringP("url", "u", "ws://localhost:8765", "linksocks.js server address")
	webCmd.Flags().StringArrayP("local", "l", nil, "Local backend URL, repeatable (e.g. http://127.0.0.1:8080)")
	webCmd.Flags().StringP("domain-prefix", "p", "", "Domain prefix for a custom host under the relay's WEB_ZONE (e.g. blog for blog.team1.cc.cd)")
	webCmd.Flags().String("ech", ECHAuto, "Encrypted Client Hello for the relay connection (auto|off); auto discovers ECH through system DNS and global DoH")
	webCmd.Flags().String("ech-config", "", "Pinned ECH config list for the relay connection as base64 (or @file); replaces DNS discovery")
	webCmd.Flags().String("error-page", "", "HTML file served to visitors when a request fails (may use {{status}}, {{title}} and {{message}})")
	webCmd.Flags().Bool("insecure", false, "Skip TLS certificate verification for https backends")
	webCmd.Flags().BoolP("no-reconnect", "R", false, "Stop when the server disconnects")
	webCmd.Flags().CountP("debug", "d", "Show debug logs (use -dd for trace logs)")
	webCmd.Flags().SortFlags = false
	// Define client flags function
	addClientFlags := func(cmd *cobra.Command) {
		cmd.Flags().StringP("token", "t", "", "Authentication token")
		cmd.Flags().StringP("url", "u", "ws://localhost:8765", "WebSocket server address")
		cmd.Flags().BoolP("reverse", "r", false, "Use reverse socks5 proxy")
		cmd.Flags().StringP("connector-token", "c", "", "Specify connector token for reverse proxy")
		cmd.Flags().Bool("legacy-token", false, "Treat the connector token as a relay-configured literal token instead of a shared secret")
		cmd.Flags().StringP("socks-host", "s", "127.0.0.1", "SOCKS5 server listen address for forward proxy")
		cmd.Flags().IntP("socks-port", "p", 9870, "SOCKS5 server listen port for forward proxy")
		cmd.Flags().StringP("socks-username", "n", "", "SOCKS5 authentication username")
		cmd.Flags().StringP("socks-password", "w", "", "SOCKS5 authentication password")
		cmd.Flags().BoolP("socks-no-wait", "i", false, "Start the SOCKS server immediately")
		cmd.Flags().BoolP("no-reconnect", "R", false, "Stop when the server disconnects")
		cmd.Flags().Duration("transport-grace", DefaultTransportGrace, "How long established channels survive a WebSocket drop before being closed (0 disables)")
		cmd.Flags().Bool("retry-auth", false, "Retry on authentication failure instead of exiting")
		cmd.Flags().CountP("debug", "d", "Show debug logs (use -dd for trace logs)")
		cmd.Flags().IntP("threads", "T", 1, "Number of threads for data transfer")
		cmd.Flags().StringP("upstream-proxy", "x", "", "Upstream proxy (e.g., socks5://user:pass@127.0.0.1:1080 or http://user:pass@127.0.0.1:8080)")
		cmd.Flags().BoolP("fast-open", "f", false, "Assume connection success and allow data transfer immediately")
		cmd.Flags().BoolP("no-env-proxy", "E", false, "Ignore proxy settings from environment variables when connecting to the websocket server")
		cmd.Flags().String("ech", ECHAuto, "Encrypted Client Hello for the relay connection (auto|off); auto discovers ECH through system DNS and global DoH")
		cmd.Flags().String("ech-config", "", "Pinned ECH config list for relay connections as base64 (or @file); replaces DNS discovery")
		cmd.Flags().String("protocol-version", "v2", "Protocol generation (v2|v1); v2 is end-to-end encrypted and requires an upgraded relay")

		// Direct connection options (default auto with STUN discovery)
		cmd.Flags().String("direct-mode", string(DirectModeAuto), "Direct mode (relay-only|direct-only|auto)")
		cmd.Flags().String("direct-discovery", string(DirectDiscoverySTUN), "Direct discovery method (stun|server|auto)")
		cmd.Flags().String("direct-host-candidates", string(DirectHostCandidatesAuto), "Advertise host candidates (auto|never|always)")
		cmd.Flags().StringArray("stun-server", nil, "STUN server address (host:port), can be specified multiple times; when omitted, built-in STUN pool is probed")
		cmd.Flags().String("direct-only-action", string(DirectOnlyActionExit), "Direct-only failure action (exit|refuse)")
		cmd.Flags().Bool("direct-upnp", false, "Enable UPnP port mapping for direct mode (experimental)")
		cmd.Flags().Duration("direct-upnp-lease", 30*time.Minute, "Lease duration for UPnP port mapping")
		cmd.Flags().Bool("direct-upnp-keep", false, "Keep UPnP port mapping on exit")
		cmd.Flags().Int("direct-upnp-external-port", 0, "External port for UPnP mapping (default: same as internal port)")
		cmd.Flags().StringArray("access-rule", nil, "Destination allow rule as ADDR:PORT (e.g. 192.168.1.0/24:22), repeatable")
	}

	// Add flags to client commands
	addClientFlags(clientCmd)
	addClientFlags(connectorCmd)
	addClientFlags(providerCmd)
	clientCmd.Flags().SortFlags = false
	connectorCmd.Flags().SortFlags = false
	providerCmd.Flags().SortFlags = false

	// Server flags
	serverCmd.Flags().StringP("ws-host", "H", "0.0.0.0", "WebSocket server listen address")
	serverCmd.Flags().IntP("ws-port", "P", 8765, "WebSocket server listen port")
	serverCmd.Flags().StringP("token", "t", "", "Specify auth token, auto-generate if not provided")
	serverCmd.Flags().StringP("connector-token", "c", "", "Specify connector token for reverse proxy, auto-generate if not provided")
	serverCmd.Flags().BoolP("connector-autonomy", "a", false, "Allow clients to manage their connector tokens")
	serverCmd.Flags().IntP("buffer-size", "b", DefaultBufferSize, "Set buffer size for data transfer")
	serverCmd.Flags().Duration("transport-grace", DefaultTransportGrace, "How long established channels survive a WebSocket drop before being closed (0 disables)")
	serverCmd.Flags().BoolP("reverse", "r", false, "Use reverse socks5 proxy")
	serverCmd.Flags().StringP("socks-host", "s", "127.0.0.1", "SOCKS5 server listen address for reverse proxy")
	serverCmd.Flags().IntP("socks-port", "p", 9870, "SOCKS5 server listen port for reverse proxy")
	serverCmd.Flags().StringP("socks-username", "n", "", "SOCKS5 username for authentication")
	serverCmd.Flags().StringP("socks-password", "w", "", "SOCKS5 password for authentication")
	serverCmd.Flags().BoolP("socks-nowait", "i", false, "Start the SOCKS server immediately")
	serverCmd.Flags().CountP("debug", "d", "Show debug logs (use -dd for trace logs)")
	serverCmd.Flags().StringP("api-key", "k", "", "Enable HTTP API with specified key")
	serverCmd.Flags().StringP("upstream-proxy", "x", "", "Upstream proxy (e.g., socks5://user:pass@127.0.0.1:1080 or http://user:pass@127.0.0.1:8080)")
	serverCmd.Flags().BoolP("fast-open", "f", false, "Assume connection success and allow data transfer immediately")
	serverCmd.Flags().Duration("connector-wait-provider", 5*time.Second, "How long connector requests wait for a provider to reconnect before failing")
	serverCmd.Flags().Bool("direct-enable", false, "Enable direct signaling/negotiation (experimental)")
	serverCmd.Flags().Bool("direct-rendezvous-udp", false, "Enable server-side UDP rendezvous (experimental)")
	serverCmd.Flags().String("direct-rendezvous-host", "", "UDP rendezvous listen host (default: ws-host)")
	serverCmd.Flags().Int("direct-rendezvous-port", 0, "UDP rendezvous listen port (default: ws-port)")
	serverCmd.Flags().StringArray("access-rule", nil, "Destination allow rule as ADDR:PORT (e.g. 192.168.1.0/24:22), repeatable; not allowed in API server mode")
	serverCmd.Flags().SortFlags = false

	cli.configureCommandHelp(clientCmd, cliHelpConfig{
		Overview:   "Use client for the local SOCKS endpoint in forward mode. In reverse deployments, client -r acts as the provider that exits through its local network.",
		KeyFlags:   []string{"token", "url", "reverse", "socks-port", "socks-host"},
		OtherFlags: []string{"connector-token", "legacy-token", "socks-username", "socks-password", "socks-no-wait", "no-reconnect", "retry-auth", "threads", "fast-open", "upstream-proxy", "no-env-proxy", "ech", "ech-config", "direct-mode", "direct-discovery", "direct-host-candidates", "stun-server", "direct-only-action", "direct-upnp", "direct-upnp-lease", "direct-upnp-keep", "direct-upnp-external-port", "access-rule", "protocol-version", "debug", "help"},
		Examples: []string{
			"# Forward proxy\nlinksocks client -t my_token -u ws://localhost:8765 -p 9870",
			"# Reverse provider\nlinksocks client -t my_token -u ws://localhost:8765 -r",
			"# Connector alias\nlinksocks connector -t connector_token -u ws://localhost:8765 -p 1180",
		},
	})
	cli.configureCommandHelp(providerCmd, cliHelpConfig{
		Overview:   "Provider shares this machine's outbound network: other machines send their traffic out through it, over the relay. Run it where the connections should be made.",
		KeyFlags:   []string{"token", "url"},
		OtherFlags: []string{"connector-token", "legacy-token", "no-reconnect", "retry-auth", "fast-open", "upstream-proxy", "no-env-proxy", "ech", "ech-config", "direct-mode", "direct-discovery", "direct-host-candidates", "stun-server", "direct-only-action", "direct-upnp", "direct-upnp-lease", "direct-upnp-keep", "direct-upnp-external-port", "access-rule", "protocol-version", "threads", "debug", "help"},
		Examples: []string{
			"# Offer this machine's network as an exit\nlinksocks provider -t my_token -u wss://l.zetx.tech",
			"# Register this provider's own connector token\nlinksocks provider -t provider_token -c connector_token -u wss://l.zetx.tech",
		},
	})
	cli.configureCommandHelp(connectorCmd, cliHelpConfig{
		Overview:   "Connector opens a local SOCKS5 and HTTP proxy port for traffic that leaves through the server, a relay's provider, or another machine. Add a connector token when it has to pair with one specific provider.",
		KeyFlags:   []string{"token", "url", "socks-port", "socks-host"},
		OtherFlags: []string{"socks-username", "socks-password", "socks-no-wait", "legacy-token", "no-reconnect", "retry-auth", "threads", "fast-open", "upstream-proxy", "no-env-proxy", "ech", "ech-config", "direct-mode", "direct-discovery", "direct-host-candidates", "stun-server", "direct-only-action", "direct-upnp", "direct-upnp-lease", "direct-upnp-keep", "direct-upnp-external-port", "access-rule", "protocol-version", "debug", "help"},
		Examples: []string{
			"# Send traffic out through the relay\nlinksocks connector -t my_token -u wss://l.zetx.tech -p 1080",
			"# Pair with one specific provider\nlinksocks connector -t connector_token -u wss://l.zetx.tech -p 1080",
		},
	})
	cli.configureCommandHelp(serverCmd, cliHelpConfig{
		Overview:   "Server starts the service other commands connect to: with a token it is the network exit for forward-proxy clients, and with -r it is the relay for providers, hosting the SOCKS5 entry in reverse and agent deployments.",
		KeyFlags:   []string{"token", "ws-host", "ws-port", "reverse", "socks-port", "socks-host"},
		OtherFlags: []string{"connector-token", "connector-autonomy", "socks-username", "socks-password", "socks-nowait", "api-key", "buffer-size", "upstream-proxy", "fast-open", "connector-wait-provider", "direct-enable", "direct-rendezvous-udp", "direct-rendezvous-host", "direct-rendezvous-port", "access-rule", "debug", "help"},
		Examples: []string{
			"# Forward relay\nlinksocks server -t my_token",
			"# Reverse proxy\nlinksocks server -t my_token -r -p 9870",
			"# Agent mode\nlinksocks server -t provider_token -c connector_token -r -p 9870",
			"# Autonomy mode\nlinksocks server -t provider_token -r -a",
		},
	})

	// Add commands to root
	cli.rootCmd.AddCommand(clientCmd, connectorCmd, providerCmd, serverCmd, webCmd, versionCmd, zone.NewCommand())
}

func (cli *CLI) configureCommandHelp(cmd *cobra.Command, config cliHelpConfig) {
	cmd.SetHelpFunc(func(current *cobra.Command, args []string) {
		out := current.OutOrStdout()

		if current.Short != "" {
			fmt.Fprintln(out, current.Short)
			fmt.Fprintln(out)
		}

		if config.Overview != "" {
			fmt.Fprintln(out, config.Overview)
			fmt.Fprintln(out)
		}

		fmt.Fprintln(out, "Usage:")
		fmt.Fprintf(out, "  %s\n", current.UseLine())

		for _, section := range []struct {
			title string
			flags []string
		}{
			{title: "Key flags", flags: config.KeyFlags},
			{title: "Other flags", flags: config.OtherFlags},
		} {
			usages := cli.flagUsages(current, section.flags)
			if usages == "" {
				continue
			}

			fmt.Fprintf(out, "\n%s:\n%s\n", section.title, usages)
		}

		if len(config.Examples) > 0 {
			fmt.Fprintln(out, "\nExamples:")
			for i, example := range config.Examples {
				if i > 0 {
					fmt.Fprintln(out)
				}
				fmt.Fprintln(out, indentBlock(strings.TrimSpace(example), "  "))
			}
		}
	})
}

func (cli *CLI) flagUsages(cmd *cobra.Command, flagNames []string) string {
	if len(flagNames) == 0 {
		return ""
	}
	flagSet := pflag.NewFlagSet(cmd.Name(), pflag.ContinueOnError)
	flagSet.SortFlags = false

	for _, name := range flagNames {
		if flag := cmd.Flags().Lookup(name); flag != nil {
			flagSet.AddFlag(flag)
		}
	}

	return strings.TrimRight(flagSet.FlagUsagesWrapped(100), "\n")
}

func indentBlock(text, prefix string) string {
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		lines[i] = prefix + line
	}
	return strings.Join(lines, "\n")
}

// parseProxy parses a proxy URL and returns address, username, password, and proxy type
func parseProxy(proxyURL string) (address, username, password string, proxyType ProxyType, err error) {
	if proxyURL == "" {
		return "", "", "", ProxyTypeNone, nil
	}

	u, err := url.Parse(proxyURL)
	if err != nil {
		return "", "", "", ProxyTypeNone, fmt.Errorf("invalid proxy URL: %w", err)
	}

	switch u.Scheme {
	case "socks5":
		proxyType = ProxyTypeSocks5
	case "http", "https":
		proxyType = ProxyTypeHTTP
	default:
		return "", "", "", ProxyTypeNone, fmt.Errorf("unsupported proxy scheme: %s (supported: socks5, http)", u.Scheme)
	}

	// Get authentication info
	if u.User != nil {
		username = u.User.Username()
		password, _ = u.User.Password()
	}

	// Rebuild address (without auth info)
	address = fmt.Sprintf("%s:%s", u.Hostname(), u.Port())
	if u.Port() == "" {
		if proxyType == ProxyTypeSocks5 {
			address = fmt.Sprintf("%s:1080", u.Hostname()) // Default SOCKS5 port
		} else {
			address = fmt.Sprintf("%s:8080", u.Hostname()) // Default HTTP proxy port
		}
	}

	return address, username, password, proxyType, nil
}

// parseAccessRules parses repeated --access-rule flags of the form
// "ADDR:PORT", e.g. "192.168.1.0/24:22" or "192.168.1.1-192.168.2.255:22-100".
func parseAccessRules(cmd *cobra.Command) ([]AccessRule, error) {
	raw, err := cmd.Flags().GetStringArray("access-rule")
	if err != nil {
		return nil, err
	}
	rules := make([]AccessRule, 0, len(raw))
	for _, s := range raw {
		rule, err := parseAccessRuleSpec(s)
		if err != nil {
			return nil, err
		}
		rules = append(rules, rule)
	}
	return rules, nil
}

// parseAccessRuleSpec parses a single "ADDR:PORT" allow entry. The address
// part accepts a CIDR, bare IP, or range ("192.168.1.1-255"); the port part a
// single port or a "lo-hi" range.
func parseAccessRuleSpec(spec string) (AccessRule, error) {
	sep := strings.LastIndex(spec, ":")
	if sep <= 0 || sep == len(spec)-1 {
		return AccessRule{}, fmt.Errorf("invalid --access-rule %q: want ADDR:PORT", spec)
	}
	addrSpec := strings.TrimSpace(spec[:sep])
	portSpec := strings.TrimSpace(spec[sep+1:])
	if _, err := parseAddrSpec(addrSpec); err != nil {
		return AccessRule{}, fmt.Errorf("invalid --access-rule %q: %w", spec, err)
	}
	rule := AccessRule{Addrs: []string{addrSpec}}
	if lo, hi, ok := strings.Cut(portSpec, "-"); ok {
		loPort, err1 := strconv.Atoi(strings.TrimSpace(lo))
		hiPort, err2 := strconv.Atoi(strings.TrimSpace(hi))
		if err1 != nil || err2 != nil || loPort < 1 || hiPort > 65535 || hiPort < loPort {
			return AccessRule{}, fmt.Errorf("invalid --access-rule %q: bad port range %q", spec, portSpec)
		}
		rule.Ports = append(rule.Ports, PortRange(loPort, hiPort))
	} else {
		p, err := strconv.Atoi(portSpec)
		if err != nil || p < 1 || p > 65535 {
			return AccessRule{}, fmt.Errorf("invalid --access-rule %q: bad port %q", spec, portSpec)
		}
		rule.Ports = append(rule.Ports, SinglePort(p))
	}
	return rule, nil
}

func (cli *CLI) runClient(cmd *cobra.Command, args []string) error {
	// Get flags and environment variables
	var err error

	token, _ := cmd.Flags().GetString("token")
	connectorToken, _ := cmd.Flags().GetString("connector-token")
	token = resolveStringFlagEnv(cmd, "token", "LINKSOCKS_TOKEN", token)
	connectorToken = resolveStringFlagEnv(cmd, "connector-token", "LINKSOCKS_CONNECTOR_TOKEN", connectorToken)
	legacyToken, _ := cmd.Flags().GetBool("legacy-token")

	url, _ := cmd.Flags().GetString("url")
	url = resolveStringFlagEnv(cmd, "url", "LINKSOCKS_URL", url)

	reverse, _ := cmd.Flags().GetBool("reverse")
	socksHost, _ := cmd.Flags().GetString("socks-host")
	socksPort, _ := cmd.Flags().GetInt("socks-port")
	socksHost, socksPort, err = resolveAddressFlagEnv(cmd, "socks-host", "LINKSOCKS_SOCKS_HOST", socksHost, "socks-port", "LINKSOCKS_SOCKS_PORT", socksPort)
	if err != nil {
		return err
	}

	socksUsername, _ := cmd.Flags().GetString("socks-username")
	socksPassword, _ := cmd.Flags().GetString("socks-password")
	socksUsername = resolveStringFlagEnv(cmd, "socks-username", "LINKSOCKS_SOCKS_USERNAME", socksUsername)
	socksPassword = resolveStringFlagEnv(cmd, "socks-password", "LINKSOCKS_SOCKS_PASSWORD", socksPassword)

	socksNoWait, _ := cmd.Flags().GetBool("socks-no-wait")
	noReconnect, _ := cmd.Flags().GetBool("no-reconnect")
	transportGrace, _ := cmd.Flags().GetDuration("transport-grace")
	retryAuth, _ := cmd.Flags().GetBool("retry-auth")
	retryAuth, err = resolveBoolFlagEnv(cmd, "retry-auth", "LINKSOCKS_RETRY_AUTH", retryAuth)
	if err != nil {
		return err
	}
	debug, _ := cmd.Flags().GetCount("debug")
	threads, _ := cmd.Flags().GetInt("threads")

	// Get new flags
	upstreamProxy, _ := cmd.Flags().GetString("upstream-proxy")
	upstreamProxy = resolveStringFlagEnv(cmd, "upstream-proxy", "LINKSOCKS_UPSTREAM_PROXY", upstreamProxy)
	fastOpen, _ := cmd.Flags().GetBool("fast-open")
	fastOpen, err = resolveBoolFlagEnv(cmd, "fast-open", "LINKSOCKS_FASTOPEN", fastOpen)
	if err != nil {
		return err
	}
	noEnvProxy, _ := cmd.Flags().GetBool("no-env-proxy")

	echRaw, _ := cmd.Flags().GetString("ech")
	echRaw = resolveStringFlagEnv(cmd, "ech", "LINKSOCKS_ECH", echRaw)
	echMode, err := ParseECHMode(echRaw)
	if err != nil {
		return err
	}
	echConfigRaw, _ := cmd.Flags().GetString("ech-config")
	echConfigRaw = resolveStringFlagEnv(cmd, "ech-config", "LINKSOCKS_ECH_CONFIG", echConfigRaw)
	echConfig, err := ParseECHConfig(echConfigRaw)
	if err != nil {
		return err
	}

	protocolVersionRaw, _ := cmd.Flags().GetString("protocol-version")
	protocolVersion, err := ParseProtocolGeneration(protocolVersionRaw)
	if err != nil {
		return err
	}

	directModeRaw, _ := cmd.Flags().GetString("direct-mode")
	directDiscoveryRaw, _ := cmd.Flags().GetString("direct-discovery")
	directHostCandsRaw, _ := cmd.Flags().GetString("direct-host-candidates")
	stunServers, _ := cmd.Flags().GetStringArray("stun-server")
	directOnlyActionRaw, _ := cmd.Flags().GetString("direct-only-action")
	directUPnP, _ := cmd.Flags().GetBool("direct-upnp")
	directUPnPLease, _ := cmd.Flags().GetDuration("direct-upnp-lease")
	directUPnPKeep, _ := cmd.Flags().GetBool("direct-upnp-keep")
	directUPnPExtPort, _ := cmd.Flags().GetInt("direct-upnp-external-port")

	directMode, err := ParseDirectMode(directModeRaw)
	if err != nil {
		return err
	}
	directDiscovery, err := ParseDirectDiscovery(directDiscoveryRaw)
	if err != nil {
		return err
	}
	directOnlyAction, err := ParseDirectOnlyAction(directOnlyActionRaw)
	if err != nil {
		return err
	}
	directHostCands, err := ParseDirectHostCandidatesMode(directHostCandsRaw)
	if err != nil {
		return err
	}

	// Parse proxy URL
	proxyAddr, proxyUser, proxyPass, proxyType, err := parseProxy(upstreamProxy)
	if err != nil {
		return err
	}

	// Warn about UDP not being supported with HTTP proxy
	if proxyType == ProxyTypeHTTP {
		fmt.Fprintln(os.Stderr, "Warning: HTTP proxy does not support UDP forwarding")
	}

	// Setup logging
	logger := cli.initLogging(debug)

	if directMode != DirectModeRelayOnly {
		logger.Debug().
			Str("direct_mode", string(directMode)).
			Str("direct_discovery", string(directDiscovery)).
			Str("direct_host_candidates", string(directHostCands)).
			Strs("stun_servers", stunServers).
			Str("direct_only_action", string(directOnlyAction)).
			Msg("Direct mode configured")
	}

	// Create client instance with options
	clientOpt := DefaultClientOption().
		WithWSURL(url).
		WithReverse(reverse).
		WithSocksHost(socksHost).
		WithSocksPort(socksPort).
		WithSocksWaitServer(!socksNoWait).
		WithReconnect(!noReconnect).
		WithTransportGrace(transportGrace).
		WithRetryAuthFailure(retryAuth).
		WithLogger(logger).
		WithThreads(threads).
		WithNoEnvProxy(noEnvProxy).
		WithECH(echMode).
		WithECHConfig(echConfig).
		WithProtocolVersion(protocolVersion).
		WithDirectMode(directMode).
		WithDirectDiscovery(directDiscovery).
		WithStunServers(stunServers).
		WithDirectOnlyAction(directOnlyAction).
		WithDirectHostCandidatesMode(directHostCands).
		WithDirectUPnP(directUPnP).
		WithDirectUPnPLease(directUPnPLease).
		WithDirectUPnPKeep(directUPnPKeep).
		WithDirectUPnPExtPort(directUPnPExtPort)

	// A connector token on the connector command is a shared secret between
	// this connector and its provider: the relay receives only a derived
	// handle, and every sealed channel authenticates the provider against a
	// key derived from the same secret before any destination is sent. The
	// plain client command keeps literal-token semantics.
	if cmd.Name() == "connector" && !legacyToken && token != "" {
		if protocolMajor(protocolVersion) != protocolMajor(ProtocolVersionV2) {
			logger.Warn().Msg("Connector secret with protocol V1: the relay can read this channel; use V2 for end-to-end authenticated channels")
		}
		clientOpt.WithConnectorTokenSecret(token)
	}

	// Add new options
	if proxyAddr != "" {
		clientOpt.WithUpstreamProxy(proxyAddr).
			WithUpstreamAuth(proxyUser, proxyPass).
			WithUpstreamProxyType(proxyType)
	}
	if fastOpen {
		clientOpt.WithFastOpen(true)
	}

	// Add authentication options if provided
	if socksUsername != "" {
		clientOpt.WithSocksUsername(socksUsername)
	}
	if socksPassword != "" {
		clientOpt.WithSocksPassword(socksPassword)
	}

	// Map --access-rule to the entry (local SOCKS) or dial (outbound) side by role
	rules, err := parseAccessRules(cmd)
	if err != nil {
		return err
	}
	if len(rules) > 0 {
		ac, err := NewAccessControl(rules)
		if err != nil {
			return err
		}
		if cmd.Name() == "provider" || (cmd.Name() == "client" && reverse) {
			clientOpt.WithDialAccessControl(ac)
		} else {
			clientOpt.WithEntryAccessControl(ac)
		}
	}

	client := NewLinkSocksClient(token, clientOpt)
	defer client.Close()

	if err := client.WaitReady(cmd.Context(), 0); err != nil {
		return err
	}

	// Add connector token if provided. On provider and connector commands the
	// token is a shared secret by default: the relay only receives a derived
	// handle. --legacy-token (or the plain client command) keeps the literal
	// token semantics used when the server itself configured the token.
	if connectorToken != "" && reverse {
		var useToken string
		var err error
		if legacyToken || cmd.Name() == "client" {
			useToken, err = client.AddConnector(connectorToken)
		} else {
			useToken, err = client.AddConnectorSecret(connectorToken)
		}
		if err != nil {
			logger.Fatal().Err(err).Msg("Failed to add connector token")
			return nil
		}
		logger.Info().Str("connector_token", useToken).Msg("Connector token added successfully")
		if !legacyToken && cmd.Name() != "client" {
			logger.Info().Msg("Hand this token to the connector; the relay only stores a derived handle for it")
		}
	}

	// Wait for either client error or context cancellation
	select {
	case <-cmd.Context().Done():
		logger.Info().Msg("Shutting down client...")
		client.Close()
		// Allow time for log messages to be written before exit
		time.Sleep(100 * time.Millisecond)
		return cmd.Context().Err()
	case err := <-client.errors:
		logger.Error().Msgf("Exit due to error: %s", err.Error())
		// Ensure log messages are written before termination
		time.Sleep(100 * time.Millisecond)
		return err
	}
}

func (cli *CLI) runServer(cmd *cobra.Command, args []string) error {
	// Get flags and environment variables
	var err error

	token, _ := cmd.Flags().GetString("token")
	connectorToken, _ := cmd.Flags().GetString("connector-token")
	token = resolveStringFlagEnv(cmd, "token", "LINKSOCKS_TOKEN", token)
	connectorToken = resolveStringFlagEnv(cmd, "connector-token", "LINKSOCKS_CONNECTOR_TOKEN", connectorToken)

	wsHost, _ := cmd.Flags().GetString("ws-host")
	wsPort, _ := cmd.Flags().GetInt("ws-port")
	wsHost, wsPort, err = resolveAddressFlagEnv(cmd, "ws-host", "LINKSOCKS_WEBSOCKET_HOST", wsHost, "ws-port", "LINKSOCKS_WEBSOCKET_PORT", wsPort)
	if err != nil {
		return err
	}

	reverse, _ := cmd.Flags().GetBool("reverse")
	socksHost, _ := cmd.Flags().GetString("socks-host")
	socksPort, _ := cmd.Flags().GetInt("socks-port")
	socksHost, socksPort, err = resolveAddressFlagEnv(cmd, "socks-host", "LINKSOCKS_SOCKS_HOST", socksHost, "socks-port", "LINKSOCKS_SOCKS_PORT", socksPort)
	if err != nil {
		return err
	}

	socksUsername, _ := cmd.Flags().GetString("socks-username")
	socksPassword, _ := cmd.Flags().GetString("socks-password")
	socksUsername = resolveStringFlagEnv(cmd, "socks-username", "LINKSOCKS_SOCKS_USERNAME", socksUsername)
	socksPassword = resolveStringFlagEnv(cmd, "socks-password", "LINKSOCKS_SOCKS_PASSWORD", socksPassword)

	debug, _ := cmd.Flags().GetCount("debug")
	apiKey, _ := cmd.Flags().GetString("api-key")
	apiKey = resolveStringFlagEnv(cmd, "api-key", "LINKSOCKS_API_KEY", apiKey)
	connectorAutonomy, _ := cmd.Flags().GetBool("connector-autonomy")
	connectorAutonomy, err = resolveBoolFlagEnv(cmd, "connector-autonomy", "LINKSOCKS_CONNECTOR_AUTONOMY", connectorAutonomy)
	if err != nil {
		return err
	}
	bufferSize, _ := cmd.Flags().GetInt("buffer-size")
	transportGrace, _ := cmd.Flags().GetDuration("transport-grace")

	// Get new flags
	upstreamProxy, _ := cmd.Flags().GetString("upstream-proxy")
	upstreamProxy = resolveStringFlagEnv(cmd, "upstream-proxy", "LINKSOCKS_UPSTREAM_PROXY", upstreamProxy)
	fastOpen, _ := cmd.Flags().GetBool("fast-open")
	fastOpen, err = resolveBoolFlagEnv(cmd, "fast-open", "LINKSOCKS_FASTOPEN", fastOpen)
	if err != nil {
		return err
	}
	connectorWaitProvider, _ := cmd.Flags().GetDuration("connector-wait-provider")
	directEnable, _ := cmd.Flags().GetBool("direct-enable")
	directRendezvousUDP, _ := cmd.Flags().GetBool("direct-rendezvous-udp")
	directRendezvousHost, _ := cmd.Flags().GetString("direct-rendezvous-host")
	directRendezvousPort, _ := cmd.Flags().GetInt("direct-rendezvous-port")

	// Parse proxy URL
	proxyAddr, proxyUser, proxyPass, proxyType, err := parseProxy(upstreamProxy)
	if err != nil {
		return err
	}

	// Warn about UDP not being supported with HTTP proxy
	if proxyType == ProxyTypeHTTP {
		fmt.Fprintln(os.Stderr, "Warning: HTTP proxy does not support UDP forwarding")
	}

	// Setup logging
	logger := cli.initLogging(debug)
	if directEnable {
		logger.Info().Msg("Direct signaling enabled")
	}

	// Create server options
	serverOpt := DefaultServerOption().
		WithWSHost(wsHost).
		WithWSPort(wsPort).
		WithSocksHost(socksHost).
		WithConnectorWait(connectorWaitProvider).
		WithTransportGrace(transportGrace).
		WithLogger(logger).
		WithBufferSize(bufferSize).
		WithDirectEnable(directEnable).
		WithDirectRendezvousUDP(directRendezvousUDP).
		WithDirectRendezvousHost(directRendezvousHost).
		WithDirectRendezvousPort(directRendezvousPort)

	// Add new options
	if proxyAddr != "" {
		serverOpt.WithUpstreamProxy(proxyAddr).
			WithUpstreamAuth(proxyUser, proxyPass).
			WithUpstreamProxyType(proxyType)
	}
	if fastOpen {
		serverOpt.WithFastOpen(true)
	}

	// Add API key if provided
	if apiKey != "" {
		serverOpt.WithAPI(apiKey)
	}

	// Access control rules: dial side in forward mode, per-token entry in reverse mode
	rules, err := parseAccessRules(cmd)
	if err != nil {
		return err
	}
	if apiKey != "" && len(rules) > 0 {
		return fmt.Errorf("--access-rule is not allowed in API server mode; configure access control through the HTTP API")
	}
	var tokenAC *AccessControl
	if len(rules) > 0 {
		ac, err := NewAccessControl(rules)
		if err != nil {
			return err
		}
		if !reverse {
			serverOpt.WithDialAccessControl(ac)
		} else {
			tokenAC = ac
		}
	}

	// Create server instance
	server := NewLinkSocksServer(serverOpt)

	// Skip token operations if API key is provided
	if apiKey == "" {
		// Add token based on mode
		if reverse {
			result, err := server.AddReverseToken(&ReverseTokenOptions{
				Token:                token,
				Port:                 socksPort,
				Username:             socksUsername,
				Password:             socksPassword,
				AllowManageConnector: connectorAutonomy,
				AccessControl:        tokenAC,
			})
			if err != nil {
				return fmt.Errorf("failed to add reverse token: %w", err)
			}
			useToken := result.Token
			port := result.Port
			if port == 0 {
				return fmt.Errorf("cannot allocate SOCKS5 port: %s:%d", socksHost, socksPort)
			}

			var useConnectorToken string
			if !connectorAutonomy {
				var err error
				useConnectorToken, err = server.AddConnectorToken(connectorToken, useToken)
				if err != nil {
					return fmt.Errorf("failed to add connector token: %w", err)
				}
			}

			logger.Info().Msg("Configuration:")
			logger.Info().Msg("  Mode: reverse proxy (SOCKS5 on server -> client -> network)")
			logger.Info().Msgf("  Token: %s", useToken)
			logger.Info().Msgf("  SOCKS5 port: %d", port)
			if !connectorAutonomy {
				logger.Info().Msgf("  Connector Token: %s", useConnectorToken)
			}
			if socksUsername != "" && socksPassword != "" {
				logger.Info().Msgf("  SOCKS5 username: %s", socksUsername)
			}
			if connectorAutonomy {
				logger.Info().Msg("  Connector autonomy: enabled")
			}
		} else {
			useToken, err := server.AddForwardToken(token)
			if err != nil {
				return fmt.Errorf("failed to add forward token: %w", err)
			}
			logger.Info().Msg("Configuration:")
			logger.Info().Msg("  Mode: forward proxy (SOCKS5 on client -> server -> network)")
			logger.Info().Msgf("  Token: %s", useToken)
		}
	}

	if err := server.WaitReady(cmd.Context(), 0); err != nil {
		return err
	}

	// Wait for either server error or context cancellation
	select {
	case <-cmd.Context().Done():
		logger.Info().Msg("Shutting down server...")
		server.Close()
		// Allow time for log messages to be written before exit
		time.Sleep(100 * time.Millisecond)
		return cmd.Context().Err()
	case err := <-server.errors:
		logger.Error().Err(err).Msg("Server error occurred")
		// Ensure log messages are written before termination
		time.Sleep(100 * time.Millisecond)
		return err
	}
}

// initLogging sets up zerolog with appropriate level
func (cli *CLI) initLogging(debug int) zerolog.Logger {
	// Set global log level
	switch debug {
	case 0:
		zerolog.SetGlobalLevel(zerolog.InfoLevel)
	case 1:
		zerolog.SetGlobalLevel(zerolog.DebugLevel)
	default:
		zerolog.SetGlobalLevel(zerolog.TraceLevel)
	}

	// Create synchronized console writer
	output := zerolog.ConsoleWriter{
		Out:        zerolog.SyncWriter(os.Stdout),
		TimeFormat: time.RFC3339,
	}

	// Return configured logger
	return zerolog.New(output).With().Timestamp().Logger()
}

// ReportError prints a command error on the console writer the commands use,
// so a failed run ends with the same timestamped line format as its logs
// instead of the standard library's date format.
func ReportError(err error) {
	if err == nil {
		return
	}
	output := zerolog.ConsoleWriter{
		Out:        zerolog.SyncWriter(os.Stderr),
		TimeFormat: time.RFC3339,
	}
	logger := zerolog.New(output).With().Timestamp().Logger()
	logger.Error().Msg(err.Error())
}

func (cli *CLI) applyEnvModeAlias() {
	os.Args = resolveEnvModeCommand(os.Args, os.Getenv("LINKSOCKS_MODE"))
}

func resolveEnvModeCommand(args []string, mode string) []string {
	if len(args) > 1 && !strings.HasPrefix(args[1], "-") {
		return args
	}

	mode = strings.TrimSpace(strings.ToLower(mode))
	if mode == "" {
		return args
	}

	var command string
	switch mode {
	case "client", "forward":
		command = "client"
	case "connector":
		command = "connector"
	case "provider", "reverse":
		command = "provider"
	case "server":
		command = "server"
	default:
		return args
	}

	return append([]string{args[0], command}, args[1:]...)
}

func resolveStringFlagEnv(cmd *cobra.Command, flagName, envName, current string) string {
	if cmd.Flags().Changed(flagName) {
		return current
	}

	envValue := strings.TrimSpace(os.Getenv(envName))
	if envValue == "" {
		return current
	}

	return envValue
}

func resolveIntFlagEnv(cmd *cobra.Command, flagName, envName string, current int) (int, error) {
	if cmd.Flags().Changed(flagName) {
		return current, nil
	}

	envValue := strings.TrimSpace(os.Getenv(envName))
	if envValue == "" {
		return current, nil
	}

	parsedValue, err := strconv.Atoi(envValue)
	if err != nil {
		return 0, fmt.Errorf("invalid %s: %q", envName, envValue)
	}

	return parsedValue, nil
}

func resolveBoolFlagEnv(cmd *cobra.Command, flagName, envName string, current bool) (bool, error) {
	if cmd.Flags().Changed(flagName) {
		return current, nil
	}

	envValue := strings.TrimSpace(os.Getenv(envName))
	if envValue == "" {
		return current, nil
	}

	parsedValue, err := strconv.ParseBool(envValue)
	if err != nil {
		return false, fmt.Errorf("invalid %s: %q", envName, envValue)
	}

	return parsedValue, nil
}

func resolveAddressFlagEnv(cmd *cobra.Command, hostFlag, hostEnv, host string, portFlag, portEnv string, port int) (string, int, error) {
	host = resolveStringFlagEnv(cmd, hostFlag, hostEnv, host)
	port, err := resolveIntFlagEnv(cmd, portFlag, portEnv, port)
	if err != nil {
		return "", 0, err
	}

	return host, port, nil
}

// Add new runProvider function that forces the reverse flag to true
func (cli *CLI) runProvider(cmd *cobra.Command, args []string) error {
	// Force set reverse flag to true
	cmd.Flags().Set("reverse", "true")
	return cli.runClient(cmd, args)
}
