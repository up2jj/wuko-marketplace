package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/webdav"
)

const lockBody = `<?xml version="1.0"?><D:lockinfo xmlns:D="DAV:"><D:lockscope><D:exclusive/></D:lockscope>` +
	`<D:locktype><D:write/></D:locktype></D:lockinfo>`

func TestRejectsForeignHostWithoutAuth(t *testing.T) {
	t.Parallel()
	directory, handler := testShare(t, config{Writable: true})
	writeFixture(t, directory, "vault.kdbx", "secret")

	for _, method := range []string{http.MethodGet, http.MethodDelete} {
		req := httptest.NewRequest(method, "/vault.kdbx", nil)
		req.Host = "attacker.example:8080"
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, req)
		if response.Code != http.StatusMisdirectedRequest || strings.Contains(response.Body.String(), "secret") {
			t.Errorf("%s with foreign Host = %d, %q", method, response.Code, response.Body.String())
		}
	}
	assertFile(t, directory, "vault.kdbx", "secret")

	req := httptest.NewRequest(http.MethodGet, "/vault.kdbx", nil)
	req.Host = "LOCALHOST:8080"
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, req)
	if response.Code != http.StatusOK {
		t.Errorf("GET with localhost Host = %d", response.Code)
	}
}

func TestAllowedHosts(t *testing.T) {
	t.Parallel()
	hosts := allowedHosts("[::1]:443")
	for _, host := range []string{"[::1]:443", "[::1]", "localhost:443", "localhost", "127.0.0.1:443"} {
		if !hosts[host] {
			t.Errorf("loopback host %q rejected", host)
		}
	}
	hosts = allowedHosts("192.168.1.20:8443")
	if !hosts["192.168.1.20:8443"] || hosts["localhost:8443"] {
		t.Errorf("LAN hosts = %v", hosts)
	}
}

func TestResponsesCannotRunAsPages(t *testing.T) {
	t.Parallel()
	directory, handler := testShare(t, config{})
	writeFixture(t, directory, "notes", "<html><script>alert(1)</script>")

	got := request(handler, http.MethodGet, "/notes", nil, nil)
	header := got.Header()
	if header.Get("X-Content-Type-Options") != "nosniff" ||
		!strings.Contains(header.Get("Content-Security-Policy"), "sandbox") ||
		header.Get("Content-Disposition") != "attachment" {
		t.Errorf("GET headers = %v", header)
	}
}

func TestSymlinkedDirectoriesAreHidden(t *testing.T) {
	t.Parallel()
	directory, handler := testShare(t, config{Writable: true})
	if err := os.Mkdir(filepath.Join(directory, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, directory, "sub/f", "inner")
	if err := os.Symlink("sub", filepath.Join(directory, "alias")); err != nil {
		t.Fatal(err)
	}
	checks := []struct {
		method string
		body   io.Reader
	}{
		{http.MethodGet, nil},
		{http.MethodPut, strings.NewReader("replaced")},
		{http.MethodDelete, nil},
	}
	for _, check := range checks {
		if got := request(handler, check.method, "/alias/f", check.body, nil); got.Code < 400 {
			t.Errorf("%s through symlinked directory = %d", check.method, got.Code)
		}
	}
	if got := request(handler, http.MethodPut, "/alias/new", strings.NewReader("x"), nil); got.Code < 400 {
		t.Errorf("PUT of new file through symlinked directory = %d", got.Code)
	}
	assertFile(t, directory, "sub/f", "inner")
	if _, err := os.Lstat(filepath.Join(directory, "sub", "new")); !os.IsNotExist(err) {
		t.Errorf("PUT through symlinked directory created a file: %v", err)
	}
}

func TestSlowUploadDoesNotBlockOtherWrites(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	root, err := os.OpenRoot(directory)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	writeFixture(t, directory, "other", "x")
	server := httptest.NewUnstartedServer(nil)
	server.Config.Handler = newDAVHandler(root, config{Writable: true}, server.Listener.Addr().String())
	server.Start()
	defer server.Close()

	upload, writer := io.Pipe()
	defer writer.Close()
	putDone := make(chan int, 1)
	go func() {
		req, _ := http.NewRequest(http.MethodPut, server.URL+"/slow", upload)
		resp, err := server.Client().Do(req)
		if err != nil {
			putDone <- -1
			return
		}
		resp.Body.Close()
		putDone <- resp.StatusCode
	}()
	if _, err := writer.Write([]byte("a")); err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	req, _ := http.NewRequest(http.MethodDelete, server.URL+"/other", nil)
	resp, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent || time.Since(start) > 2*time.Second {
		t.Errorf("DELETE during slow upload = %d after %v", resp.StatusCode, time.Since(start))
	}

	writer.Close()
	if code := <-putDone; code != http.StatusCreated {
		t.Errorf("slow PUT = %d", code)
	}
	assertFile(t, directory, "slow", "a")
}

func TestLocksExpireAndAreLimited(t *testing.T) {
	t.Parallel()
	directory, handler := testShare(t, config{Writable: true})
	writeFixture(t, directory, "vault.kdbx", "original")

	for _, timeout := range []string{"", "Infinite", "Second-4100000000", "Infinite, Second-60"} {
		got := request(handler, "LOCK", "/vault.kdbx", strings.NewReader(lockBody), map[string]string{"Depth": "0", "Timeout": timeout})
		if got.Code != http.StatusOK || !strings.Contains(got.Body.String(), "Second-600") {
			t.Fatalf("LOCK with Timeout %q = %d, %q", timeout, got.Code, got.Body.String())
		}
		token := got.Header().Get("Lock-Token")
		if unlock := request(handler, "UNLOCK", "/vault.kdbx", nil, map[string]string{"Lock-Token": token}); unlock.Code != http.StatusNoContent {
			t.Fatalf("UNLOCK = %d", unlock.Code)
		}
	}
	if got := request(handler, "LOCK", "/vault.kdbx", strings.NewReader(lockBody), map[string]string{"Depth": "0", "Timeout": "Second-60"}); !strings.Contains(got.Body.String(), "Second-60") {
		t.Fatalf("LOCK with short timeout = %d, %q", got.Code, got.Body.String())
	}

	for i := 1; i < maxLocks; i++ {
		name := "/lock-" + strings.Repeat("x", i)
		if got := request(handler, "LOCK", name, strings.NewReader(lockBody), map[string]string{"Depth": "0"}); got.Code >= 300 {
			t.Fatalf("LOCK %d = %d", i, got.Code)
		}
	}
	if got := request(handler, "LOCK", "/one-too-many", strings.NewReader(lockBody), map[string]string{"Depth": "0"}); got.Code != http.StatusLocked {
		t.Errorf("LOCK beyond limit = %d", got.Code)
	}

	locks := newLockSystem()
	now := time.Now()
	for i := range maxLocks {
		if _, err := locks.Create(now, lockDetails("/"+strconv.Itoa(i))); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := locks.Create(now, lockDetails("/full")); err == nil {
		t.Error("Create beyond the limit succeeded")
	}
	if _, err := locks.Create(now.Add(maxLockDuration), lockDetails("/later")); err != nil {
		t.Errorf("Create after every lock expired = %v", err)
	}
}

func TestRequestBodiesAndDepthAreBounded(t *testing.T) {
	t.Parallel()
	_, handler := testShare(t, config{Writable: true})

	large := strings.NewReader(strings.Repeat("A", maxRequestBody+1))
	if got := request(handler, "PROPPATCH", "/", large, nil); got.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("large PROPPATCH = %d", got.Code)
	}
	for _, depth := range []string{"", "infinity"} {
		if got := request(handler, "PROPFIND", "/", nil, map[string]string{"Depth": depth}); got.Code != http.StatusForbidden {
			t.Errorf("PROPFIND Depth %q = %d", depth, got.Code)
		}
	}
	if got := request(handler, "PROPFIND", "/", nil, map[string]string{"Depth": "1"}); got.Code != 207 {
		t.Errorf("PROPFIND Depth 1 = %d", got.Code)
	}
}

func TestLocksApplyToEveryCaseSpelling(t *testing.T) {
	t.Parallel()
	directory, handler := testShare(t, config{Writable: true})
	writeFixture(t, directory, "vault.kdbx", "original")
	if _, err := os.Lstat(filepath.Join(directory, "VAULT.KDBX")); err != nil {
		t.Skip("case-sensitive filesystem")
	}
	if got := request(handler, "LOCK", "/vault.kdbx", strings.NewReader(lockBody), map[string]string{"Depth": "0"}); got.Code != http.StatusOK {
		t.Fatalf("LOCK = %d", got.Code)
	}
	if got := request(handler, http.MethodPut, "/VAULT.KDBX", strings.NewReader("bypass"), nil); got.Code != http.StatusLocked {
		t.Errorf("PUT with other case = %d", got.Code)
	}
	if got := request(handler, "MOVE", "/Vault.kdbx", nil, map[string]string{"Destination": "/moved"}); got.Code != http.StatusLocked {
		t.Errorf("MOVE with other case = %d", got.Code)
	}
	assertFile(t, directory, "vault.kdbx", "original")
}

func TestRemoveStaleUploads(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	root, err := os.OpenRoot(directory)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	if err := os.Mkdir(filepath.Join(directory, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	stale := filepath.Join("sub", stagePrefix+"old")
	fresh := stagePrefix + "new"
	for _, name := range []string{stale, fresh, "vault.kdbx"} {
		writeFixture(t, directory, name, "data")
	}
	old := time.Now().Add(-2 * staleUploadAge)
	for _, name := range []string{stale, "vault.kdbx"} {
		if err := os.Chtimes(filepath.Join(directory, name), old, old); err != nil {
			t.Fatal(err)
		}
	}

	removeStaleUploads(root, time.Now())
	if _, err := os.Lstat(filepath.Join(directory, stale)); !os.IsNotExist(err) {
		t.Errorf("stale upload kept: %v", err)
	}
	assertFile(t, directory, fresh, "data")
	assertFile(t, directory, "vault.kdbx", "data")
}

func lockDetails(root string) webdav.LockDetails {
	return webdav.LockDetails{Root: root, Duration: -1, ZeroDepth: true}
}
