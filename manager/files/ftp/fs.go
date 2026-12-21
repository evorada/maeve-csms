// SPDX-License-Identifier: Apache-2.0

package ftp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"sync"
	"time"

	ftpserver "github.com/fclairamb/ftpserverlib"
	"github.com/spf13/afero"
	"golang.org/x/exp/slog"

	"github.com/thoughtworks/maeve-csms/manager/files"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// What the replies say: fixed texts, never an object key, a store error or a secret.
var (
	errTransferDone   = errors.New("the transfer is done, the connection closes")
	errOneUpload      = errors.New("this login takes one upload, from the start of the file")
	errNotThisFile    = errors.New("no such file")
	errCredentialUsed = errors.New("the credential cannot be used any more")
	errUploadRefused  = errors.New("the file takes no upload")
	errEmptyUpload    = errors.New("the upload is empty")
	errUploadFailed   = errors.New("the upload failed")
	errReadFailed     = errors.New("the file cannot be read")
)

// fileFs is what a login sees: one file. A login for an upload sees an empty directory
// that it may enter and create directories in at will (charge stations often do), and
// takes one STOR of any name. A login for a download sees the one firmware file in the
// root and takes RETR of it, from REST offsets too. Everything else is refused.
type fileFs struct {
	s    *Server
	sess *session
	svc  *files.Service
	cred *store.FileCredential
	file *store.FileRecord
	// name is the name of the file in a download, as its URL has it
	name string

	mu sync.Mutex
	// claimed: the credential of an upload is taken out of use (an upload started)
	claimed bool
	// done: the transfer of the login is over, the connection closes
	done bool
}

func (f *fileFs) upload() bool {
	return f.cred.Purpose == store.FileCredentialUpload
}

func (f *fileFs) isDone() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.done
}

// finish ends the login after its transfer: nothing more is served, and the connection
// closes after the reply.
func (f *fileFs) finish() {
	f.mu.Lock()
	f.done = true
	f.mu.Unlock()
	f.sess.closeSoon(f.s.closeDelay)
}

// markUsed takes the credential out of use.
func (f *fileFs) markUsed() error {
	ctx, cancel := context.WithTimeout(f.s.ctx, loginTimeout)
	defer cancel()
	return f.svc.Store.MarkFileCredentialUsed(ctx, f.cred.Id, f.s.now())
}

func (f *fileFs) Name() string { return "files" }

func (f *fileFs) Create(string) (afero.File, error) { return nil, os.ErrPermission }

func (f *fileFs) Open(string) (afero.File, error) { return nil, os.ErrPermission }

func (f *fileFs) OpenFile(string, int, os.FileMode) (afero.File, error) {
	return nil, os.ErrPermission
}

func (f *fileFs) Mkdir(string, os.FileMode) error {
	switch {
	case f.isDone():
		return errTransferDone
	case f.upload():
		return nil
	}
	return os.ErrPermission
}

func (f *fileFs) MkdirAll(name string, perm os.FileMode) error { return f.Mkdir(name, perm) }

func (f *fileFs) Remove(string) error { return os.ErrPermission }

func (f *fileFs) RemoveDir(string) error { return os.ErrPermission }

func (f *fileFs) RemoveAll(string) error { return os.ErrPermission }

func (f *fileFs) Rename(string, string) error { return os.ErrPermission }

func (f *fileFs) Chmod(string, os.FileMode) error { return os.ErrPermission }

func (f *fileFs) Chown(string, int, int) error { return os.ErrPermission }

func (f *fileFs) Chtimes(string, time.Time, time.Time) error { return os.ErrPermission }

// Stat answers for every path of an upload a directory (CWD works anywhere; SIZE and MDTM
// find nothing), and for a download the root and the file.
func (f *fileFs) Stat(name string) (os.FileInfo, error) {
	if f.isDone() {
		return nil, errTransferDone
	}
	if f.upload() {
		if command := f.sess.cc.GetLastCommand(); command == "SIZE" || command == "MDTM" {
			return nil, os.ErrNotExist
		}
		return fileInfo{name: path.Base(name), dir: true, modTime: f.file.CreatedAt}, nil
	}
	switch {
	case path.Clean(name) == "/":
		return fileInfo{name: "/", dir: true, modTime: f.file.CreatedAt}, nil
	case path.Base(name) == f.name:
		return f.firmwareInfo(), nil
	}
	return nil, os.ErrNotExist
}

// ReadDir lists nothing for an upload and the file for a download.
func (f *fileFs) ReadDir(name string) ([]os.FileInfo, error) {
	if f.isDone() {
		return nil, errTransferDone
	}
	if f.upload() {
		return nil, nil
	}
	if path.Clean(name) != "/" {
		return nil, os.ErrNotExist
	}
	return []os.FileInfo{f.firmwareInfo()}, nil
}

func (f *fileFs) firmwareInfo() fileInfo {
	modTime := f.file.CreatedAt
	if f.file.UploadedAt != nil {
		modTime = *f.file.UploadedAt
	}
	return fileInfo{name: f.name, size: *f.file.SizeBytes, modTime: modTime}
}

// GetHandle opens the transfer of STOR (upload) and RETR (download).
func (f *fileFs) GetHandle(name string, flags int, offset int64) (ftpserver.FileTransfer, error) {
	if f.isDone() {
		return nil, errTransferDone
	}
	write := flags&(os.O_WRONLY|os.O_RDWR) != 0
	if f.upload() {
		f.mu.Lock()
		claimed := f.claimed
		f.mu.Unlock()
		switch {
		case !write:
			return nil, os.ErrPermission
		case flags&os.O_APPEND != 0 || offset != 0 || claimed:
			return nil, errOneUpload
		}
		return &uploadHandle{fs: f, name: name}, nil
	}

	switch {
	case write:
		return nil, os.ErrPermission
	case path.Base(name) != f.name:
		return nil, errNotThisFile
	}
	start := offset
	if offset == 0 {
		start = -1
	}
	r, info, err := f.svc.Objects.Get(f.s.ctx, f.file.ObjectKey, start, -1)
	if err != nil {
		if !errors.Is(err, files.ErrInvalidRange) {
			slog.Error("FTP download: the file cannot be read", "fileId", f.file.Id, "err", err)
		}
		return nil, errReadFailed
	}
	return &downloadHandle{fs: f, r: r, offset: offset, size: info.Size}, nil
}

// fileInfo is what Stat and ReadDir answer.
type fileInfo struct {
	name    string
	size    int64
	dir     bool
	modTime time.Time
}

func (i fileInfo) Name() string       { return i.name }
func (i fileInfo) Size() int64        { return i.size }
func (i fileInfo) ModTime() time.Time { return i.modTime }
func (i fileInfo) IsDir() bool        { return i.dir }
func (i fileInfo) Sys() any           { return nil }

func (i fileInfo) Mode() os.FileMode {
	if i.dir {
		return os.ModeDir | 0o755
	}
	return 0o444
}

// uploadHandle takes the content of a STOR. The first write takes the credential out of
// use and starts files.Service.ReceiveUpload, which reads the content from a pipe while
// it arrives: nothing is kept in memory or on disk here.
type uploadHandle struct {
	fs   *fileFs
	name string

	pw      *io.PipeWriter
	result  chan error
	written int64
	// broken is why the data connection broke, nil when it did not
	broken error
}

func (h *uploadHandle) start() error {
	h.fs.mu.Lock()
	claimed := h.fs.claimed
	h.fs.claimed = true
	h.fs.mu.Unlock()
	if claimed {
		return errOneUpload
	}
	if err := h.fs.markUsed(); err != nil {
		if errors.Is(err, store.ErrInvalidState) {
			// revoked, expired, or another login started the upload
			return errCredentialUsed
		}
		slog.Error("FTP upload: the credential cannot be taken out of use", "fileId", h.fs.file.Id, "err", err)
		return errUploadFailed
	}
	pr, pw := io.Pipe()
	h.pw, h.result = pw, make(chan error, 1)
	go func() {
		_, err := h.fs.svc.ReceiveUpload(h.fs.s.ctx, h.fs.file.Id, pr, "", h.name)
		if err == nil {
			_ = pr.Close()
		} else {
			// a write that comes after it fails with the error
			_ = pr.CloseWithError(err)
		}
		h.result <- err
	}()
	return nil
}

func (h *uploadHandle) Write(p []byte) (int, error) {
	if h.pw == nil {
		if err := h.start(); err != nil {
			return 0, err
		}
	}
	n, err := h.pw.Write(p)
	h.written += int64(n)
	receivedBytes.Add(float64(n))
	if err != nil {
		return n, uploadError(err)
	}
	return n, nil
}

// TransferError is called when the data connection broke: what arrived is not the file.
func (h *uploadHandle) TransferError(err error) {
	if h.broken == nil {
		h.broken = err
	}
	if h.pw != nil {
		_ = h.pw.CloseWithError(err)
	}
}

// Close ends the upload and waits for ReceiveUpload: 226 when it stored the file.
func (h *uploadHandle) Close() error {
	if h.pw == nil {
		// nothing arrived: the data connection did not open
		return nil
	}
	if h.broken == nil {
		_ = h.pw.Close()
	}
	err := <-h.result
	f := h.fs.file
	if err == nil && h.broken == nil {
		uploads.Inc()
		slog.Info("FTP upload", "fileId", f.Id, "orgId", f.OrgId, "bytes", h.written)
		h.fs.finish()
		return nil
	}
	failedUploads.Inc()
	if err == nil {
		err = h.broken
	}
	slog.Warn("FTP upload failed", "fileId", f.Id, "orgId", f.OrgId, "bytes", h.written, "err", err)
	// the file is failed: this login can do nothing more
	h.fs.finish()
	return uploadError(err)
}

func (h *uploadHandle) Read([]byte) (int, error) { return 0, os.ErrPermission }

func (h *uploadHandle) Seek(int64, int) (int64, error) { return 0, errOneUpload }

// uploadError is the reply to an upload that ReceiveUpload refused.
func uploadError(err error) error {
	switch {
	case errors.Is(err, files.ErrFileTooLarge):
		// 552
		return fmt.Errorf("the file is larger than allowed: %w", ftpserver.ErrStorageExceeded)
	case errors.Is(err, files.ErrUploadNotAccepted):
		return errUploadRefused
	case errors.Is(err, files.ErrEmptyUpload):
		return errEmptyUpload
	}
	return errUploadFailed
}

// downloadHandle serves the content of the firmware file from an offset. The credential
// is taken out of use when the last byte of the file was sent: a download that broke off
// leaves it usable, so that the charge station can try again, also with REST.
type downloadHandle struct {
	fs     *fileFs
	r      io.ReadCloser
	offset int64
	size   int64
	read   int64
	eof    bool
	broken bool
}

func (h *downloadHandle) Read(p []byte) (int, error) {
	n, err := h.r.Read(p)
	h.read += int64(n)
	sentBytes.Add(float64(n))
	if errors.Is(err, io.EOF) {
		h.eof = true
	}
	return n, err
}

func (h *downloadHandle) Write([]byte) (int, error) { return 0, os.ErrPermission }

// Seek is called with the offset of REST, which the content starts at already.
func (h *downloadHandle) Seek(offset int64, whence int) (int64, error) {
	if whence != io.SeekStart || offset != h.offset {
		return 0, errReadFailed
	}
	return offset, nil
}

func (h *downloadHandle) TransferError(error) { h.broken = true }

func (h *downloadHandle) Close() error {
	_ = h.r.Close()
	f := h.fs.file
	if h.broken || !h.eof || h.offset+h.read != h.size {
		slog.Info("FTP download broke off", "fileId", f.Id, "orgId", h.fs.cred.OrgId, "offset", h.offset, "bytes", h.read)
		return nil
	}
	downloads.Inc()
	if err := h.fs.markUsed(); err != nil {
		// another login completed it first, or it expired meanwhile: the file was sent
		slog.Warn("FTP download: the credential could not be taken out of use", "fileId", f.Id, "err", err)
	}
	slog.Info("FTP download", "fileId", f.Id, "orgId", h.fs.cred.OrgId, "offset", h.offset, "bytes", h.read)
	h.fs.finish()
	return nil
}
