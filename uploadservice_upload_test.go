package main

import (
	"archive/zip"
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

// writeProject creates a project folder with the given files, relative to the folder.
func writeProject(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for rel, content := range files {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// fakeS3 records the PUT requests it receives.
type fakeS3 struct {
	mu      sync.Mutex
	paths   []string
	bodies  [][]byte
	methods []string
}

func (f *fakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.methods = append(f.methods, r.Method)
	f.paths = append(f.paths, r.URL.Path)
	f.bodies = append(f.bodies, body)
	w.WriteHeader(http.StatusOK)
}

func zipEntries(t *testing.T, data []byte) map[string]string {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatalf("uploaded data is not a zip file: %v", err)
	}
	entries := map[string]string{}
	for _, f := range zr.File {
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		content, _ := io.ReadAll(rc)
		rc.Close()
		entries[f.Name] = string(content)
	}
	return entries
}

func TestUploadSupportDataZipsAndUploads(t *testing.T) {
	fake := &fakeS3{}
	server := httptest.NewServer(fake)
	defer server.Close()

	folder := writeProject(t, map[string]string{
		"Demo.appDef":             `{"name":"Demo"}`,
		"config/settings.json":    `{"theme":"dark"}`,
		"support/logs/app.log":    "log line",
		"unrelated/notes.txt":     "not collected",
		"project/images/icon.png": "png bytes",
		// project/data/project.db is missing on purpose: it must be skipped, not fail the upload.
	})

	service := &UploadService{token: &UploadToken{
		AccessKeyID:     "ASIAEXAMPLE",
		SecretAccessKey: "secret",
		SessionToken:    "session",
		Expiration:      time.Now().Add(time.Hour),
		Region:          "us-east-1",
		URL:             "s3://bucket/folder",
	}}
	if err := service.uploadSupportData(folder, server.URL); err != nil {
		t.Fatal(err)
	}

	if len(fake.paths) != 1 {
		t.Fatalf("expected one upload, got %d", len(fake.paths))
	}
	if fake.methods[0] != http.MethodPut {
		t.Errorf("expected a PUT, got %s", fake.methods[0])
	}
	if !strings.HasPrefix(fake.paths[0], "/bucket/folder/Demo-") || !strings.HasSuffix(fake.paths[0], ".zip") {
		t.Errorf("unexpected upload key %q", fake.paths[0])
	}

	entries := zipEntries(t, fake.bodies[0])
	var names []string
	for name := range entries {
		names = append(names, name)
	}
	sort.Strings(names)
	want := []string{"Demo.appDef", "config/settings.json", "project/images/icon.png", "support/logs/app.log"}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Errorf("zip entries = %v, want %v", names, want)
	}
	if entries["config/settings.json"] != `{"theme":"dark"}` {
		t.Errorf("zip content for settings.json = %q", entries["config/settings.json"])
	}
}

func TestUploadSupportDataRequiresAccess(t *testing.T) {
	folder := writeProject(t, map[string]string{"Demo.appDef": "{}"})
	service := &UploadService{}
	if err := service.UploadSupportData(folder); err == nil {
		t.Error("expected an error when no upload access was granted")
	}
}

func TestUploadSupportDataRejectsExpiredToken(t *testing.T) {
	folder := writeProject(t, map[string]string{"Demo.appDef": "{}"})
	service := &UploadService{token: &UploadToken{
		Expiration: time.Now().Add(-time.Minute),
		URL:        "s3://bucket/folder",
	}}
	if err := service.UploadSupportData(folder); err == nil {
		t.Error("expected an error for an expired token")
	}
}

func TestUploadSupportDataNeedsAppDef(t *testing.T) {
	folder := writeProject(t, map[string]string{"config/settings.json": "{}"})
	service := &UploadService{token: &UploadToken{
		Expiration: time.Now().Add(time.Hour),
		URL:        "s3://bucket/folder",
	}}
	if err := service.UploadSupportData(folder); err == nil {
		t.Error("expected an error when the project has no .appDef file")
	}
}

func TestParseUploadLocation(t *testing.T) {
	bucket, prefix, err := parseUploadLocation("s3://bucket/folder/sub/")
	if err != nil || bucket != "bucket" || prefix != "folder/sub" {
		t.Errorf("got bucket=%q prefix=%q err=%v", bucket, prefix, err)
	}
	if _, _, err := parseUploadLocation("https://example.com/folder"); err == nil {
		t.Error("expected an error for a non-s3 location")
	}
}