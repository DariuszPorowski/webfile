package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"webfile/internal/config"
)

// healthcheckMain probes the local broker listener for container and service
// managers. It reads only public configuration and never sends credentials.
func healthcheckMain(args []string) {
	flags := flag.NewFlagSet("healthcheck", flag.ExitOnError)
	configPath := flags.String("config", "webfile.json", "path to configuration file")
	publicURL := flags.String("public-url", "", "externally visible URL passed to serve; derives the base path")
	basePath := flags.String("base-path", "", "externally visible URL path prefix passed to serve")
	timeout := flags.Duration("timeout", 5*time.Second, "maximum time to wait for the health response")
	_ = flags.Parse(args)

	cfg, err := config.Load(*configPath)
	if err == nil {
		var mountPath string
		_, mountPath, _, err = resolvePublicAddress(*publicURL, *basePath, nil)
		if err == nil {
			ctx, cancel := context.WithTimeout(context.Background(), *timeout)
			err = checkHealth(ctx, cfg, mountPath)
			cancel()
		}
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "webfile unhealthy: %v\n", err)
		os.Exit(1)
	}
}

func checkHealth(ctx context.Context, cfg config.Config, mountPath string) error {
	address, err := healthcheckAddress(cfg.Listen)
	if err != nil {
		return err
	}
	transport := &http.Transport{Proxy: nil, DisableKeepAlives: true}
	scheme := "http"
	if strings.TrimSpace(cfg.TLS.CertificateFile) != "" {
		pinned, err := configuredLeafCertificate(cfg.TLS.CertificateFile)
		if err != nil {
			return err
		}
		scheme = "https"
		transport.TLSClientConfig = &tls.Config{
			MinVersion: tls.VersionTLS12,
			// The probe reaches its own listener by loopback address, so CA and
			// hostname checks cannot apply. VerifyConnection instead requires the
			// exact leaf certificate configured in tls.certificate_file.
			InsecureSkipVerify: true,
			VerifyConnection: func(state tls.ConnectionState) error {
				if len(state.PeerCertificates) == 0 || !bytes.Equal(state.PeerCertificates[0].Raw, pinned) {
					return errors.New("server certificate does not match tls.certificate_file")
				}
				return nil
			},
		}
	}
	healthPath := "/api/health"
	if mountPath != "" && mountPath != "/" {
		healthPath = mountPath + healthPath
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, scheme+"://"+address+healthPath, nil)
	if err != nil {
		return err
	}
	client := &http.Client{
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("health endpoint returned %s", response.Status)
	}
	var body struct {
		OK bool `json:"ok"`
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 64<<10)).Decode(&body); err != nil || !body.OK {
		return errors.New("health endpoint did not report ok")
	}
	return nil
}

func healthcheckAddress(listen string) (string, error) {
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return "", fmt.Errorf("listen address: %w", err)
	}
	if ip := net.ParseIP(host); host == "" || ip != nil && ip.IsUnspecified() {
		host = "127.0.0.1"
		if ip != nil && ip.To4() == nil {
			host = "::1"
		}
	}
	return net.JoinHostPort(host, port), nil
}

func configuredLeafCertificate(path string) ([]byte, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read tls.certificate_file: %w", err)
	}
	for {
		var block *pem.Block
		block, data = pem.Decode(data)
		if block == nil {
			return nil, errors.New("tls.certificate_file contains no PEM certificate")
		}
		if block.Type == "CERTIFICATE" {
			return block.Bytes, nil
		}
	}
}
