package main

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"path/filepath"
	"strconv"
	"strings"
	"unicode"

	"github.com/up2jj/wuko/plugin/sdk"
)

const defaultListen = "127.0.0.1:0"

type config struct {
	Directory string      `json:"directory"`
	Listen    string      `json:"listen"`
	KeepAlive bool        `json:"keep_alive"`
	Writable  bool        `json:"writable"`
	TLS       *tlsConfig  `json:"tls"`
	Auth      *authConfig `json:"auth"`
}

type tlsConfig struct {
	CertFile string `json:"cert_file"`
	KeyFile  string `json:"key_file"`
}

type authConfig struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

func (cfg *config) validate() error {
	if strings.TrimSpace(cfg.Directory) == "" {
		return fmt.Errorf("directory is required")
	}
	if cfg.Listen == "" {
		cfg.Listen = defaultListen
	}
	host, port, err := net.SplitHostPort(cfg.Listen)
	if err != nil {
		return fmt.Errorf("listen must be an IP address and port")
	}
	ip, err := netip.ParseAddr(host)
	if err != nil || ip.Unmap().IsUnspecified() || ip.Unmap().IsMulticast() {
		return fmt.Errorf("listen must use a specific unicast IP address")
	}
	portNumber, err := strconv.ParseUint(port, 10, 16)
	if err != nil {
		return fmt.Errorf("listen must use a numeric port between 0 and 65535")
	}
	cfg.Listen = net.JoinHostPort(ip.String(), strconv.FormatUint(portNumber, 10))
	if !ip.Unmap().IsLoopback() && (cfg.TLS == nil || cfg.Auth == nil) {
		return fmt.Errorf("listen outside loopback requires tls and auth")
	}
	if cfg.TLS != nil && (strings.TrimSpace(cfg.TLS.CertFile) == "" || strings.TrimSpace(cfg.TLS.KeyFile) == "") {
		return fmt.Errorf("tls.cert_file and tls.key_file are required with tls")
	}
	if cfg.Auth != nil {
		if cfg.TLS == nil {
			return fmt.Errorf("auth requires tls")
		}
		if strings.TrimSpace(cfg.Auth.Username) == "" || strings.Contains(cfg.Auth.Username, ":") ||
			strings.ContainsFunc(cfg.Auth.Username, unicode.IsControl) {
			return fmt.Errorf("auth.username must be nonempty and contain no colons or control characters")
		}
		if cfg.Auth.Password == "" {
			return fmt.Errorf("auth.password is required with auth")
		}
	}
	return nil
}

func (cfg *config) templates(apply func(string) (string, error)) error {
	type field struct {
		name  string
		value *string
	}
	fields := []field{{"directory", &cfg.Directory}}
	if cfg.TLS != nil {
		fields = append(fields, field{"tls.cert_file", &cfg.TLS.CertFile}, field{"tls.key_file", &cfg.TLS.KeyFile})
	}
	if cfg.Auth != nil {
		fields = append(fields, field{"auth.password", &cfg.Auth.Password})
	}
	for _, field := range fields {
		if !strings.Contains(*field.value, "{{") {
			continue
		}
		rendered, err := apply(*field.value)
		if err != nil {
			// Template errors can include the value emitted by a secret provider.
			if field.name == "auth.password" {
				return fmt.Errorf("processing auth.password template failed")
			}
			return fmt.Errorf("processing %s template: %w", field.name, err)
		}
		*field.value = rendered
	}
	return nil
}

func validateStep(ctx context.Context, req sdk.ValidateRequest[config]) error {
	cfg := req.Config
	if err := cfg.validate(); err != nil {
		return err
	}
	return cfg.templates(func(value string) (string, error) {
		return value, req.Host.ValidateTemplate(ctx, value)
	})
}

func resolvePath(runDir, name string) (string, error) {
	if filepath.IsAbs(name) {
		return name, nil
	}
	if !filepath.IsAbs(runDir) {
		return "", fmt.Errorf("resolving path relative to run directory requires an absolute RunDir")
	}
	return filepath.Join(runDir, name), nil
}
