package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	uploadDrive    = `\\tsclient\Uploads`
	maxUploadBytes = 512 << 20
)

type uploadDestination struct {
	Session  string `json:"session"`
	Host     string `json:"host"`
	Folder   string `json:"folder"`
	MaxBytes int64  `json:"maxBytes"`
}

type uploadedFile struct {
	Path string `json:"path"`
}

func validDesktopUploadName(name string, linux bool) bool {
	if !linux {
		return validUploadName(name)
	}
	return name != "" && name != "." && name != ".." && len(name) <= 255 && utf8.ValidString(name) && !strings.Contains(name, "/") && strings.IndexFunc(name, unicode.IsControl) < 0
}

func validUploadName(name string) bool {
	if name == "" || strings.HasSuffix(name, ".") || strings.HasSuffix(name, " ") ||
		len(name) > 255 || !utf8.ValidString(name) ||
		strings.ContainsAny(name, `<>:"/\|?*`) || strings.IndexFunc(name, unicode.IsControl) >= 0 {
		return false
	}
	stem, _, _ := strings.Cut(name, ".")
	stem = strings.ToUpper(strings.TrimRight(stem, " "))
	switch stem {
	case "CON", "PRN", "AUX", "NUL", "CONIN$", "CONOUT$":
		return false
	}
	for _, prefix := range []string{"COM", "LPT"} {
		if suffix, ok := strings.CutPrefix(stem, prefix); ok && suffix != "" &&
			strings.Contains("123456789¹²³", suffix) && utf8.RuneCountInString(suffix) == 1 {
			return false
		}
	}
	return true
}

func (c *desktopControl) uploadFile(w http.ResponseWriter, r *http.Request) {
	if !c.apiReady(w, r) {
		return
	}

	d := c.feed.direct
	d.mu.Lock()
	dir, host, connected := d.uploadDir, d.host, d.connected
	vnc, _ := d.engine.(*vncEngine)
	d.mu.Unlock()
	if !connected || dir == "" {
		http.Error(w, "Connect to a desktop to upload files.", http.StatusServiceUnavailable)
		return
	}
	folder := uploadDrive
	if vnc != nil {
		folder = linuxUploadFolder
	}
	session := filepath.Base(dir)
	if r.Method == http.MethodGet {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(uploadDestination{session, host, folder, maxUploadBytes})
		return
	}

	query := r.URL.Query()
	if query.Get("session") != session {
		http.Error(w, "The desktop connection changed. Choose the file again.", http.StatusConflict)
		return
	}
	name := query.Get("name")
	if !validDesktopUploadName(name, vnc != nil) {
		http.Error(w, "Choose a file with a valid filename for this desktop.", http.StatusBadRequest)
		return
	}
	if r.ContentLength > maxUploadBytes {
		http.Error(w, "The file exceeds the 512 MiB upload limit.", http.StatusRequestEntityTooLarge)
		return
	}
	if !c.upload.TryLock() {
		http.Error(w, "Another file is uploading. Try again when it finishes.", http.StatusConflict)
		return
	}
	defer c.upload.Unlock()

	// Stage outside the redirected drive and link only a complete file.
	staged, err := os.CreateTemp(dir, ".incoming-*")
	if err != nil {
		http.Error(w, "Could not start the upload.", http.StatusServiceUnavailable)
		return
	}
	defer os.Remove(staged.Name())
	controller := http.NewResponseController(w)
	controller.SetReadDeadline(time.Now().Add(10 * time.Minute))
	defer controller.SetReadDeadline(time.Time{})
	_, err = io.Copy(staged, http.MaxBytesReader(w, r.Body, maxUploadBytes))
	if closeErr := staged.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			http.Error(w, "The file exceeds the 512 MiB upload limit.", http.StatusRequestEntityTooLarge)
		} else {
			http.Error(w, "Could not finish receiving the file.", http.StatusBadRequest)
		}
		return
	}
	if r.Context().Err() != nil {
		return
	}

	d.mu.Lock()
	current := d.connected && d.uploadDir == dir
	result := uploadDrive + `\` + name
	if current && vnc == nil {
		err = publishUpload(dir, name, staged.Name())
	}
	d.mu.Unlock()
	if !current {
		http.Error(w, "The desktop connection changed during upload. Choose the file again.", http.StatusConflict)
		return
	}
	if vnc != nil {
		result, err = vnc.upload(r.Context(), name, staged.Name())
		if vnc.ctx.Err() != nil {
			http.Error(w, "The desktop disconnected during upload. Check the destination before retrying.", http.StatusConflict)
			return
		}
	}
	if errors.Is(err, os.ErrExist) {
		http.Error(w, "A file with that name is already in Uploads. Rename the new file or move the existing one first.", http.StatusConflict)
		return
	}
	if err != nil {
		http.Error(w, "Could not publish the uploaded file.", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(uploadedFile{result})
}

// Windows filenames are case insensitive, even on a Linux-backed drive.
func publishUpload(dir, name, staged string) error {
	folder := filepath.Join(dir, "files")
	entries, err := os.ReadDir(folder)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if strings.EqualFold(entry.Name(), name) {
			return os.ErrExist
		}
	}
	return os.Link(staged, filepath.Join(folder, name))
}

func (s *serviceClient) upload(ctx context.Context, path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", errors.New("upload expects a regular file")
	}
	if info.Size() > maxUploadBytes {
		return "", errors.New("the file exceeds the 512 MiB upload limit")
	}
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()

	data, _, err := s.do(ctx, http.MethodGet, "/api/upload", nil)
	if err != nil {
		return "", err
	}
	var destination uploadDestination
	if err := json.Unmarshal(data, &destination); err != nil {
		return "", err
	}
	if !validDesktopUploadName(filepath.Base(path), destination.Folder == linuxUploadFolder) {
		return "", errors.New("choose a valid filename for this desktop")
	}
	query := url.Values{"name": {filepath.Base(path)}, "session": {destination.Session}}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, s.base.String()+"/api/upload?"+query.Encode(), file)
	if err != nil {
		return "", err
	}
	request.ContentLength = info.Size()
	if info.Size() == 0 {
		request.Body = http.NoBody
	}
	request.Header.Set("X-WinControl-Control", s.token)
	request.Header.Set("Content-Type", "application/octet-stream")
	response, err := s.client.Do(request)
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, 4096))
	if err != nil {
		return "", err
	}
	if response.StatusCode != http.StatusCreated {
		return "", fmt.Errorf("upload to %s: %s", destination.Host, strings.TrimSpace(string(body)))
	}
	var uploaded uploadedFile
	if err := json.Unmarshal(body, &uploaded); err != nil {
		return "", err
	}
	return uploaded.Path, nil
}
