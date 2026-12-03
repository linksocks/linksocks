package tests

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"sync"
	"time"
)

// startUDPEchoServer starts a UDP echo server (IPv4 or IPv6) and returns both IP and domain-based addresses
func startUDPEchoServer(useIPv6 bool) (string, string, func(), error) {
	primaryNetwork := "udp4"
	primaryIP := net.IPv4(127, 0, 0, 1)
	secondaryNetwork := "udp6"
	secondaryIP := net.IPv6loopback
	if useIPv6 {
		if !hasIPv6Support() {
			return "", "", nil, fmt.Errorf("IPv6 not supported")
		}
		primaryNetwork, secondaryNetwork = secondaryNetwork, primaryNetwork
		primaryIP, secondaryIP = secondaryIP, primaryIP
	}

	primary, err := net.ListenUDP(primaryNetwork, &net.UDPAddr{IP: primaryIP})
	if err != nil {
		return "", "", nil, err
	}
	port := primary.LocalAddr().(*net.UDPAddr).Port
	conns := []*net.UDPConn{primary}
	if hasIPv6Support() {
		secondary, err := net.ListenUDP(secondaryNetwork, &net.UDPAddr{IP: secondaryIP, Port: port})
		if err != nil {
			_ = primary.Close()
			return "", "", nil, fmt.Errorf("start dual-stack UDP echo listener: %w", err)
		}
		conns = append(conns, secondary)
	}

	ip := primaryIP.String()
	ipAddr := ip
	if primaryNetwork == "udp6" {
		ipAddr = fmt.Sprintf("[%s]", ip)
	}
	ipBasedAddr := fmt.Sprintf("%s:%d", ipAddr, port)
	domainBasedAddr := fmt.Sprintf("localhost:%d", port)

	done := make(chan struct{})
	for _, conn := range conns {
		go func(conn *net.UDPConn) {
			defer conn.Close()
			buf := make([]byte, 1024)
			for {
				select {
				case <-done:
					return
				default:
					n, remoteAddr, err := conn.ReadFromUDP(buf)
					if err != nil {
						select {
						case <-done:
							return
						default:
							continue
						}
					}
					_, _ = conn.WriteToUDP(buf[:n], remoteAddr)
				}
			}
		}(conn)
	}

	cleanup := func() {
		close(done)
		for _, conn := range conns {
			_ = conn.Close()
		}
	}

	return ipBasedAddr, domainBasedAddr, cleanup, nil
}

// startTestHTTPServer starts a test HTTP server that returns 204 for /generate_204
func startTestHTTPServer(useIPv6 bool) (string, func(), error) {
	port, err := getFreePort()
	if err != nil {
		return "", nil, err
	}

	ip := "127.0.0.1"
	if useIPv6 {
		ip = "::1"
	}

	addr := fmt.Sprintf("%s:%d", ip, port)
	if useIPv6 {
		addr = fmt.Sprintf("[%s]:%d", ip, port)
	}

	server := &http.Server{
		Addr: addr,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/generate_204" {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}),
	}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		if err := server.ListenAndServe(); err != http.ErrServerClosed {
			TestLogger.Error().Err(err).Msg("HTTP server error")
		}
	}()

	// Wait for server to start
	urlAddr := fmt.Sprintf("http://%s/generate_204", addr)
	var startupErr error
	for i := 0; i < 10; i++ {
		if _, err := http.Get(urlAddr); err == nil {
			startupErr = nil
			break
		}
		startupErr = err
		time.Sleep(100 * time.Millisecond)
	}
	if startupErr != nil {
		return "", nil, fmt.Errorf("server failed to start: %w", startupErr)
	}

	cleanup := func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		server.Shutdown(ctx)
		wg.Wait()
	}

	return urlAddr, cleanup, nil
}
