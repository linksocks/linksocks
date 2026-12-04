package tests

import (
	"fmt"
	"net"
	"os"

	"github.com/rs/zerolog"
)

// hasIPv6Support checks if IPv6 is supported on the system
func hasIPv6Support() bool {
	conn, err := net.Dial("udp6", "[::1]:0")
	if err != nil {
		return false
	}
	conn.Close()
	return true
}

// getFreePort returns a free port number
func getFreePort() (int, error) {
	// Bind on IPv4 wildcard to match the address family servers actually use
	// (0.0.0.0). "localhost" can resolve to ::1, whose port space is disjoint
	// from the IPv4 one the servers bind to, causing false "free" ports.
	l, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		return 0, err
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port, nil
}

func getFreeTCPUDPPort() (int, error) {
	var lastErr error
	for i := 0; i < 32; i++ {
		udp, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			return 0, err
		}
		port := udp.LocalAddr().(*net.UDPAddr).Port
		tcp, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4zero, Port: port})
		if err == nil {
			tcp.Close()
			udp.Close()
			return port, nil
		}
		lastErr = err
		udp.Close()
	}
	return 0, fmt.Errorf("unable to find a shared TCP and UDP port: %w", lastErr)
}

// createPrefixedLogger creates a zerolog.Logger with customized level prefixes
func createPrefixedLogger(prefix string) zerolog.Logger {
	return createPrefixedLoggerWithLevel(prefix, zerolog.InfoLevel)
}

// createPrefixedLoggerWithLevel creates a zerolog.Logger with customized level prefixes and specified log level
func createPrefixedLoggerWithLevel(prefix string, level zerolog.Level) zerolog.Logger {
	return zerolog.New(zerolog.ConsoleWriter{
		Out: os.Stdout,
		FormatLevel: func(i interface{}) string {
			logLevel := i.(string)
			switch logLevel {
			case "trace":
				return fmt.Sprintf("%s TRC", prefix)
			case "debug":
				return fmt.Sprintf("%s DBG", prefix)
			case "info":
				return fmt.Sprintf("%s INF", prefix)
			case "warn":
				return fmt.Sprintf("%s WRN", prefix)
			case "error":
				return fmt.Sprintf("%s ERR", prefix)
			default:
				return fmt.Sprintf("%s %s", prefix, logLevel[:3])
			}
		},
	}).Level(level).With().Timestamp().Logger()
}
