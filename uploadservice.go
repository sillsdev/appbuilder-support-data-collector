package main

import (
	"archive/zip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/feature/s3/manager"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
)

var httpClient = &http.Client{Timeout: 30 * time.Second}

// uploadTimeout limits how long the upload of a support data zip may take.
const uploadTimeout = time.Hour

const (
	uploadCompletionTimeout        = 30 * time.Second
	uploadCompletionAttemptTimeout = 10 * time.Second
	uploadCompletionAttempts       = 3
)

// Error codes returned to the frontend for upload access and upload failures.
const (
	ErrInvalidURL         = "invalid_url"
	ErrUnreachable        = "unreachable"
	ErrAccessDenied       = "access_denied"
	ErrInvalidToken       = "invalid_token"
	ErrReplaced           = "replaced"
	ErrUploadTokenExpired = "upload_token_expired"
	ErrUploadCancelled    = "upload_cancelled"
	ErrUploadInProgress   = "upload_in_progress"
)

const (
	uploadProgressEventName = "upload:progress"
	uploadPhaseCompressing  = "compressing"
	uploadPhaseUploading    = "uploading"
)

// uploadProgressInterval is the least time between events that list compressed files, so a
// project with thousands of files sends a few batches a second rather than an event per file.
const uploadProgressInterval = 100 * time.Millisecond

type UploadProgressEvent struct {
	// UploadID is the ID the frontend gave UploadSupportData, so it can ignore events
	// from an earlier upload that is still finishing.
	UploadID  string   `json:"uploadId"`
	Phase     string   `json:"phase"`
	FileNames []string `json:"fileNames,omitempty"`
}

// UploadAccessError's message is a code the frontend can localize. Err is the detail, for logs only.
type UploadAccessError struct {
	Code string
	Err  error
}

func (e *UploadAccessError) Error() string { return e.Code }
func (e *UploadAccessError) Unwrap() error { return e.Err }

func accessError(code string, err error) error {
	log.Printf("upload access failed (%s): %v", code, err)
	return &UploadAccessError{Code: code, Err: err}
}

// UploadToken is the temporary AWS access that Scriptoria gives for uploading support data.
type UploadToken struct {
	AccessKeyID     string    `json:"AccessKeyId"`
	SecretAccessKey string    `json:"SecretAccessKey"`
	SessionToken    string    `json:"SessionToken"`
	Expiration      time.Time `json:"Expiration"`
	Region          string    `json:"Region"`
	// URL is the s3://bucket/folder that the token can upload to.
	URL string `json:"Url"`
}

func (t *UploadToken) validate() error {
	if t.AccessKeyID == "" || t.SecretAccessKey == "" || t.SessionToken == "" || !strings.HasPrefix(t.URL, "s3://") {
		return errors.New("the support system sent an incomplete upload token")
	}
	if !t.Expiration.After(time.Now()) {
		return errors.New("the support system sent an expired upload token")
	}
	return nil
}

// UploadService gets access to upload support data to the support system.
type UploadService struct {
	mu sync.Mutex
	// token is kept here for the upload, so the credentials never reach the frontend.
	token             *UploadToken
	uploadCompleteURL string
	gen               int
	reportProgress    func(UploadProgressEvent)
	// cancelUpload cancels the running upload; it is nil when no upload is running.
	cancelUpload   context.CancelFunc
	activeUploadID string
}

func (s *UploadService) sendProgress(event UploadProgressEvent) {
	if s.reportProgress != nil {
		s.reportProgress(event)
	}
}

func isLoopback(u *url.URL) bool {
	host := u.Hostname()
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// GetUploadAccess asks Scriptoria for a token to upload to the support request
// that uploadURL links to, e.g. https://app.scriptoria.io/support-data/<id>.
func (s *UploadService) GetUploadAccess(uploadURL string) error {
	s.mu.Lock()
	s.gen++
	gen := s.gen
	s.token = nil
	s.uploadCompleteURL = ""
	s.mu.Unlock()

	u, err := url.Parse(strings.TrimSpace(uploadURL))
	if err != nil {
		return accessError(ErrInvalidURL, err)
	}
	secure := u.Scheme == "https" || (u.Scheme == "http" && isLoopback(u))
	id, ok := strings.CutPrefix(u.Path, "/support-data/")
	if !secure || u.Host == "" || !ok || id == "" || strings.Contains(id, "/") {
		return accessError(ErrInvalidURL, fmt.Errorf("%q is not a valid upload location", uploadURL))
	}
	tokenURL := u.Scheme + "://" + u.Host + "/support-data/" + url.PathEscape(id) + "/token"
	uploadCompleteURL := u.Scheme + "://" + u.Host + "/support-data/" + url.PathEscape(id) + "/upload"

	req, err := http.NewRequest(http.MethodPost, tokenURL, nil)
	if err != nil {
		return accessError(ErrInvalidURL, err)
	}
	req.Header.Set("Use", "Upload")

	res, err := httpClient.Do(req)
	if err != nil {
		return accessError(ErrUnreachable, err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return accessError(ErrAccessDenied, fmt.Errorf("token request returned %s", res.Status))
	}

	var token UploadToken
	if err := json.NewDecoder(res.Body).Decode(&token); err != nil {
		return accessError(ErrInvalidToken, err)
	}
	if err := token.validate(); err != nil {
		return accessError(ErrInvalidToken, err)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if gen != s.gen {
		return accessError(ErrReplaced, errors.New("a newer upload access request replaced this one"))
	}
	s.token = &token
	s.uploadCompleteURL = uploadCompleteURL
	return nil
}

// UploadSupportData zips the selected project data in folder and uploads the zip
// to the S3 location given by the token from GetUploadAccess. uploadID identifies this
// upload in its progress events and to CancelUpload.
func (s *UploadService) UploadSupportData(ctx context.Context, uploadID, folder string, items []string) error {
	return s.uploadSupportData(ctx, uploadID, folder, items, "")
}

// CancelUpload asks the upload with uploadID to stop, if it is the one running.
// UploadSupportData still returns what actually happened: once the zip has reached S3
// the upload completes, so the frontend must wait for it.
func (s *UploadService) CancelUpload(uploadID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cancelUpload != nil && s.activeUploadID == uploadID {
		s.cancelUpload()
	}
}

// uploadSupportData does the work of UploadSupportData. endpoint overrides the S3 endpoint for tests.
func (s *UploadService) uploadSupportData(ctx context.Context, uploadID, folder string, items []string, endpoint string) error {
	uploadCtx, cancel := context.WithTimeout(ctx, uploadTimeout)
	defer cancel()
	// Only one upload runs at a time, so a cancelled upload that is still finishing
	// cannot mix its progress or its zip with a new one.
	s.mu.Lock()
	if s.cancelUpload != nil {
		running := s.activeUploadID
		s.mu.Unlock()
		log.Printf("support data upload failed (%s): upload %q is still running", ErrUploadInProgress, running)
		return &UploadAccessError{Code: ErrUploadInProgress, Err: errors.New("another upload is still running")}
	}
	s.cancelUpload = cancel
	s.activeUploadID = uploadID
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.cancelUpload = nil
		s.activeUploadID = ""
		s.mu.Unlock()
	}()
	sendProgress := func(event UploadProgressEvent) {
		event.UploadID = uploadID
		s.sendProgress(event)
	}
	if err := uploadContextError(uploadCtx, uploadCtx.Err()); err != nil {
		return err
	}

	s.mu.Lock()
	token := s.token
	uploadCompleteURL := s.uploadCompleteURL
	s.mu.Unlock()
	if token == nil {
		return errors.New("access to upload has not been granted")
	}
	if time.Now().After(token.Expiration) {
		return uploadTokenExpiredError(errors.New("access to upload has expired; get access again"))
	}

	folder, err := filepath.Abs(folder)
	if err != nil {
		return fmt.Errorf("could not resolve project folder: %w", err)
	}

	projectName, files, err := findProjectFiles(uploadCtx, folder, items)
	if err != nil {
		return uploadContextError(uploadCtx, err)
	}
	if uploadCompleteURL == "" {
		return errors.New("upload completion endpoint has not been set")
	}
	if err := uploadContextError(uploadCtx, uploadCtx.Err()); err != nil {
		return err
	}

	zipFile, err := os.CreateTemp("", "support-data-*.zip")
	if err != nil {
		return err
	}
	defer os.Remove(zipFile.Name())
	defer zipFile.Close()

	sendProgress(UploadProgressEvent{Phase: uploadPhaseCompressing})
	fileBatch := progressBatcher{interval: uploadProgressInterval, send: func(fileNames []string) {
		sendProgress(UploadProgressEvent{Phase: uploadPhaseCompressing, FileNames: fileNames})
	}}
	err = writeSupportZip(uploadCtx, zipFile, folder, files, fileBatch.add)
	fileBatch.flush()
	if err != nil {
		return uploadContextError(uploadCtx, err)
	}
	if _, err := zipFile.Seek(0, io.SeekStart); err != nil {
		return err
	}

	bucket, prefix, err := parseUploadLocation(token.URL)
	if err != nil {
		return err
	}
	name := fmt.Sprintf("%s-%s.zip", projectName, time.Now().UTC().Format("20060102-150405"))
	if err := uploadContextError(uploadCtx, uploadCtx.Err()); err != nil {
		return err
	}
	sendProgress(UploadProgressEvent{Phase: uploadPhaseUploading})
	if err := uploadToS3(uploadCtx, token, endpoint, bucket, path.Join(prefix, name), zipFile); err != nil {
		return err
	}
	completionCtx, cancelCompletion := context.WithTimeout(context.WithoutCancel(uploadCtx), uploadCompletionTimeout)
	defer cancelCompletion()
	if err := markUploadCompleteWithRetry(completionCtx, uploadCompleteURL); err != nil {
		return fmt.Errorf("support data was uploaded to S3, but could not mark the request complete: %w", err)
	}
	return nil
}

// progressBatcher collects file names and sends them at most once per interval.
type progressBatcher struct {
	interval time.Duration
	send     func([]string)
	pending  []string
	lastSent time.Time
}

func (b *progressBatcher) add(fileName string) {
	b.pending = append(b.pending, fileName)
	if time.Since(b.lastSent) >= b.interval {
		b.flush()
	}
}

// flush sends any file names not yet sent.
func (b *progressBatcher) flush() {
	if len(b.pending) == 0 {
		return
	}
	b.send(b.pending)
	b.pending = nil
	b.lastSent = time.Now()
}

func uploadContextError(ctx context.Context, err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
		if !errors.Is(err, context.Canceled) {
			err = ctx.Err()
		}
		log.Printf("support data upload failed (%s): %v", ErrUploadCancelled, err)
		return &UploadAccessError{Code: ErrUploadCancelled, Err: err}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

func markUploadComplete(ctx context.Context, endpoint string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, nil)
	if err != nil {
		return fmt.Errorf("could not create upload completion request: %w", err)
	}
	res, err := httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("could not send upload completion request: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusNoContent {
		return fmt.Errorf("upload completion returned %s", res.Status)
	}
	return nil
}

func markUploadCompleteWithRetry(ctx context.Context, endpoint string) error {
	var lastErr error
	for attempt := 0; attempt < uploadCompletionAttempts; attempt++ {
		attemptCtx, cancel := context.WithTimeout(ctx, uploadCompletionAttemptTimeout)
		lastErr = markUploadComplete(attemptCtx, endpoint)
		cancel()
		if lastErr == nil {
			return nil
		}
		if attempt == uploadCompletionAttempts-1 {
			break
		}

		timer := time.NewTimer(time.Duration(attempt+1) * 250 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return lastErr
		case <-timer.C:
		}
	}
	return lastErr
}

// findProjectFiles returns selected files relative to the project folder. It errors if selected
// project content is missing or contains no regular files.
func findProjectFiles(ctx context.Context, folder string, items []string) (string, []string, error) {
	if err := ctx.Err(); err != nil {
		return "", nil, err
	}
	if len(items) == 0 {
		return "", nil, errors.New("no project data selected for upload")
	}
	selected := make(map[string]struct{}, len(items))
	for _, item := range items {
		switch item {
		case "projectConfiguration", "projectContent":
			selected[item] = struct{}{}
		default:
			return "", nil, fmt.Errorf("unknown project data selection %q", item)
		}
	}

	project, err := (&ProjectService{}).GetProjectInfo(folder)
	if err != nil {
		return "", nil, err
	}
	if err := ctx.Err(); err != nil {
		return "", nil, err
	}

	var files []string
	if _, ok := selected["projectConfiguration"]; ok {
		files = append(files, project.AppDefFileName)
	}
	_, contentSelected := selected["projectContent"]
	hasContentFiles := false
	if contentSelected {
		if project.ContentFolderName == "" {
			return "", nil, fmt.Errorf("project content folder %q not found in %s", project.Name+"_data", project.Folder)
		}
		contentFolder := filepath.Join(project.Folder, project.ContentFolderName)
		err = filepath.WalkDir(contentFolder, func(fullPath string, entry fs.DirEntry, walkErr error) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			if walkErr != nil {
				return walkErr
			}
			if entry.IsDir() {
				return nil
			}
			if entry.Type()&os.ModeSymlink != 0 {
				return fmt.Errorf("project content contains symbolic link %s", fullPath)
			}
			if !entry.Type().IsRegular() {
				return nil
			}
			rel, err := filepath.Rel(project.Folder, fullPath)
			if err != nil {
				return err
			}
			files = append(files, rel)
			hasContentFiles = true
			return nil
		})
		if err != nil {
			return "", nil, err
		}
	}
	if contentSelected && !hasContentFiles {
		return "", nil, fmt.Errorf("project content folder %q contains no files", project.ContentFolderName)
	}
	return project.Name, files, nil
}

// writeSupportZip writes the files, given relative to folder, into a zip archive on w.
// onFileAdded is called with each file's slash-separated name once it is in the archive.
func writeSupportZip(ctx context.Context, w io.Writer, folder string, files []string, onFileAdded func(string)) error {
	zw := zip.NewWriter(w)
	for _, rel := range files {
		if err := ctx.Err(); err != nil {
			_ = zw.Close()
			return err
		}
		if err := addZipFile(ctx, zw, filepath.Join(folder, filepath.FromSlash(rel)), rel); err != nil {
			zw.Close()
			return err
		}
		if onFileAdded != nil {
			onFileAdded(filepath.ToSlash(rel))
		}
	}
	if err := ctx.Err(); err != nil {
		_ = zw.Close()
		return err
	}
	return zw.Close()
}

func addZipFile(ctx context.Context, zw *zip.Writer, fullPath, name string) error {
	src, err := os.Open(fullPath)
	if err != nil {
		return err
	}
	defer src.Close()

	info, err := src.Stat()
	if err != nil {
		return err
	}
	header, err := zip.FileInfoHeader(info)
	if err != nil {
		return err
	}
	header.Name = filepath.ToSlash(name)
	header.Method = zip.Deflate

	dst, err := zw.CreateHeader(header)
	if err != nil {
		return err
	}
	_, err = io.Copy(dst, contextReader{ctx: ctx, reader: src})
	return err
}

type contextReader struct {
	ctx    context.Context
	reader io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.reader.Read(p)
}

// parseUploadLocation splits an s3://bucket/folder URL into the bucket and the folder key prefix.
func parseUploadLocation(raw string) (bucket, prefix string, err error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "s3" || u.Host == "" {
		return "", "", fmt.Errorf("the support system sent an invalid upload location %q", raw)
	}
	return u.Host, strings.Trim(u.Path, "/"), nil
}

// uploadToS3 uploads body to bucket/key using the token's temporary credentials.
// endpoint overrides the S3 endpoint and is empty except in tests.
func uploadToS3(ctx context.Context, token *UploadToken, endpoint, bucket, key string, body io.Reader) error {
	client := s3.New(s3.Options{
		Region: token.Region,
		Credentials: credentials.NewStaticCredentialsProvider(
			token.AccessKeyID, token.SecretAccessKey, token.SessionToken),
		UsePathStyle:               endpoint != "",
		RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired,
		BaseEndpoint:               optionalString(endpoint),
	})
	uploader := manager.NewUploader(client)

	_, err := uploader.Upload(ctx, &s3.PutObjectInput{
		Bucket: aws.String(bucket),
		Key:    aws.String(key),
		Body:   body,
	})
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
			return uploadContextError(ctx, err)
		}
		if isExpiredTokenError(err) {
			return uploadTokenExpiredError(err)
		}
		return fmt.Errorf("could not upload the support data: %w", err)
	}
	return nil
}

func isExpiredTokenError(err error) bool {
	var apiErr smithy.APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	switch apiErr.ErrorCode() {
	case "ExpiredToken", "ExpiredTokenException":
		return true
	default:
		return false
	}
}

func uploadTokenExpiredError(err error) error {
	log.Printf("support data upload failed (%s): %v", ErrUploadTokenExpired, err)
	return &UploadAccessError{Code: ErrUploadTokenExpired, Err: err}
}

// optionalString returns nil for an empty string, so the SDK keeps its default value.
func optionalString(s string) *string {
	if s == "" {
		return nil
	}
	return aws.String(s)
}
