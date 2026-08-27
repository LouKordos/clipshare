package main

import (
	"bytes"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSanitizeFilenameRejectsUnsafeNames(t *testing.T) {
	unsafe := []string{"", ".", "..", "../secret", `..\\secret`, "a/b.txt", `a\\b.txt`, "\x00bad"}
	for _, name := range unsafe {
		if _, err := sanitizeFilename(name); err == nil {
			t.Fatalf("sanitizeFilename(%q) should fail", name)
		}
	}
}

func TestSanitizeFilenameAcceptsOrdinaryFilename(t *testing.T) {
	got, err := sanitizeFilename("Screenshot 2026-08-27.png")
	if err != nil {
		t.Fatal(err)
	}
	if got != "Screenshot 2026-08-27.png" {
		t.Fatalf("got %q", got)
	}
}

func TestUniqueFilePathAddsNumericSuffix(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "image.png"), []byte("one"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "image (2).png"), []byte("two"), 0o600); err != nil {
		t.Fatal(err)
	}

	path, name, err := uniqueFilePath(dir, "image.png")
	if err != nil {
		t.Fatal(err)
	}
	if name != "image (3).png" {
		t.Fatalf("got name %q", name)
	}
	if path != filepath.Join(dir, name) {
		t.Fatalf("got path %q", path)
	}
}

func TestStateUpdateIncrementsRevisionAndPersists(t *testing.T) {
	dir := t.TempDir()
	textPath := filepath.Join(dir, "text.txt")
	state := newSharedState(textPath, "old")

	revision, changed, err := state.updateText("new")
	if err != nil {
		t.Fatal(err)
	}
	if !changed || revision != 1 {
		t.Fatalf("changed=%v revision=%d", changed, revision)
	}

	data, err := os.ReadFile(textPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "new" {
		t.Fatalf("persisted %q", string(data))
	}

	revision, changed, err = state.updateText("new")
	if err != nil {
		t.Fatal(err)
	}
	if changed || revision != 1 {
		t.Fatalf("unchanged update changed=%v revision=%d", changed, revision)
	}
}

func TestPutTextRejectsOversizedBody(t *testing.T) {
	app := newTestApp(t, 4, 1024)
	req := httptest.NewRequest(http.MethodPut, "/api/text", strings.NewReader("12345"))
	req.Header.Set(requestHeaderName, requestHeaderValue)
	rec := httptest.NewRecorder()

	app.routes().ServeHTTP(rec, req)

	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status=%d body=%q", rec.Code, rec.Body.String())
	}
}

func TestMutationRequiresCustomHeader(t *testing.T) {
	app := newTestApp(t, 1024, 1024)
	req := httptest.NewRequest(http.MethodPut, "/api/text", strings.NewReader("hello"))
	rec := httptest.NewRecorder()

	app.routes().ServeHTTP(rec, req)

	if rec.Code != http.StatusForbidden {
		t.Fatalf("status=%d body=%q", rec.Code, rec.Body.String())
	}
}

func TestUploadStreamsFileAndListsIt(t *testing.T) {
	app := newTestApp(t, 1024, 1024)

	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("files", "hello.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(part, "hello world"); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/files", &body)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	req.Header.Set(requestHeaderName, requestHeaderValue)
	rec := httptest.NewRecorder()

	app.routes().ServeHTTP(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("status=%d body=%q", rec.Code, rec.Body.String())
	}
	data, err := os.ReadFile(filepath.Join(app.attachmentsDir, "hello.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "hello world" {
		t.Fatalf("stored %q", string(data))
	}
}

func newTestApp(t *testing.T, maxTextBytes, maxUploadBytes int64) *application {
	t.Helper()
	dataDir := t.TempDir()
	attachmentsDir := filepath.Join(dataDir, "attachments")
	if err := os.MkdirAll(attachmentsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	return &application{
		state:          newSharedState(filepath.Join(dataDir, "text.txt"), ""),
		attachmentsDir: attachmentsDir,
		maxTextBytes:   maxTextBytes,
		maxUploadBytes: maxUploadBytes,
		broker:         newEventBroker(),
	}
}

func TestParseByteSize(t *testing.T) {
	cases := map[string]int64{
		"0":    0,
		"512":  512,
		"16K":  16 << 10,
		"16m":  16 << 20,
		"1G":   1 << 30,
		" 2 G": 2 << 30,
	}
	for input, want := range cases {
		got, err := parseByteSize(input)
		if err != nil {
			t.Fatalf("parseByteSize(%q): %v", input, err)
		}
		if got != want {
			t.Fatalf("parseByteSize(%q)=%d want %d", input, got, want)
		}
	}
}

func TestUploadRejectsFileContentBeyondLimit(t *testing.T) {
	app := newTestApp(t, 1024, 4)

	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("files", "too-big.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(part, "12345"); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/files", &body)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	req.Header.Set(requestHeaderName, requestHeaderValue)
	rec := httptest.NewRecorder()

	app.routes().ServeHTTP(rec, req)

	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status=%d body=%q", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(app.attachmentsDir, "too-big.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("oversized upload should not remain on disk; stat err=%v", err)
	}
}

func TestOversizedMultiFileUploadRollsBackEarlierFiles(t *testing.T) {
	app := newTestApp(t, 1024, 5)

	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	first, err := writer.CreateFormFile("files", "first.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(first, "123"); err != nil {
		t.Fatal(err)
	}
	second, err := writer.CreateFormFile("files", "second.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(second, "456"); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/files", &body)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	req.Header.Set(requestHeaderName, requestHeaderValue)
	rec := httptest.NewRecorder()
	app.routes().ServeHTTP(rec, req)

	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status=%d body=%q", rec.Code, rec.Body.String())
	}
	entries, err := os.ReadDir(app.attachmentsDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("failed upload left %d files behind", len(entries))
	}
}

func TestDefaultLimitsAreLargeEnoughForClipboardUse(t *testing.T) {
	if defaultMaxText != "128M" {
		t.Fatalf("defaultMaxText=%q want %q", defaultMaxText, "128M")
	}
	if defaultMaxUpload != "16G" {
		t.Fatalf("defaultMaxUpload=%q want %q", defaultMaxUpload, "16G")
	}
}

func TestEmbeddedUIIncludesUploadProgress(t *testing.T) {
	data, err := webFiles.ReadFile("web/index.html")
	if err != nil {
		t.Fatal(err)
	}
	page := string(data)
	for _, required := range []string{
		`id="uploadProgress"`,
		`new XMLHttpRequest()`,
		`request.upload.addEventListener("progress"`,
	} {
		if !strings.Contains(page, required) {
			t.Fatalf("embedded UI missing %q", required)
		}
	}
}
