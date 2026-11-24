package main

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestUploadPublishesOnlyToCurrentSession(t *testing.T) {
	dir := t.TempDir()
	folder := filepath.Join(dir, "files")
	if err := os.Mkdir(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	d := &directSession{connected: true, host: "windows", uploadDir: dir}
	control := &desktopControl{token: "test", feed: &videoFeed{direct: d}}
	server := httptest.NewServer(http.HandlerFunc(control.uploadFile))
	defer server.Close()
	base, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	client := serviceClient{base: base, token: control.token}
	payload := []byte{0, 12, 255}
	source := filepath.Join(t.TempDir(), "Résumé #1.qbw")
	if err := os.WriteFile(source, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	path, err := client.upload(context.Background(), source)
	if err != nil || path != uploadDrive+`\Résumé #1.qbw` {
		t.Fatalf("upload returned %q, %v", path, err)
	}
	actual, err := os.ReadFile(filepath.Join(folder, filepath.Base(source)))
	if err != nil || !bytes.Equal(actual, payload) {
		t.Fatalf("uploaded bytes %v, %v", actual, err)
	}

	for _, tc := range []struct {
		name, session, token string
		status               int
	}{
		{"file.txt", filepath.Base(dir), "", http.StatusForbidden},
		{"file.txt", "old-session", "test", http.StatusConflict},
		{"../file.txt", filepath.Base(dir), "test", http.StatusBadRequest},
		{"NUL.txt", filepath.Base(dir), "test", http.StatusBadRequest},
		{"résumé #1.QBW", filepath.Base(dir), "test", http.StatusConflict},
	} {
		query := url.Values{"name": {tc.name}, "session": {tc.session}}
		r := httptest.NewRequest(http.MethodPost, "/api/upload?"+query.Encode(), strings.NewReader("replacement"))
		r.Header.Set("X-WinControl-Control", tc.token)
		w := httptest.NewRecorder()
		control.uploadFile(w, r)
		if w.Code != tc.status {
			t.Errorf("%q returned %d, want %d", tc.name, w.Code, tc.status)
		}
	}
	entries, err := os.ReadDir(folder)
	if err != nil || len(entries) != 1 {
		t.Fatalf("failed uploads changed the drive: %v, %v", entries, err)
	}
	actual, err = os.ReadFile(filepath.Join(folder, filepath.Base(source)))
	if err != nil || !bytes.Equal(actual, payload) {
		t.Fatalf("failed uploads changed the original: %v, %v", actual, err)
	}
}
