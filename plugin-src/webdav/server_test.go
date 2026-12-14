package main

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReadOnlyShare(t *testing.T) {
	t.Parallel()
	directory, handler := testShare(t, config{})
	writeFixture(t, directory, "vault.kdbx", "original")

	get := request(handler, http.MethodGet, "/vault.kdbx", nil, nil)
	if get.Code != http.StatusOK || get.Body.String() != "original" {
		t.Fatalf("GET = %d, %q", get.Code, get.Body.String())
	}
	list := request(handler, "PROPFIND", "/", nil, map[string]string{"Depth": "1"})
	if list.Code != 207 || !strings.Contains(list.Body.String(), "vault.kdbx") {
		t.Fatalf("PROPFIND = %d, %q", list.Code, list.Body.String())
	}
	for _, method := range []string{"PUT", "DELETE", "MKCOL", "COPY", "MOVE", "LOCK", "UNLOCK", "PROPPATCH"} {
		if got := request(handler, method, "/vault.kdbx", nil, nil); got.Code != http.StatusMethodNotAllowed {
			t.Errorf("%s = %d, want 405", method, got.Code)
		}
	}
	assertFile(t, directory, "vault.kdbx", "original")
}

func TestPutPublishesOnlyCompleteFiles(t *testing.T) {
	t.Parallel()
	directory, handler := testShare(t, config{Writable: true})
	writeFixture(t, directory, "vault.kdbx", "original")

	for _, name := range []string{"vault.kdbx", "new.kdbx"} {
		body := io.MultiReader(strings.NewReader("incomplete"), failedReader{})
		if got := request(handler, http.MethodPut, "/"+name, body, nil); got.Code < 400 {
			t.Fatalf("interrupted PUT to %s = %d", name, got.Code)
		}
	}
	assertFile(t, directory, "vault.kdbx", "original")
	entries, err := os.ReadDir(directory)
	if err != nil || len(entries) != 1 {
		t.Fatalf("interrupted PUT left files: %v, %v", entries, err)
	}

	partial := request(handler, http.MethodPut, "/vault.kdbx", strings.NewReader("partial"), map[string]string{"Content-Range": "bytes 0-6/8"})
	if partial.Code != http.StatusBadRequest {
		t.Fatalf("range PUT = %d", partial.Code)
	}
	for _, contents := range []string{"updated", ""} {
		got := request(handler, http.MethodPut, "/vault.kdbx", strings.NewReader(contents), nil)
		if got.Code != http.StatusCreated {
			t.Fatalf("PUT = %d, body %q", got.Code, got.Body.String())
		}
		assertFile(t, directory, "vault.kdbx", contents)
	}
}

func TestReadDuringPutSeesPreviousVersion(t *testing.T) {
	t.Parallel()
	directory, handler := testShare(t, config{Writable: true})
	writeFixture(t, directory, "vault.kdbx", "original")

	upload, writer := io.Pipe()
	defer upload.Close()
	defer writer.Close()
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		done <- request(handler, http.MethodPut, "/vault.kdbx", upload, nil)
	}()
	if _, err := io.WriteString(writer, "replacement"); err != nil {
		t.Fatal(err)
	}
	get := request(handler, http.MethodGet, "/vault.kdbx", nil, nil)
	if get.Code != http.StatusOK || get.Body.String() != "original" {
		t.Errorf("GET during PUT = %d, %q", get.Code, get.Body.String())
	}
	list := request(handler, "PROPFIND", "/", nil, map[string]string{"Depth": "1"})
	if list.Code != 207 || strings.Contains(list.Body.String(), stagePrefix) {
		t.Errorf("PROPFIND during PUT = %d, %q", list.Code, list.Body.String())
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if got := <-done; got.Code != http.StatusCreated {
		t.Fatalf("completed PUT = %d, %q", got.Code, got.Body.String())
	}
	assertFile(t, directory, "vault.kdbx", "replacement")
}

func TestWriteRespectsWebDAVLock(t *testing.T) {
	t.Parallel()
	directory, handler := testShare(t, config{Writable: true})
	lock := strings.NewReader(`<lockinfo xmlns="DAV:"><lockscope><exclusive/></lockscope><locktype><write/></locktype></lockinfo>`)
	locked := request(handler, "LOCK", "/vault.kdbx", lock, nil)
	token := locked.Header().Get("Lock-Token")
	if locked.Code != http.StatusCreated || token == "" {
		t.Fatalf("LOCK = %d, token %q, %q", locked.Code, token, locked.Body.String())
	}
	denied := request(handler, http.MethodPut, "/vault.kdbx", strings.NewReader("denied"), nil)
	if denied.Code != 423 {
		t.Fatalf("PUT without lock token = %d, want 423", denied.Code)
	}
	assertFile(t, directory, "vault.kdbx", "")
	allowed := request(handler, http.MethodPut, "/vault.kdbx", strings.NewReader("allowed"), map[string]string{"If": "(" + token + ")"})
	if allowed.Code != http.StatusCreated {
		t.Fatalf("PUT with lock token = %d, %q", allowed.Code, allowed.Body.String())
	}
	assertFile(t, directory, "vault.kdbx", "allowed")
	unlocked := request(handler, "UNLOCK", "/vault.kdbx", nil, map[string]string{"Lock-Token": token})
	if unlocked.Code != http.StatusNoContent {
		t.Fatalf("UNLOCK = %d", unlocked.Code)
	}
}

func TestFileChangesPreserveExistingDataOnFailure(t *testing.T) {
	t.Parallel()
	directory, handler := testShare(t, config{Writable: true})
	writeFixture(t, directory, "vault.kdbx", "original")
	writeFixture(t, directory, "source.kdbx", "replacement")
	if err := os.Mkdir(filepath.Join(directory, "folder"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, directory, "folder/other.kdbx", "still here")
	for _, tc := range []struct {
		method, source, destination string
	}{
		{"MOVE", "/missing", "/vault.kdbx"},
		{"MOVE", "/folder", "/vault.kdbx"},
		{"COPY", "/vault.kdbx", "/./vault.kdbx"},
		{"COPY", "/folder", "/vault.kdbx"},
		{"DELETE", "/folder", ""},
		{"DELETE", "/", ""},
	} {
		if got := request(handler, tc.method, tc.source, nil, map[string]string{"Destination": tc.destination, "Overwrite": "T"}); got.Code < 400 {
			t.Errorf("%s %s to %s = %d", tc.method, tc.source, tc.destination, got.Code)
		}
		assertFile(t, directory, "vault.kdbx", "original")
		assertFile(t, directory, "folder/other.kdbx", "still here")
	}
	for _, method := range []string{"COPY", "MOVE"} {
		got := request(handler, method, "/source.kdbx", nil, map[string]string{"Destination": "/vault.kdbx", "Overwrite": "T"})
		if got.Code != http.StatusNoContent {
			t.Fatalf("%s overwrite = %d, body %q", method, got.Code, got.Body.String())
		}
		assertFile(t, directory, "vault.kdbx", "replacement")
	}
	if got := request(handler, http.MethodDelete, "/vault.kdbx", nil, nil); got.Code != http.StatusNoContent {
		t.Fatalf("DELETE file = %d", got.Code)
	}
}

func TestShareContainsPaths(t *testing.T) {
	t.Parallel()
	directory, handler := testShare(t, config{Writable: true})
	outside := t.TempDir()
	writeFixture(t, outside, "private.kdbx", "private")
	writeFixture(t, directory, "vault.kdbx", "original")
	writeFixture(t, directory, stagePrefix+"hidden", "staging")
	if err := os.Symlink(outside, filepath.Join(directory, "outside")); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"/outside/private.kdbx", "/" + stagePrefix + "hidden"} {
		if got := request(handler, http.MethodGet, name, nil, nil); got.Code != http.StatusNotFound {
			t.Errorf("GET %s = %d", name, got.Code)
		}
	}
	for _, method := range []string{"COPY", "MOVE"} {
		got := request(handler, method, "/vault.kdbx", nil, map[string]string{"Destination": "/outside/private.kdbx", "Overwrite": "T"})
		if got.Code < 400 {
			t.Errorf("%s outside share = %d", method, got.Code)
		}
	}
	if got := request(handler, "MOVE", "/vault.kdbx", nil, map[string]string{"Destination": "/outside", "Overwrite": "T"}); got.Code < 400 {
		t.Errorf("MOVE over hidden symlink = %d", got.Code)
	}
	if got := request(handler, "MOVE", "/outside", nil, map[string]string{"Destination": "/moved"}); got.Code < 400 {
		t.Errorf("MOVE of hidden symlink = %d", got.Code)
	}
	if info, err := os.Lstat(filepath.Join(directory, "outside")); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Errorf("hidden symlink changed: %v, %v", info, err)
	}
	list := request(handler, "PROPFIND", "/", nil, map[string]string{"Depth": "1"})
	if list.Code != 207 || strings.Contains(list.Body.String(), "outside") || strings.Contains(list.Body.String(), stagePrefix) {
		t.Errorf("PROPFIND = %d, %q", list.Code, list.Body.String())
	}
	assertFile(t, outside, "private.kdbx", "private")
	assertFile(t, directory, "vault.kdbx", "original")
}

func TestBasicAuthentication(t *testing.T) {
	t.Parallel()
	directory, handler := testShare(t, config{Auth: &authConfig{Username: "dav", Password: "sample"}})
	writeFixture(t, directory, "vault.kdbx", "original")
	for _, password := range []string{"", "wrong", "sample"} {
		req := httptest.NewRequest(http.MethodGet, "/vault.kdbx", nil)
		if password != "" {
			req.SetBasicAuth("dav", password)
		}
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, req)
		if password == "sample" {
			if response.Code != http.StatusOK || response.Body.String() != "original" {
				t.Fatalf("authorized GET = %d, %q", response.Code, response.Body.String())
			}
		} else if response.Code != http.StatusUnauthorized || response.Header().Get("WWW-Authenticate") == "" {
			t.Fatalf("unauthorized GET = %d, headers %v", response.Code, response.Header())
		}
	}
}

func TestListenConfiguration(t *testing.T) {
	t.Parallel()
	tls := &tlsConfig{CertFile: "cert.pem", KeyFile: "key.pem"}
	auth := &authConfig{Username: "dav", Password: "sample"}
	for _, tc := range []struct {
		name, listen string
		tls          *tlsConfig
		auth         *authConfig
		ok           bool
	}{
		{name: "default", ok: true},
		{name: "IPv6 loopback", listen: "[::1]:0", ok: true},
		{name: "LAN HTTPS", listen: "192.168.1.20:8443", tls: tls, auth: auth, ok: true},
		{name: "LAN plaintext", listen: "192.168.1.20:8443"},
		{name: "LAN no auth", listen: "192.168.1.20:8443", tls: tls},
		{name: "loopback auth without TLS", auth: auth},
		{name: "wildcard", listen: "0.0.0.0:8443", tls: tls, auth: auth},
		{name: "bad port", listen: "127.0.0.1:65536"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config{Directory: ".", Listen: tc.listen, TLS: tc.tls, Auth: tc.auth}
			if err := cfg.validate(); (err == nil) != tc.ok {
				t.Fatalf("validate() = %v, want valid: %v", err, tc.ok)
			}
		})
	}
}

const testListen = "127.0.0.1:8080"

type failedReader struct{}

func (failedReader) Read([]byte) (int, error) { return 0, errors.New("transfer interrupted") }

func testShare(t *testing.T, cfg config) (string, http.Handler) {
	t.Helper()
	directory := t.TempDir()
	root, err := os.OpenRoot(directory)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	return directory, newDAVHandler(root, cfg, testListen)
}

func writeFixture(t *testing.T, directory, name, contents string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(directory, name), []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
}

func assertFile(t *testing.T, directory, name, contents string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(directory, name))
	if err != nil || !bytes.Equal(data, []byte(contents)) {
		t.Fatalf("file %s = %q, %v; want %q", name, data, err, contents)
	}
}

func request(handler http.Handler, method, name string, body io.Reader, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, name, body)
	req.Host = testListen
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, req)
	return response
}
