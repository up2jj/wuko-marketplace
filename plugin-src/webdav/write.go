package main

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// staleUploadAge is how long an abandoned staged upload is kept. An upload
// in progress updates its file at least every writeIdleTimeout.
const staleUploadAge = time.Hour

type writeKey struct{}

type writeRequest struct {
	method string
	input  *transfer
	// gate, when set, serializes publishing the staged file with other changes.
	gate chan struct{}
}

func requestWrite(ctx context.Context) *writeRequest {
	write, _ := ctx.Value(writeKey{}).(*writeRequest)
	return write
}

type transfer struct {
	reader   io.Reader
	expected int64
	read     int64
	complete bool
}

func (input *transfer) Read(buffer []byte) (int, error) {
	n, err := input.reader.Read(buffer)
	input.read += int64(n)
	input.complete = err == io.EOF && (input.expected < 0 || input.read == input.expected)
	return n, err
}

type uploadBody struct {
	io.ReadCloser
	input *transfer
}

func (body uploadBody) Read(buffer []byte) (int, error) { return body.input.Read(buffer) }

type stagedFile struct {
	// Embed the DAV file interface so io.Copy uses Write to report all errors here.
	davFile
	ctx    context.Context
	parent *os.Root
	temp   string
	target string
	input  *transfer
	gate   chan struct{}
	err    error
}

func openStagedFile(ctx context.Context, root *os.Root, name string, input *transfer, gate chan struct{}) (*stagedFile, error) {
	parent, err := root.OpenRoot(filepath.Dir(name))
	if err != nil {
		return nil, err
	}
	temp := stagePrefix + rand.Text()
	file, err := parent.OpenFile(temp, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		parent.Close()
		return nil, err
	}
	return &stagedFile{
		davFile: davFile{File: file}, ctx: ctx, parent: parent,
		temp: temp, target: filepath.Base(name), input: input, gate: gate,
	}, nil
}

func (file *stagedFile) Write(buffer []byte) (int, error) {
	n, err := file.File.Write(buffer)
	if err != nil {
		file.err = err
	}
	return n, err
}

func (file *stagedFile) Stat() (os.FileInfo, error) {
	info, err := file.File.Stat()
	if err != nil {
		file.err = err
	}
	return info, err
}

func (file *stagedFile) Close() error {
	defer file.parent.Close()
	defer file.parent.Remove(file.temp)

	// The handler calls Close even if its io.Copy failed. Publish only after
	// seeing the full input, successful writes, and a successful close.
	if !file.input.complete {
		file.err = errors.Join(file.err, io.ErrUnexpectedEOF)
	}
	if file.err == nil && file.ctx.Err() == nil {
		file.err = file.File.(*os.File).Sync()
	}
	err := errors.Join(file.err, file.File.Close(), file.ctx.Err())
	if err != nil {
		return err
	}
	if file.gate != nil {
		select {
		case file.gate <- struct{}{}:
			defer func() { <-file.gate }()
		case <-file.ctx.Done():
			return file.ctx.Err()
		}
	}
	// The destination may have changed while the upload was received.
	info, err := file.parent.Lstat(file.target)
	if err == nil && !info.Mode().IsRegular() {
		return os.ErrPermission
	}
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if err := file.parent.Rename(file.temp, file.target); err != nil {
		return err
	}
	return syncDir(file.parent, ".")
}

// syncDir flushes a directory so a completed rename survives a crash.
func syncDir(root *os.Root, name string) error {
	dir, err := root.Open(name)
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}

// removeStaleUploads deletes staged uploads left behind by a process that
// stopped mid-transfer. Clients can neither see nor remove them.
func removeStaleUploads(root *os.Root, now time.Time) {
	_ = fs.WalkDir(root.FS(), ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.Type().IsRegular() || !reserved(entry.Name()) {
			return nil
		}
		if info, err := entry.Info(); err == nil && now.Sub(info.ModTime()) > staleUploadAge {
			_ = root.Remove(filepath.FromSlash(name))
		}
		return nil
	})
}
