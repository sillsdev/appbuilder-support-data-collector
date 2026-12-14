package main

import (
	"archive/zip"
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

const testUploadID = "test-upload"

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

// fakeS3 records S3 uploads and completion notifications.
type fakeS3 struct {
	mu               sync.Mutex
	paths            []string
	bodies           [][]byte
	methods          []string
	putStatus        int
	putErrorCode     string
	completionStatus int
}

func (f *fakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.methods = append(f.methods, r.Method)
	f.paths = append(f.paths, r.URL.Path)
	f.bodies = append(f.bodies, body)
	if r.Method == http.MethodPut && f.putErrorCode != "" {
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, "<Error><Code>"+f.putErrorCode+"</Code><Message>token expired</Message></Error>")
		return
	}
	status := http.StatusOK
	if r.Method == http.MethodPost {
		status = http.StatusNoContent
		if f.completionStatus != 0 {
			status = f.completionStatus
		}
	} else if f.putStatus != 0 {
		status = f.putStatus
	}
	w.WriteHeader(status)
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

func TestUploadSupportDataCancelledBeforeStart(t *testing.T) {
	fake := &fakeS3{}
	server := httptest.NewServer(fake)
	defer server.Close()

	folder := writeProject(t, map[string]string{
		"Demo.appDef":              "{}",
		"Demo_data/books/GEN.usfm": "book content",
	})
	service := &UploadService{
		token: &UploadToken{
			AccessKeyID:     "ASIAEXAMPLE",
			SecretAccessKey: "secret",
			SessionToken:    "session",
			Expiration:      time.Now().Add(time.Hour),
			Region:          "us-east-1",
			URL:             "s3://bucket/folder",
		},
		uploadCompleteURL: server.URL + "/support-data/" + testRequestID + "/upload",
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := service.uploadSupportData(ctx, testUploadID, folder, []string{"projectConfiguration"}, server.URL)
	if code := errorCode(err); code != ErrUploadCancelled {
		t.Fatalf("error code = %q, want %q (error: %v)", code, ErrUploadCancelled, err)
	}
	if len(fake.methods) != 0 {
		t.Errorf("expected no S3 or completion requests, got %v", fake.methods)
	}
}

func TestUploadSupportDataCancellationDuringCompression(t *testing.T) {
	fake := &fakeS3{}
	server := httptest.NewServer(fake)
	defer server.Close()

	folder := writeProject(t, map[string]string{
		"Demo.appDef":              "{}",
		"Demo_data/books/GEN.usfm": "book content",
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var progress []UploadProgressEvent
	service := &UploadService{
		token: &UploadToken{
			AccessKeyID:     "ASIAEXAMPLE",
			SecretAccessKey: "secret",
			SessionToken:    "session",
			Expiration:      time.Now().Add(time.Hour),
			Region:          "us-east-1",
			URL:             "s3://bucket/folder",
		},
		uploadCompleteURL: server.URL + "/support-data/" + testRequestID + "/upload",
	}
	service.reportProgress = func(event UploadProgressEvent) {
		progress = append(progress, event)
		if len(event.FileNames) > 0 {
			cancel()
		}
	}

	err := service.uploadSupportData(ctx, testUploadID, folder, []string{"projectConfiguration", "projectContent"}, server.URL)
	if code := errorCode(err); code != ErrUploadCancelled {
		t.Fatalf("error code = %q, want %q (error: %v)", code, ErrUploadCancelled, err)
	}
	if len(fake.methods) != 0 {
		t.Errorf("expected no S3 or completion requests, got %v", fake.methods)
	}
	if len(progress) < 2 || progress[0].Phase != uploadPhaseCompressing || len(progress[1].FileNames) == 0 {
		t.Errorf("expected compression and filename progress before cancellation, got %#v", progress)
	}
	for _, event := range progress {
		if event.Phase == uploadPhaseUploading {
			t.Errorf("uploading progress emitted after compression was cancelled: %#v", progress)
		}
	}
}

func TestUploadSupportDataCancellationStopsS3Request(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	requests := make(chan string, 16)
	var once sync.Once
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- r.Method
		_, _ = io.Copy(io.Discard, r.Body)
		if r.Method == http.MethodPost {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		once.Do(func() { close(started) })
		<-release
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	defer close(release)

	folder := writeProject(t, map[string]string{
		"Demo.appDef":              "{}",
		"Demo_data/books/GEN.usfm": "book content",
	})
	service := &UploadService{
		token: &UploadToken{
			AccessKeyID:     "ASIAEXAMPLE",
			SecretAccessKey: "secret",
			SessionToken:    "session",
			Expiration:      time.Now().Add(time.Hour),
			Region:          "us-east-1",
			URL:             "s3://bucket/folder",
		},
		uploadCompleteURL: server.URL + "/support-data/" + testRequestID + "/upload",
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- service.uploadSupportData(ctx, testUploadID, folder, []string{"projectConfiguration", "projectContent"}, server.URL)
	}()

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatal("S3 request did not start")
	}
	cancel()

	select {
	case err := <-done:
		if code := errorCode(err); code != ErrUploadCancelled {
			t.Fatalf("error code = %q, want %q (error: %v)", code, ErrUploadCancelled, err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("upload did not return promptly after cancellation")
	}
	for {
		select {
		case method := <-requests:
			if method == http.MethodPost {
				t.Error("sent completion notification after cancellation")
			}
		default:
			return
		}
	}
}

func TestUploadSupportDataZipsAndUploads(t *testing.T) {
	fake := &fakeS3{}
	server := httptest.NewServer(fake)
	defer server.Close()

	folder := writeProject(t, map[string]string{
		"Demo.appDef":                       `{"name":"Demo"}`,
		"Demo_data/books/GEN.usfm":          "book content",
		"Demo_data/images/nested/cover.png": "cover bytes",
		"Other_data/books/ignored.usfm":     "unrelated project content",
		"unrelated/notes.txt":               "not collected",
	})
	workingDirectory, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	relativeFolder, err := filepath.Rel(workingDirectory, folder)
	if err != nil {
		t.Fatal(err)
	}

	service := &UploadService{
		token: &UploadToken{
			AccessKeyID:     "ASIAEXAMPLE",
			SecretAccessKey: "secret",
			SessionToken:    "session",
			Expiration:      time.Now().Add(time.Hour),
			Region:          "us-east-1",
			URL:             "s3://bucket/folder",
		},
		uploadCompleteURL: server.URL + "/support-data/" + testRequestID + "/upload",
	}
	var progress []UploadProgressEvent
	service.reportProgress = func(event UploadProgressEvent) {
		progress = append(progress, event)
	}
	if err := service.uploadSupportData(context.Background(), testUploadID, relativeFolder, []string{"projectConfiguration", "projectContent"}, server.URL); err != nil {
		t.Fatal(err)
	}

	if len(fake.paths) != 2 {
		t.Fatalf("expected an S3 upload and completion notification, got %d requests", len(fake.paths))
	}
	if fake.methods[0] != http.MethodPut {
		t.Errorf("expected a PUT, got %s", fake.methods[0])
	}
	if fake.methods[1] != http.MethodPost || fake.paths[1] != "/support-data/"+testRequestID+"/upload" {
		t.Errorf("unexpected completion request: %s %q", fake.methods[1], fake.paths[1])
	}
	// File names arrive in batches whose sizes depend on timing, so compare the phases
	// and the names in order rather than the exact events.
	var phases []string
	var progressFiles []string
	for _, event := range progress {
		if event.UploadID != testUploadID {
			t.Errorf("progress event has upload ID %q, want %q", event.UploadID, testUploadID)
		}
		if len(phases) == 0 || phases[len(phases)-1] != event.Phase {
			phases = append(phases, event.Phase)
		}
		progressFiles = append(progressFiles, event.FileNames...)
	}
	wantPhases := []string{uploadPhaseCompressing, uploadPhaseUploading}
	if !reflect.DeepEqual(phases, wantPhases) {
		t.Errorf("progress phases = %v, want %v", phases, wantPhases)
	}
	wantFiles := []string{"Demo.appDef", "Demo_data/books/GEN.usfm", "Demo_data/images/nested/cover.png"}
	if !reflect.DeepEqual(progressFiles, wantFiles) {
		t.Errorf("progress file names = %v, want %v", progressFiles, wantFiles)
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
	want := []string{"Demo.appDef", "Demo_data/books/GEN.usfm", "Demo_data/images/nested/cover.png"}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Errorf("zip entries = %v, want %v", names, want)
	}
	if entries["Demo_data/books/GEN.usfm"] != "book content" {
		t.Errorf("zip content for GEN.usfm = %q", entries["Demo_data/books/GEN.usfm"])
	}
}

func TestUploadSupportDataDoesNotMarkCompleteWhenS3Fails(t *testing.T) {
	fake := &fakeS3{putStatus: http.StatusInternalServerError}
	server := httptest.NewServer(fake)
	defer server.Close()

	folder := writeProject(t, map[string]string{
		"Demo.appDef":              "{}",
		"Demo_data/books/GEN.usfm": "book content",
	})
	service := &UploadService{
		token: &UploadToken{
			AccessKeyID:     "ASIAEXAMPLE",
			SecretAccessKey: "secret",
			SessionToken:    "session",
			Expiration:      time.Now().Add(time.Hour),
			Region:          "us-east-1",
			URL:             "s3://bucket/folder",
		},
		uploadCompleteURL: server.URL + "/support-data/" + testRequestID + "/upload",
	}

	if err := service.uploadSupportData(context.Background(), testUploadID, folder, []string{"projectConfiguration", "projectContent"}, server.URL); err == nil {
		t.Fatal("expected an error when the S3 upload fails")
	}
	for _, method := range fake.methods {
		if method == http.MethodPost {
			t.Error("sent completion notification despite the failed S3 upload")
		}
	}
}

func TestUploadSupportDataReportsCompletionFailure(t *testing.T) {
	fake := &fakeS3{completionStatus: http.StatusInternalServerError}
	server := httptest.NewServer(fake)
	defer server.Close()

	folder := writeProject(t, map[string]string{
		"Demo.appDef":              "{}",
		"Demo_data/books/GEN.usfm": "book content",
	})
	service := &UploadService{
		token: &UploadToken{
			AccessKeyID:     "ASIAEXAMPLE",
			SecretAccessKey: "secret",
			SessionToken:    "session",
			Expiration:      time.Now().Add(time.Hour),
			Region:          "us-east-1",
			URL:             "s3://bucket/folder",
		},
		uploadCompleteURL: server.URL + "/support-data/" + testRequestID + "/upload",
	}

	err := service.uploadSupportData(context.Background(), testUploadID, folder, []string{"projectConfiguration", "projectContent"}, server.URL)
	if err == nil || !strings.Contains(err.Error(), "could not mark the request complete") {
		t.Fatalf("expected a completion error, got %v", err)
	}
	if len(fake.methods) != uploadCompletionAttempts+1 || fake.methods[0] != http.MethodPut {
		t.Fatalf("expected an S3 upload followed by %d completion attempts, got %v", uploadCompletionAttempts, fake.methods)
	}
	for _, method := range fake.methods[1:] {
		if method != http.MethodPost {
			t.Errorf("expected only completion POSTs after S3 upload, got %v", fake.methods)
		}
	}
}

func TestUploadSupportDataRetriesCompletionAfterCancellation(t *testing.T) {
	var mu sync.Mutex
	completionAttempts := 0
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if r.Method == http.MethodPost {
			mu.Lock()
			completionAttempts++
			attempt := completionAttempts
			mu.Unlock()
			if attempt == 1 {
				cancel()
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	folder := writeProject(t, map[string]string{
		"Demo.appDef":              "{}",
		"Demo_data/books/GEN.usfm": "book content",
	})
	service := &UploadService{
		token: &UploadToken{
			AccessKeyID:     "ASIAEXAMPLE",
			SecretAccessKey: "secret",
			SessionToken:    "session",
			Expiration:      time.Now().Add(time.Hour),
			Region:          "us-east-1",
			URL:             "s3://bucket/folder",
		},
		uploadCompleteURL: server.URL + "/support-data/" + testRequestID + "/upload",
	}

	if err := service.uploadSupportData(ctx, testUploadID, folder, []string{"projectConfiguration"}, server.URL); err != nil {
		t.Fatalf("upload failed after completion retry: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if completionAttempts != 2 {
		t.Errorf("completion attempts = %d, want 2", completionAttempts)
	}
}

func TestCancelUploadStopsCompression(t *testing.T) {
	fake := &fakeS3{}
	server := httptest.NewServer(fake)
	defer server.Close()

	folder := writeProject(t, map[string]string{
		"Demo.appDef":              "{}",
		"Demo_data/books/GEN.usfm": "book content",
	})
	service := &UploadService{
		token: &UploadToken{
			AccessKeyID:     "ASIAEXAMPLE",
			SecretAccessKey: "secret",
			SessionToken:    "session",
			Expiration:      time.Now().Add(time.Hour),
			Region:          "us-east-1",
			URL:             "s3://bucket/folder",
		},
		uploadCompleteURL: server.URL + "/support-data/" + testRequestID + "/upload",
	}
	service.reportProgress = func(event UploadProgressEvent) {
		if len(event.FileNames) > 0 {
			service.CancelUpload(testUploadID)
		}
	}

	err := service.uploadSupportData(context.Background(), testUploadID, folder, []string{"projectConfiguration", "projectContent"}, server.URL)
	if code := errorCode(err); code != ErrUploadCancelled {
		t.Fatalf("error code = %q, want %q (error: %v)", code, ErrUploadCancelled, err)
	}
	if len(fake.methods) != 0 {
		t.Errorf("expected no S3 or completion requests, got %v", fake.methods)
	}
}

// A cancel that arrives after the zip reached S3 cannot stop the upload, so the
// upload must report that it completed rather than that it was cancelled.
func TestCancelUploadDuringCompletionReportsSuccess(t *testing.T) {
	var service *UploadService
	completed := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if r.Method == http.MethodPost {
			service.CancelUpload(testUploadID)
			completed = true
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	folder := writeProject(t, map[string]string{"Demo.appDef": "{}"})
	service = &UploadService{
		token: &UploadToken{
			AccessKeyID:     "ASIAEXAMPLE",
			SecretAccessKey: "secret",
			SessionToken:    "session",
			Expiration:      time.Now().Add(time.Hour),
			Region:          "us-east-1",
			URL:             "s3://bucket/folder",
		},
		uploadCompleteURL: server.URL + "/support-data/" + testRequestID + "/upload",
	}

	if err := service.uploadSupportData(context.Background(), testUploadID, folder, []string{"projectConfiguration"}, server.URL); err != nil {
		t.Fatalf("upload cancelled during completion returned %v, want success", err)
	}
	if !completed {
		t.Error("expected the completion request to be sent")
	}
}

func TestCancelUploadIgnoresOtherUploadID(t *testing.T) {
	fake := &fakeS3{}
	server := httptest.NewServer(fake)
	defer server.Close()

	folder := writeProject(t, map[string]string{"Demo.appDef": "{}"})
	service := &UploadService{
		token: &UploadToken{
			AccessKeyID:     "ASIAEXAMPLE",
			SecretAccessKey: "secret",
			SessionToken:    "session",
			Expiration:      time.Now().Add(time.Hour),
			Region:          "us-east-1",
			URL:             "s3://bucket/folder",
		},
		uploadCompleteURL: server.URL + "/support-data/" + testRequestID + "/upload",
	}
	service.reportProgress = func(event UploadProgressEvent) {
		service.CancelUpload("some-other-upload")
	}

	if err := service.uploadSupportData(context.Background(), testUploadID, folder, []string{"projectConfiguration"}, server.URL); err != nil {
		t.Fatalf("cancelling a different upload stopped this one: %v", err)
	}
}

func TestUploadSupportDataRefusesConcurrentUpload(t *testing.T) {
	putStarted := make(chan struct{})
	releasePut := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if r.Method == http.MethodPut {
			close(putStarted)
			<-releasePut
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	folder := writeProject(t, map[string]string{"Demo.appDef": "{}"})
	service := &UploadService{
		token: &UploadToken{
			AccessKeyID:     "ASIAEXAMPLE",
			SecretAccessKey: "secret",
			SessionToken:    "session",
			Expiration:      time.Now().Add(time.Hour),
			Region:          "us-east-1",
			URL:             "s3://bucket/folder",
		},
		uploadCompleteURL: server.URL + "/support-data/" + testRequestID + "/upload",
	}
	var progressMu sync.Mutex
	var progress []UploadProgressEvent
	service.reportProgress = func(event UploadProgressEvent) {
		progressMu.Lock()
		progress = append(progress, event)
		progressMu.Unlock()
	}

	firstDone := make(chan error, 1)
	go func() {
		firstDone <- service.uploadSupportData(context.Background(), "first", folder, []string{"projectConfiguration"}, server.URL)
	}()
	<-putStarted

	err := service.uploadSupportData(context.Background(), "second", folder, []string{"projectConfiguration"}, server.URL)
	if code := errorCode(err); code != ErrUploadInProgress {
		t.Errorf("second upload error code = %q, want %q (error: %v)", code, ErrUploadInProgress, err)
	}
	close(releasePut)
	if err := <-firstDone; err != nil {
		t.Fatalf("first upload failed: %v", err)
	}
	progressMu.Lock()
	for _, event := range progress {
		if event.UploadID != "first" {
			t.Errorf("refused upload sent progress event %#v", event)
		}
	}
	progressMu.Unlock()
}

func TestWriteSupportZipReportsOnlyAddedFiles(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read files without read permission")
	}
	folder := writeProject(t, map[string]string{
		"Demo.appDef":                "{}",
		"Demo_data/images/cover.png": "image",
	})
	unreadable := filepath.Join(folder, "Demo_data", "images", "cover.png")
	if err := os.Chmod(unreadable, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(unreadable, 0o644) })

	var added []string
	err := writeSupportZip(context.Background(), io.Discard, folder,
		[]string{"Demo.appDef", filepath.FromSlash("Demo_data/images/cover.png")},
		func(name string) { added = append(added, name) })
	if err == nil {
		t.Fatal("expected an error for an unreadable file")
	}
	if want := []string{"Demo.appDef"}; !reflect.DeepEqual(added, want) {
		t.Errorf("reported files = %v, want %v", added, want)
	}
}

func TestProgressBatcherSendsBatches(t *testing.T) {
	var batches [][]string
	b := progressBatcher{interval: time.Hour, send: func(names []string) {
		batches = append(batches, names)
	}}
	b.add("a")
	b.add("b")
	b.add("c")
	b.flush()
	b.flush()

	want := [][]string{{"a"}, {"b", "c"}}
	if !reflect.DeepEqual(batches, want) {
		t.Errorf("batches = %v, want %v", batches, want)
	}
}

func TestCancelUploadWithoutUploadDoesNothing(t *testing.T) {
	(&UploadService{}).CancelUpload(testUploadID)
}

func TestUploadSupportDataRequiresProjectContent(t *testing.T) {
	for _, test := range []struct {
		name               string
		emptyContentFolder bool
		items              []string
		wantError          string
	}{
		{
			name:      "missing content folder",
			items:     []string{"projectContent"},
			wantError: "not found",
		},
		{
			name:               "empty content folder with appDef selected",
			emptyContentFolder: true,
			items:              []string{"projectConfiguration", "projectContent"},
			wantError:          "contains no files",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			folder := writeProject(t, map[string]string{"Demo.appDef": "{}"})
			if test.emptyContentFolder {
				if err := os.MkdirAll(filepath.Join(folder, "Demo_data", "empty"), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			fake := &fakeS3{}
			server := httptest.NewServer(fake)
			defer server.Close()

			service := &UploadService{
				token: &UploadToken{
					AccessKeyID:     "ASIAEXAMPLE",
					SecretAccessKey: "secret",
					SessionToken:    "session",
					Expiration:      time.Now().Add(time.Hour),
					Region:          "us-east-1",
					URL:             "s3://bucket/folder",
				},
				uploadCompleteURL: server.URL + "/support-data/" + testRequestID + "/upload",
			}
			err := service.uploadSupportData(context.Background(), testUploadID, folder, test.items, server.URL)
			if err == nil {
				t.Fatal("expected an error when no support data files are available")
			}
			if !strings.Contains(err.Error(), test.wantError) {
				t.Errorf("error = %q, want it to contain %q", err, test.wantError)
			}
			if len(fake.paths) != 0 {
				t.Errorf("expected no upload, got %d", len(fake.paths))
			}
		})
	}
}

func TestUploadSupportDataAllowsConfigurationOnly(t *testing.T) {
	fake := &fakeS3{}
	server := httptest.NewServer(fake)
	defer server.Close()

	folder := writeProject(t, map[string]string{
		"Demo.appDef": `{"name":"Demo"}`,
	})
	service := &UploadService{
		token: &UploadToken{
			AccessKeyID:     "ASIAEXAMPLE",
			SecretAccessKey: "secret",
			SessionToken:    "session",
			Expiration:      time.Now().Add(time.Hour),
			Region:          "us-east-1",
			URL:             "s3://bucket/folder",
		},
		uploadCompleteURL: server.URL + "/support-data/" + testRequestID + "/upload",
	}

	if err := service.uploadSupportData(context.Background(), testUploadID, folder, []string{"projectConfiguration"}, server.URL); err != nil {
		t.Fatal(err)
	}
	if len(fake.bodies) != 2 {
		t.Fatalf("expected an S3 upload and completion notification, got %d requests", len(fake.bodies))
	}
	entries := zipEntries(t, fake.bodies[0])
	if len(entries) != 1 || entries["Demo.appDef"] != `{"name":"Demo"}` {
		t.Errorf("configuration-only zip entries = %v, want only Demo.appDef", entries)
	}
}

func TestUploadSupportDataHonorsSelection(t *testing.T) {
	fake := &fakeS3{}
	server := httptest.NewServer(fake)
	defer server.Close()

	folder := writeProject(t, map[string]string{
		"Demo.appDef":              `{"name":"Demo"}`,
		"Demo_data/books/GEN.usfm": "book content",
	})
	service := &UploadService{
		token: &UploadToken{
			AccessKeyID:     "ASIAEXAMPLE",
			SecretAccessKey: "secret",
			SessionToken:    "session",
			Expiration:      time.Now().Add(time.Hour),
			Region:          "us-east-1",
			URL:             "s3://bucket/folder",
		},
		uploadCompleteURL: server.URL + "/support-data/" + testRequestID + "/upload",
	}

	if err := service.uploadSupportData(context.Background(), testUploadID, folder, []string{"projectContent"}, server.URL); err != nil {
		t.Fatal(err)
	}
	if len(fake.bodies) != 2 {
		t.Fatalf("expected an S3 upload and completion notification, got %d requests", len(fake.bodies))
	}
	entries := zipEntries(t, fake.bodies[0])
	if _, ok := entries["Demo.appDef"]; ok {
		t.Error("zip contains Demo.appDef even though projectConfiguration was not selected")
	}
	if entries["Demo_data/books/GEN.usfm"] != "book content" {
		t.Errorf("zip content for GEN.usfm = %q", entries["Demo_data/books/GEN.usfm"])
	}
}

func TestUploadSupportDataRejectsInvalidSelection(t *testing.T) {
	for _, test := range []struct {
		name  string
		items []string
	}{
		{name: "empty selection"},
		{name: "unknown selection", items: []string{"unknownItem"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			fake := &fakeS3{}
			server := httptest.NewServer(fake)
			defer server.Close()

			folder := writeProject(t, map[string]string{
				"Demo.appDef":              "{}",
				"Demo_data/books/GEN.usfm": "book content",
			})
			service := &UploadService{token: &UploadToken{
				AccessKeyID:     "ASIAEXAMPLE",
				SecretAccessKey: "secret",
				SessionToken:    "session",
				Expiration:      time.Now().Add(time.Hour),
				Region:          "us-east-1",
				URL:             "s3://bucket/folder",
			}}
			if err := service.uploadSupportData(context.Background(), testUploadID, folder, test.items, server.URL); err == nil {
				t.Fatal("expected an error for an invalid selection")
			}
			if len(fake.paths) != 0 {
				t.Errorf("expected no upload, got %d", len(fake.paths))
			}
		})
	}
}

func TestUploadSupportDataRequiresAccess(t *testing.T) {
	folder := writeProject(t, map[string]string{
		"Demo.appDef":              "{}",
		"Demo_data/books/GEN.usfm": "book content",
	})
	service := &UploadService{}
	if err := service.UploadSupportData(context.Background(), testUploadID, folder, []string{"projectConfiguration"}); err == nil {
		t.Error("expected an error when no upload access was granted")
	}
}

func TestUploadSupportDataRejectsExpiredToken(t *testing.T) {
	folder := writeProject(t, map[string]string{"Demo.appDef": "{}"})
	service := &UploadService{token: &UploadToken{
		Expiration: time.Now().Add(-time.Minute),
		URL:        "s3://bucket/folder",
	}}
	err := service.UploadSupportData(context.Background(), testUploadID, folder, []string{"projectConfiguration"})
	if err == nil {
		t.Error("expected an error for an expired token")
	} else if code := errorCode(err); code != ErrUploadTokenExpired {
		t.Errorf("error code = %q, want %q", code, ErrUploadTokenExpired)
	}
}

func TestUploadSupportDataReportsExpiredTokenDuringUpload(t *testing.T) {
	for _, code := range []string{"ExpiredToken", "ExpiredTokenException"} {
		t.Run(code, func(t *testing.T) {
			fake := &fakeS3{putErrorCode: code}
			server := httptest.NewServer(fake)
			defer server.Close()

			folder := writeProject(t, map[string]string{
				"Demo.appDef":              "{}",
				"Demo_data/books/GEN.usfm": "book content",
			})
			service := &UploadService{
				token: &UploadToken{
					AccessKeyID:     "ASIAEXAMPLE",
					SecretAccessKey: "secret",
					SessionToken:    "session",
					Expiration:      time.Now().Add(time.Hour),
					Region:          "us-east-1",
					URL:             "s3://bucket/folder",
				},
				uploadCompleteURL: server.URL + "/support-data/" + testRequestID + "/upload",
			}

			err := service.uploadSupportData(context.Background(), testUploadID, folder, []string{"projectConfiguration", "projectContent"}, server.URL)
			if code := errorCode(err); code != ErrUploadTokenExpired {
				t.Fatalf("error code = %q, want %q (error: %v)", code, ErrUploadTokenExpired, err)
			}
			for _, method := range fake.methods {
				if method == http.MethodPost {
					t.Error("sent completion notification despite the expired token")
				}
			}
		})
	}
}

func TestUploadSupportDataNeedsAppDef(t *testing.T) {
	folder := writeProject(t, map[string]string{"config/settings.json": "{}"})
	service := &UploadService{token: &UploadToken{
		Expiration: time.Now().Add(time.Hour),
		URL:        "s3://bucket/folder",
	}}
	if err := service.UploadSupportData(context.Background(), testUploadID, folder, []string{"projectConfiguration"}); err == nil {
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
