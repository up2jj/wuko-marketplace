package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"

	"golang.org/x/net/webdav"
)

type rootedFS struct {
	root *os.Root
}

func (fs rootedFS) Mkdir(_ context.Context, name string, perm os.FileMode) error {
	local, err := fs.resolve(name, localName)
	if err != nil {
		return err
	}
	return fs.root.Mkdir(local, perm)
}

func (fs rootedFS) Stat(_ context.Context, name string) (os.FileInfo, error) {
	local, err := fs.resolve(name, localName)
	if err != nil {
		return nil, err
	}
	info, err := fs.root.Lstat(local)
	if err == nil && !servable(info) {
		return nil, os.ErrNotExist
	}
	return info, err
}

func (fs rootedFS) OpenFile(ctx context.Context, name string, flag int, perm os.FileMode) (webdav.File, error) {
	local, err := fs.resolve(name, localName)
	if err != nil {
		return nil, err
	}
	info, err := fs.root.Lstat(local)
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	if info != nil && !servable(info) {
		return nil, os.ErrNotExist
	}
	write := requestWrite(ctx)
	if flag&os.O_TRUNC != 0 {
		if write != nil && write.method == "LOCK" {
			// A lock on a missing resource can create an empty file. Never
			// truncate an existing file, even if another writer raced Stat.
			return fs.root.OpenFile(local, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
		}
		if write == nil || write.input == nil || (info != nil && info.IsDir()) {
			return nil, os.ErrPermission
		}
		return openStagedFile(ctx, fs.root, local, write.input, write.gate)
	}
	file, err := fs.root.OpenFile(local, flag, perm)
	if err != nil {
		return nil, err
	}
	opened := &davFile{File: file}
	if write != nil && write.method == "COPY" && flag == os.O_RDONLY && info != nil && info.Mode().IsRegular() {
		opened.input = &transfer{reader: file, expected: info.Size()}
		write.input = opened.input
	}
	return opened, nil
}

func (fs rootedFS) RemoveAll(ctx context.Context, name string) error {
	local, err := fs.resolve(name, mutableName)
	if err != nil {
		return err
	}
	if write := requestWrite(ctx); write != nil && (write.method == "COPY" || write.method == "MOVE") {
		// x/net/webdav deletes the old destination before COPY or MOVE. Keep a
		// regular destination until the staged write or rename can replace it.
		info, err := fs.root.Lstat(local)
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return os.ErrPermission
		}
		return nil
	}
	// Removing only files and empty collections avoids a partial recursive
	// deletion if any entry in a collection cannot be removed.
	return fs.root.Remove(local)
}

func (fs rootedFS) Rename(_ context.Context, oldName, newName string) error {
	source, err := fs.resolve(oldName, mutableName)
	if err != nil {
		return err
	}
	target, err := fs.resolve(newName, mutableName)
	if err != nil {
		return err
	}
	// Never rename or replace entries the share hides, such as symlinks.
	info, err := fs.root.Lstat(source)
	if err != nil {
		return err
	}
	if !servable(info) {
		return os.ErrNotExist
	}
	info, err = fs.root.Lstat(target)
	if err == nil && !servable(info) {
		return os.ErrPermission
	}
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if err := fs.root.Rename(source, target); err != nil {
		return err
	}
	return errors.Join(syncDir(fs.root, filepath.Dir(source)), syncDir(fs.root, filepath.Dir(target)))
}

// resolve maps a WebDAV name to a local path whose parent directories are all
// real directories, so symbolic links hidden from listings cannot be used as
// path components either.
func (fs rootedFS) resolve(name string, local func(string) (string, error)) (string, error) {
	resolved, err := local(name)
	if err != nil {
		return "", err
	}
	parent := filepath.Dir(resolved)
	if parent == "." {
		return resolved, nil
	}
	prefix := ""
	for part := range strings.SplitSeq(parent, string(filepath.Separator)) {
		prefix = filepath.Join(prefix, part)
		info, err := fs.root.Lstat(prefix)
		if err != nil {
			return "", err
		}
		if !info.IsDir() {
			return "", os.ErrNotExist
		}
	}
	return resolved, nil
}

// canonicalRequest rewrites the request path and Destination to the names
// stored on disk. On case-insensitive volumes this keeps WebDAV locks, which
// are keyed by path, from being bypassed by a differently cased name.
func (fs rootedFS) canonicalRequest(r *http.Request) *http.Request {
	clone := r
	if name, changed := fs.canonical(r.URL.Path); changed {
		clone = r.Clone(r.Context())
		clone.URL.Path, clone.URL.RawPath = name, ""
	}
	raw := r.Header.Get("Destination")
	if raw == "" {
		return clone
	}
	destination, err := url.Parse(raw)
	if err != nil {
		return clone
	}
	if name, changed := fs.canonical(destination.Path); changed {
		if clone == r {
			clone = r.Clone(r.Context())
		}
		destination.Path, destination.RawPath = name, ""
		clone.Header.Set("Destination", destination.String())
	}
	return clone
}

// canonical returns name with each existing component spelled as stored on
// disk. Components that do not exist keep the client's spelling.
func (fs rootedFS) canonical(name string) (string, bool) {
	clean := cleanName(name)
	if clean == "/" {
		return name, false
	}
	parts := strings.Split(strings.TrimPrefix(clean, "/"), "/")
	dir := "."
	changed := false
	for i, part := range parts {
		local, err := filepath.Localize(part)
		if err != nil || reserved(part) {
			break
		}
		if _, err := fs.root.Lstat(filepath.Join(dir, local)); err != nil {
			break
		}
		actual := fs.storedName(dir, part)
		if actual != part {
			if local, err = filepath.Localize(actual); err != nil {
				break
			}
			parts[i], changed = actual, true
		}
		dir = filepath.Join(dir, local)
	}
	if !changed {
		return name, false
	}
	result := "/" + strings.Join(parts, "/")
	if strings.HasSuffix(name, "/") {
		result += "/"
	}
	return result, true
}

// storedName finds the directory entry matching part, preferring an exact
// match and otherwise a case-insensitive one.
func (fs rootedFS) storedName(dir, part string) string {
	file, err := fs.root.Open(dir)
	if err != nil {
		return part
	}
	defer file.Close()
	names, err := file.Readdirnames(-1)
	if err != nil {
		return part
	}
	match := part
	for _, name := range names {
		if name == part {
			return part
		}
		if match == part && strings.EqualFold(name, part) {
			match = name
		}
	}
	return match
}

func (fs rootedFS) checkDestination(r *http.Request) error {
	raw := r.Header.Get("Destination")
	destination, err := url.Parse(raw)
	if err != nil || destination.Path == "" {
		return fmt.Errorf("invalid WebDAV destination")
	}
	source := cleanName(r.URL.Path)
	target := cleanName(destination.Path)
	if source == "/" || target == "/" || source == target ||
		strings.HasPrefix(source, target+"/") || strings.HasPrefix(target, source+"/") {
		return fmt.Errorf("source and destination overlap")
	}
	if _, err := localName(target); err != nil {
		return fmt.Errorf("invalid WebDAV destination")
	}
	oldInfo, oldErr := fs.Stat(r.Context(), source)
	newInfo, newErr := fs.Stat(r.Context(), target)
	if oldErr == nil && oldInfo.IsDir() && r.Method == "COPY" {
		return fmt.Errorf("copying a collection would not be atomic")
	}
	if oldErr == nil && newErr == nil && os.SameFile(oldInfo, newInfo) {
		return fmt.Errorf("source and destination are the same file")
	}
	return nil
}

func cleanName(name string) string { return path.Clean("/" + name) }

const stagePrefix = ".wuko-webdav-upload-"

func reserved(name string) bool { return strings.HasPrefix(strings.ToLower(name), stagePrefix) }

func localName(name string) (string, error) {
	relative := strings.TrimPrefix(cleanName(name), "/")
	if relative == "" {
		return ".", nil
	}
	for part := range strings.SplitSeq(relative, "/") {
		if reserved(part) {
			return "", os.ErrNotExist
		}
	}
	return filepath.Localize(relative)
}

func mutableName(name string) (string, error) {
	local, err := localName(name)
	if local == "." {
		return "", os.ErrPermission
	}
	return local, err
}

func servable(info os.FileInfo) bool {
	return info.IsDir() || info.Mode().IsRegular()
}

type davFile struct {
	webdav.File
	input *transfer
}

func (file *davFile) Read(buffer []byte) (int, error) {
	if file.input != nil {
		return file.input.Read(buffer)
	}
	return file.File.Read(buffer)
}

func (file *davFile) Readdir(count int) ([]os.FileInfo, error) {
	var visible []os.FileInfo
	for {
		remaining := count
		if count > 0 {
			remaining -= len(visible)
		}
		infos, err := file.File.Readdir(remaining)
		for _, info := range infos {
			if servable(info) && !reserved(info.Name()) {
				visible = append(visible, info)
			}
		}
		if err != nil || count <= 0 || len(visible) >= count {
			return visible, err
		}
	}
}
