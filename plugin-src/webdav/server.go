package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/up2jj/wuko/plugin/sdk"
	"golang.org/x/net/webdav"
)

const namespace = "webdav"

const (
	// writeIdleTimeout bounds how long a request may go without receiving body data.
	writeIdleTimeout = 30 * time.Second
	// maxRequestBody limits every request body except PUT uploads.
	maxRequestBody = 64 << 10
)

type idleBody struct {
	io.ReadCloser
	control *http.ResponseController
}

func (body idleBody) Read(buffer []byte) (int, error) {
	// Ignore errors: a connection without deadline support keeps the old behavior.
	_ = body.control.SetReadDeadline(time.Now().Add(writeIdleTimeout))
	return body.ReadCloser.Read(buffer)
}

func newPlugin() (*sdk.Plugin, error) {
	plugin, err := sdk.New(namespace)
	if err != nil {
		return nil, err
	}
	handler := sdk.StepHandler[config]{
		Validate: validateStep,
		Service: func(_ context.Context, req sdk.ServiceRequest[config]) (sdk.Service, error) {
			return sdk.Service{Kind: namespace, KeepAlive: req.Config.KeepAlive, FailFast: true}, nil
		},
		Run: runStep,
	}
	err = sdk.RegisterStep(plugin, "serve", handler,
		sdk.WithHostCallbacks(sdk.HostTemplateValidate, sdk.HostTemplateRender, sdk.HostFunctionCall),
		sdk.WithOutputSchema(sdk.Object(map[string]sdk.OutputSchema{"ready": sdk.Scalar(), "url": sdk.Scalar()})),
	)
	return plugin, err
}

func runStep(ctx context.Context, req sdk.RunRequest[config]) (sdk.Result, error) {
	cfg := req.Config
	err := cfg.templates(func(value string) (string, error) {
		return req.Host.RenderTemplate(ctx, value, nil)
	})
	if err != nil {
		return sdk.Result{}, err
	}
	if err := cfg.validate(); err != nil {
		return sdk.Result{}, err
	}
	return serve(ctx, cfg, req.Context.RunDir, func(address string) error {
		_, err := fmt.Fprintf(req.Stdout, "WebDAV listening at %s\n", address)
		if err != nil {
			return err
		}
		return req.Ready(readyResult(address))
	})
}

func readyResult(address string) sdk.Result {
	return sdk.Result{Outputs: map[string]any{"ready": true, "url": address}}
}

func serve(ctx context.Context, cfg config, runDir string, ready func(string) error) (sdk.Result, error) {
	directory, err := resolvePath(runDir, cfg.Directory)
	if err != nil {
		return sdk.Result{}, fmt.Errorf("resolving directory: %w", err)
	}
	root, err := os.OpenRoot(directory)
	if err != nil {
		return sdk.Result{}, fmt.Errorf("opening shared directory: %w", err)
	}
	defer root.Close()

	removeStaleUploads(root, time.Now())

	server := &http.Server{
		BaseContext:       func(net.Listener) context.Context { return ctx },
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       30 * time.Second,
	}
	scheme := "http"
	if cfg.TLS != nil {
		certFile, err := resolvePath(runDir, cfg.TLS.CertFile)
		if err != nil {
			return sdk.Result{}, fmt.Errorf("resolving tls.cert_file: %w", err)
		}
		keyFile, err := resolvePath(runDir, cfg.TLS.KeyFile)
		if err != nil {
			return sdk.Result{}, fmt.Errorf("resolving tls.key_file: %w", err)
		}
		pair, err := tls.LoadX509KeyPair(certFile, keyFile)
		if err != nil {
			return sdk.Result{}, fmt.Errorf("loading TLS certificate and key: %w", err)
		}
		server.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{pair}}
		scheme = "https"
	}
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", cfg.Listen)
	if err != nil {
		return sdk.Result{}, fmt.Errorf("starting WebDAV listener: %w", err)
	}
	defer listener.Close()
	server.Handler = newDAVHandler(root, cfg, listener.Addr().String())

	address := (&url.URL{Scheme: scheme, Host: listener.Addr().String(), Path: "/"}).String()
	if err := ready(address); err != nil {
		return sdk.Result{}, fmt.Errorf("reporting WebDAV readiness: %w", err)
	}
	done := make(chan error, 1)
	go func() {
		if server.TLSConfig != nil {
			done <- server.ServeTLS(listener, "", "")
		} else {
			done <- server.Serve(listener)
		}
	}()
	select {
	case err := <-done:
		return sdk.Result{}, fmt.Errorf("serving WebDAV: %w", err)
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		shutdownErr := server.Shutdown(shutdownCtx)
		if shutdownErr != nil {
			shutdownErr = errors.Join(shutdownErr, server.Close())
		}
		err := <-done
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		if err := errors.Join(shutdownErr, err); err != nil {
			return sdk.Result{}, fmt.Errorf("stopping WebDAV: %w", err)
		}
		return readyResult(address), nil
	}
}

func newDAVHandler(root *os.Root, cfg config, listen string) http.Handler {
	files := rootedFS{root: root}
	dav := &webdav.Handler{FileSystem: files, LockSystem: newLockSystem()}
	writeGate := make(chan struct{}, 1)
	var hosts map[string]bool
	if cfg.Auth == nil {
		// Without credentials, accept only the listener's own names so a web
		// page cannot reach the share through DNS rebinding.
		hosts = allowedHosts(listen)
	}
	var username, password [sha256.Size]byte
	if cfg.Auth != nil {
		username = sha256.Sum256([]byte(cfg.Auth.Username))
		password = sha256.Sum256([]byte(cfg.Auth.Password))
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		header := w.Header()
		header.Set("X-Content-Type-Options", "nosniff")
		header.Set("Content-Security-Policy", "default-src 'none'; sandbox")
		if hosts != nil && !hosts[strings.ToLower(r.Host)] {
			http.Error(w, "unknown host", http.StatusMisdirectedRequest)
			return
		}
		if cfg.Auth != nil {
			user, pass, present := r.BasicAuth()
			userHash := sha256.Sum256([]byte(user))
			passHash := sha256.Sum256([]byte(pass))
			match := subtle.ConstantTimeCompare(userHash[:], username[:]) &
				subtle.ConstantTimeCompare(passHash[:], password[:])
			if !present || match != 1 {
				header.Set("WWW-Authenticate", `Basic realm="WebDAV"`)
				http.Error(w, "authentication required", http.StatusUnauthorized)
				return
			}
		}
		if !cfg.Writable {
			switch r.Method {
			case "OPTIONS":
				header.Set("Allow", "OPTIONS, PROPFIND, GET, HEAD")
				header.Set("DAV", "1")
				return
			case "PROPFIND", http.MethodGet, http.MethodHead:
			default:
				header.Set("Allow", "OPTIONS, PROPFIND, GET, HEAD")
				http.Error(w, "WebDAV is read-only", http.StatusMethodNotAllowed)
				return
			}
		}
		write := false
		switch r.Method {
		case http.MethodGet, http.MethodHead:
			// Never let a browser render shared files as pages of this origin.
			header.Set("Content-Disposition", "attachment")
		case "OPTIONS":
		case "PROPFIND":
			if depth := r.Header.Get("Depth"); depth == "" || strings.EqualFold(depth, "infinity") {
				http.Error(w, "PROPFIND requires Depth 0 or 1", http.StatusForbidden)
				return
			}
		case http.MethodPut, http.MethodDelete, "COPY", "MOVE", "MKCOL", "LOCK", "UNLOCK", "PROPPATCH":
			write = true
		default:
			http.Error(w, "unsupported WebDAV method", http.StatusMethodNotAllowed)
			return
		}

		control := http.NewResponseController(w)
		if r.Method == http.MethodPut {
			if r.Header.Get("Content-Range") != "" {
				http.Error(w, "partial PUT is unsupported", http.StatusBadRequest)
				return
			}
			// Uploads stream into a staged file without the write gate, which
			// the staged file takes only to publish the complete upload.
			r.Body = idleBody{ReadCloser: r.Body, control: control}
		} else {
			// Other bodies are small XML documents. Read them before taking
			// the write gate so a slow client cannot hold it.
			body, err := io.ReadAll(http.MaxBytesReader(w, idleBody{ReadCloser: r.Body, control: control}, maxRequestBody))
			if err != nil {
				var tooLarge *http.MaxBytesError
				if errors.As(err, &tooLarge) {
					http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
				} else {
					http.Error(w, "reading request body failed", http.StatusBadRequest)
				}
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
		}
		r = files.canonicalRequest(r)

		if write && r.Method != http.MethodPut {
			// Serialize changes even when two URL spellings refer to the same file.
			select {
			case writeGate <- struct{}{}:
				defer func() { <-writeGate }()
			case <-r.Context().Done():
				return
			}
			if r.Context().Err() != nil {
				return
			}
		}
		switch r.Method {
		case http.MethodPut:
			input := &transfer{reader: r.Body, expected: r.ContentLength}
			r = r.WithContext(context.WithValue(r.Context(), writeKey{}, &writeRequest{method: r.Method, input: input, gate: writeGate}))
			r.Body = uploadBody{ReadCloser: r.Body, input: input}
		case "LOCK":
			capLockTimeout(r.Header)
			r = r.WithContext(context.WithValue(r.Context(), writeKey{}, &writeRequest{method: r.Method}))
		case "COPY", "MOVE":
			if err := files.checkDestination(r); err != nil {
				http.Error(w, err.Error(), http.StatusForbidden)
				return
			}
			r = r.WithContext(context.WithValue(r.Context(), writeKey{}, &writeRequest{method: r.Method}))
		}
		dav.ServeHTTP(w, r)
	})
}

// allowedHosts lists the Host header values that name the listener.
func allowedHosts(listen string) map[string]bool {
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return map[string]bool{strings.ToLower(listen): true}
	}
	names := []string{host}
	if ip, err := netip.ParseAddr(host); err == nil && ip.Unmap().IsLoopback() {
		names = append(names, "localhost", "127.0.0.1", "::1")
	}
	hosts := map[string]bool{}
	for _, name := range names {
		hosts[strings.ToLower(net.JoinHostPort(name, port))] = true
		if port == "80" || port == "443" {
			// Clients omit the default port of their scheme.
			bare := name
			if strings.Contains(name, ":") {
				bare = "[" + name + "]"
			}
			hosts[strings.ToLower(bare)] = true
		}
	}
	return hosts
}
