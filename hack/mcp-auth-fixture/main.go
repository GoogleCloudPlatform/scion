package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/GoogleCloudPlatform/scion/hack/mcp-auth-fixture/fixture"
)

func main() {
	var (
		listenAddr      = flag.String("listen", "127.0.0.1:18540", "Loopback listen address for public fixture routes (OAuth + MCP)")
		adminListenAddr = flag.String("admin-listen", "127.0.0.1:18542", "Loopback-only listen address for executor admin routes (/healthz, /receipts, /reset); empty to disable")
		baseURL         = flag.String("base-url", "http://127.0.0.1:18540", "Externally reachable run-specific base URL B")
		callbackPort    = flag.Int("callback-port", fixture.DefaultCallbackPort, "Preregistered native callback port N (http://localhost:N/callback)")
		clientID        = flag.String("client-id", fixture.DefaultClientID, "Preregistered public OAuth client ID")
		runID           = flag.String("run-id", "", "Run identifier (auto-generated if empty)")
		credentialsFile = flag.String("credentials-file", "", "Path to write 0600 JSON manifest of run-generated synthetic credentials")
		receiptsFile    = flag.String("receipts-file", "", "Path to append 0600 JSONL sanitized evidence receipts")
		secureCookies   = flag.String("secure-cookies", "auto", "Cookie Secure attribute: auto (true for https base-url), true, or false")
		userAPwStdin    = flag.Bool("user-a-password-stdin", false, "Read user-a password from stdin (rejects empty input; random by default)")
	)
	flag.Parse()

	if err := requireLoopbackAddr(*listenAddr, "--listen"); err != nil {
		log.Fatalf("invalid configuration: %v", err)
	}
	if *adminListenAddr != "" {
		if err := requireLoopbackAddr(*adminListenAddr, "--admin-listen"); err != nil {
			log.Fatalf("invalid configuration: %v", err)
		}
	}

	var securePtr *bool
	switch strings.ToLower(strings.TrimSpace(*secureCookies)) {
	case "auto", "":
		securePtr = nil
	case "true":
		v := true
		securePtr = &v
	case "false":
		v := false
		securePtr = &v
	default:
		log.Fatalf("invalid --secure-cookies value %q (want auto, true, or false)", *secureCookies)
	}

	var userAPassword string
	if *userAPwStdin {
		var err error
		userAPassword, err = readUserAPasswordFromReader(os.Stdin)
		if err != nil {
			log.Fatalf("invalid configuration: %v", err)
		}
	}

	fx, err := fixture.New(fixture.Config{
		BaseURL:         *baseURL,
		CallbackPort:    *callbackPort,
		ClientID:        *clientID,
		RunID:           *runID,
		SecureCookies:   securePtr,
		CredentialsFile: *credentialsFile,
		ReceiptsFile:    *receiptsFile,
		UserAPassword:   userAPassword,
	})
	if err != nil {
		log.Fatalf("initialize fixture: %v", err)
	}

	pubSrv := &http.Server{
		Addr:              *listenAddr,
		Handler:           fx.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	pubLn, err := net.Listen("tcp", *listenAddr)
	if err != nil {
		log.Fatalf("listen %s: %v", *listenAddr, err)
	}

	var adminSrv *http.Server
	var adminLn net.Listener
	if *adminListenAddr != "" {
		adminSrv = &http.Server{
			Addr:              *adminListenAddr,
			Handler:           fx.AdminHandler(),
			ReadHeaderTimeout: 10 * time.Second,
		}
		adminLn, err = net.Listen("tcp", *adminListenAddr)
		if err != nil {
			_ = pubLn.Close()
			log.Fatalf("listen admin %s: %v", *adminListenAddr, err)
		}
	}

	cfg := fx.Config()
	log.Printf("mcp-auth-fixture ready run_id=%s listen=%s admin_listen=%s base_url=%s issuer=%s resource=%s client_id=%s redirect_uri=%s credentials_file=%q receipts_file=%q",
		fx.RunID(), pubLn.Addr().String(), addrOrNone(adminLn), cfg.BaseURL, cfg.Issuer(), cfg.Resource(), cfg.ClientID, cfg.RedirectURI(), cfg.CredentialsFile, cfg.ReceiptsFile)

	errCh := make(chan error, 2)
	go func() {
		if err := pubSrv.Serve(pubLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- fmt.Errorf("public server: %w", err)
		}
	}()
	if adminSrv != nil {
		go func() {
			if err := adminSrv.Serve(adminLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errCh <- fmt.Errorf("admin server: %w", err)
			}
		}()
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	select {
	case sig := <-sigCh:
		log.Printf("received signal %s; shutting down", sig)
	case err := <-errCh:
		log.Printf("server error: %v; shutting down", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = pubSrv.Shutdown(ctx)
	if adminSrv != nil {
		_ = adminSrv.Shutdown(ctx)
	}
}

func requireLoopbackAddr(addr, flagName string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("%s must be host:port: %w", flagName, err)
	}
	if host == "localhost" {
		return nil
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("%s must bind to a loopback address (127.0.0.1, ::1, or localhost), got %q", flagName, host)
	}
	return nil
}

func readUserAPasswordFromReader(r io.Reader) (string, error) {
	raw, err := io.ReadAll(io.LimitReader(r, 4096))
	if err != nil {
		return "", fmt.Errorf("read --user-a-password-stdin: %w", err)
	}
	pw := strings.TrimRight(string(raw), "\r\n")
	if strings.TrimSpace(pw) == "" {
		return "", errors.New("--user-a-password-stdin received empty input")
	}
	return pw, nil
}

func addrOrNone(ln net.Listener) string {
	if ln == nil {
		return "disabled"
	}
	return ln.Addr().String()
}
