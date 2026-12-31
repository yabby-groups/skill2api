package main

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"
	"unicode/utf8"
)

const fileLimit int64 = 1 << 30

var errOversize = errors.New("file exceeds 1 GiB")
var errInvalidFile = errors.New("invalid or protected file name")

func publicPath(name string) bool {
	if !fs.ValidPath(name) || strings.ContainsAny(name, "\\:\x00\r\n") || !utf8.ValidString(name) {
		return false
	}
	for _, p := range strings.Split(strings.ToLower(name), "/") {
		if strings.HasPrefix(p, ".") || strings.HasSuffix(p, ".") || strings.TrimSpace(p) != p {
			return false
		}
		switch p {
		case "config.yaml", "config.yml", "config.json", "config.toml", "env.json", "environment.json",
			"auth", "auth.json", "credentials", "credentials.yaml", "credentials.yml", "credentials.json",
			"token.json", "tokens.json", "secret", "secrets", "secrets.json", "status.json", "events.jsonl",
			"id_rsa", "id_ed25519", "id_ecdsa", "id_dsa", "environment", "env", "codex_home":
			return false
		}
		switch path.Ext(p) {
		case ".key", ".pem", ".p12", ".pfx", ".env", ".log":
			return false
		}
	}
	return true
}

func fileInfo(root *os.Root, name string) (os.FileInfo, error) {
	if !publicPath(name) {
		return nil, errInvalidFile
	}
	for p := name; p != "."; p = path.Dir(p) {
		info, err := root.Lstat(p)
		if err != nil || info.Mode()&os.ModeSymlink != 0 {
			return nil, errInvalidFile
		}
	}
	info, err := root.Stat(name)
	if err != nil || !ordinary(info) {
		return nil, errInvalidFile
	}
	return info, nil
}
func ordinary(info os.FileInfo) bool {
	return info.Mode().IsRegular() && info.Sys().(*syscall.Stat_t).Nlink == 1
}
func contentType(name string) string {
	t := mime.TypeByExtension(strings.ToLower(path.Ext(name)))
	if t == "" {
		t = "application/octet-stream"
	}
	return t
}

// Pin downloads without taking the exclusive upload lock or updating the
// retention clock. Recheck the task after authorization in case it was deleted.
func (st *statusStore) pinFiles(v taskStatus) (func(), error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	current, err := st.readUnlocked(v.RequestID)
	if err != nil || current.CreatedAt != v.CreatedAt || current.OutputDir != v.OutputDir {
		return nil, os.ErrNotExist
	}
	if st.readers == nil {
		st.readers = make(map[string]int)
	}
	st.readers[v.RequestID]++
	return func() {
		st.mu.Lock()
		defer st.mu.Unlock()
		st.readers[v.RequestID]--
		if st.readers[v.RequestID] == 0 {
			delete(st.readers, v.RequestID)
		}
	}, nil
}

func (s *service) files(w http.ResponseWriter, r *http.Request, v taskStatus, name string) {
	release, err := s.store.pinFiles(v)
	if err != nil {
		serviceError(w, err)
		return
	}
	defer release()
	root, err := os.OpenRoot(v.OutputDir)
	if err != nil {
		problem(w, 404, "workspace unavailable")
		return
	}
	defer root.Close()
	if name == "" {
		out := []fields{}
		err = walkArtifacts(root, func(p string, info os.FileInfo) {
			u := url.URL{Path: "/v1/tasks/" + v.RequestID + "/files/" + p}
			out = append(out, fields{"name": path.Base(p), "path": p, "size": info.Size(), "type": contentType(p), "modified_at": info.ModTime().UTC(), "download_url": u.String()})

		})
		if err != nil {
			problem(w, 500, "cannot list workspace")
			return
		}
		respond(w, 200, out)
		return
	}
	info, err := fileInfo(root, name)
	if err != nil {
		problem(w, 404, "file not found")
		return
	}
	f, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		problem(w, 404, "file not found")
		return
	}
	defer f.Close()
	actual, err := f.Stat()
	if err != nil || !ordinary(actual) || !os.SameFile(info, actual) {
		problem(w, 404, "file not found")
		return
	}
	kind := contentType(name)
	disposition := "attachment"
	if r.URL.Query().Get("inline") == "1" {
		switch strings.Split(kind, ";")[0] {
		case "image/png", "image/jpeg", "image/webp", "image/gif", "video/mp4", "video/webm", "text/plain", "application/json":
			disposition = "inline"
		}
	}
	w.Header().Set("Content-Type", kind)
	w.Header().Set("Content-Security-Policy", "sandbox; default-src 'none'")
	w.Header().Set("Content-Disposition", mime.FormatMediaType(disposition, map[string]string{"filename": path.Base(name)}))
	http.ServeContent(w, r, name, actual.ModTime(), f)
}

func (s *service) beginTransfer(id string) (taskStatus, error) {
	st := s.store
	st.mu.Lock()
	defer st.mu.Unlock()
	v, err := st.readUnlocked(id)
	if err != nil {
		return v, err
	}
	if st.stopping[id] || !v.HTTP || v.Transferring || v.Status == "running" || v.Status == "queued" || s.manager.active(id) {
		return v, errConflict
	}
	v.Transferring = true
	v.TransferError = ""
	return v, st.writeUnlocked(v)
}

func (s *service) endTransfer(id string, transferErr error, auto bool, env map[string]string) {
	st := s.store
	st.mu.Lock()
	defer st.mu.Unlock()
	v, e := st.readUnlocked(id)
	if e != nil {
		return
	}
	v.Transferring = false
	if transferErr != nil {
		_, v.TransferError = fileError(transferErr)
		st.emit(id, "error", fields{"message": v.TransferError})
	}
	if terminalStatus(v.Status) {
		v.FinishedAt = nowUTC()
	}
	if auto && transferErr == nil {
		_, e = s.queueUnlocked(v, env)
	} else {
		e = st.writeUnlocked(v)
	}
	if e != nil {
		st.emit(id, "error", fields{"message": "cannot persist transfer status"})
	}
}

func fileError(err error) (int, string) {
	switch {
	case errors.Is(err, errOversize):
		return 413, err.Error()
	case errors.Is(err, syscall.ENOSPC), errors.Is(err, syscall.EDQUOT):
		return 507, "insufficient storage"
	case errors.Is(err, fs.ErrExist):
		return 409, "input already exists"
	case errors.Is(err, errInvalidFile):
		return 400, errInvalidFile.Error()
	default:
		return 400, "file transfer failed"
	}
}

func (s *service) upload(w http.ResponseWriter, r *http.Request, v taskStatus) {
	select {
	case s.manager.transfers <- struct{}{}:
		defer func() { <-s.manager.transfers }()
	default:
		problem(w, 429, "too many transfers")
		return
	}
	reader, err := r.MultipartReader()
	if err != nil {
		problem(w, 400, "multipart/form-data required")
		return
	}
	v, err = s.beginTransfer(v.RequestID)
	if err != nil {
		serviceError(w, err)
		return
	}
	var names []string
	for {
		part, e := reader.NextRawPart()
		if e == io.EOF {
			break
		}
		if e != nil {
			err = e
			break
		}
		_, params, e := mime.ParseMediaType(part.Header.Get("Content-Disposition"))
		if e != nil || params["filename"] == "" {
			err = errInvalidFile
			break
		}
		name := params["filename"]
		if err = s.saveInput(v, name, part, -1); err != nil {
			break
		}
		names = append(names, "inputs/"+name)
	}
	if len(names) == 0 && err == nil {
		err = errInvalidFile
	}
	s.endTransfer(v.RequestID, err, false, nil)
	if err != nil {
		code, msg := fileError(err)
		problem(w, code, msg)
		return
	}
	respond(w, 201, names)
}

func (s *service) saveInput(v taskStatus, name string, src io.Reader, total int64) error {
	if !publicPath(name) || path.Base(name) != name {
		return errInvalidFile
	}
	if total > fileLimit {
		return errOversize
	}
	root, err := os.OpenRoot(v.OutputDir)
	if err != nil {
		return err
	}
	defer root.Close()
	info, err := root.Lstat("inputs")
	if err != nil || !info.IsDir() {
		return errInvalidFile
	}
	dir, err := root.OpenRoot("inputs")
	if err != nil {
		return err
	}
	defer dir.Close()
	var b [16]byte
	rand.Read(b[:])
	tmp := ".upload-" + hex.EncodeToString(b[:])
	f, err := dir.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	defer dir.Remove(tmp)
	defer f.Close()
	var written int64
	report := func() {
		s.store.emit(v.RequestID, "progress", fields{"path": "inputs/" + name, "bytes": written, "total": total})
	}
	for {
		n, e := io.CopyN(f, src, min(8<<20, fileLimit+1-written))
		written += n
		if written > fileLimit {
			return errOversize
		}
		if n > 0 {
			report()
		}
		if e == io.EOF {
			break
		}
		if e != nil {
			return e
		}
	}
	if total >= 0 && total != written {
		return io.ErrUnexpectedEOF
	}
	if err = f.Sync(); err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	if err = dir.Link(tmp, name); err != nil {
		return err
	}
	if err = dir.Remove(tmp); err != nil {
		return err
	}
	s.store.emit(v.RequestID, "file", fields{"path": "inputs/" + name, "size": written})
	return nil
}

type fileStamp struct{ size, modified int64 }

// Shell-created artifacts may have no Codex file_change item.
func workspaceSnapshot(dir string) map[string]fileStamp {
	entries := map[string]fileStamp{}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return entries
	}
	defer root.Close()
	_ = walkArtifacts(root, func(name string, info os.FileInfo) {
		entries[name] = fileStamp{info.Size(), info.ModTime().UnixNano()}
	})
	return entries
}

func walkArtifacts(root *os.Root, visit func(string, os.FileInfo)) error {
	return fs.WalkDir(root.FS(), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if p != "." && !publicPath(p) {
				return fs.SkipDir
			}
			return nil
		}
		info, e := fileInfo(root, p)
		if e != nil {
			return nil
		}
		visit(p, info)
		return nil
	})
}

func clearInterruptedUploads(rootPath string, v taskStatus) {
	if v.OutputDir != filepath.Join(rootPath, v.RequestID, "workspace") {
		return
	}
	info, err := os.Lstat(v.OutputDir)
	if err != nil || !info.IsDir() {
		return
	}
	root, err := os.OpenRoot(v.OutputDir)
	if err != nil {
		return
	}
	defer root.Close()
	items, err := fs.ReadDir(root.FS(), "inputs")
	if err != nil {
		return
	}
	for _, item := range items {
		if strings.HasPrefix(item.Name(), ".upload-") && !item.IsDir() {
			_ = root.Remove("inputs/" + item.Name())
		}
	}
}
