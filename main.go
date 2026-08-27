package main

import (
	"bufio"
	"embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	requestHeaderName  = "X-Clipshare-Request"
	requestHeaderValue = "1"
	defaultMaxText     = "128M"
	defaultMaxUpload   = "16G"
)

//go:embed web/index.html
var webFiles embed.FS

type sharedState struct {
	mu       sync.RWMutex
	textPath string
	text     string
	revision uint64
}

func newSharedState(textPath, text string) *sharedState {
	return &sharedState{textPath: textPath, text: text}
}

func (s *sharedState) snapshot() (string, uint64) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.text, s.revision
}

func (s *sharedState) updateText(text string) (uint64, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if text == s.text {
		return s.revision, false, nil
	}
	if err := writeFileAtomic(s.textPath, []byte(text), 0o600); err != nil {
		return s.revision, false, err
	}
	s.text = text
	s.revision++
	return s.revision, true, nil
}

type event struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	Revision uint64 `json:"revision,omitempty"`
	ClientID string `json:"clientId,omitempty"`
}

type eventBroker struct {
	mu      sync.Mutex
	clients map[chan event]struct{}
}

func newEventBroker() *eventBroker {
	return &eventBroker{clients: make(map[chan event]struct{})}
}

func (b *eventBroker) subscribe() chan event {
	ch := make(chan event, 8)
	b.mu.Lock()
	b.clients[ch] = struct{}{}
	b.mu.Unlock()
	return ch
}

func (b *eventBroker) unsubscribe(ch chan event) {
	b.mu.Lock()
	if _, ok := b.clients[ch]; ok {
		delete(b.clients, ch)
		close(ch)
	}
	b.mu.Unlock()
}

func (b *eventBroker) publish(ev event) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for ch := range b.clients {
		select {
		case ch <- ev:
		default:
		}
	}
}

type application struct {
	state          *sharedState
	attachmentsDir string
	maxTextBytes   int64
	maxUploadBytes int64
	broker         *eventBroker
}

type fileInfo struct {
	Name     string    `json:"name"`
	Size     int64     `json:"size"`
	Modified time.Time `json:"modified"`
}

func main() {
	listen := flag.String("listen", "127.0.0.1:3210", "address to listen on")
	dataDir := flag.String("data-dir", "./clipshare-data", "directory for persisted text and attachments")
	maxText := flag.String("max-text", defaultMaxText, "maximum shared text size, e.g. 128M or 0 for unlimited")
	maxUpload := flag.String("max-upload", defaultMaxUpload, "maximum size per upload request, e.g. 16G or 0 for unlimited")
	flag.Parse()

	maxTextBytes, err := parseByteSize(*maxText)
	if err != nil {
		log.Fatalf("invalid --max-text: %v", err)
	}
	maxUploadBytes, err := parseByteSize(*maxUpload)
	if err != nil {
		log.Fatalf("invalid --max-upload: %v", err)
	}

	if err := os.MkdirAll(*dataDir, 0o700); err != nil {
		log.Fatalf("create data directory: %v", err)
	}
	attachmentsDir := filepath.Join(*dataDir, "attachments")
	if err := os.MkdirAll(attachmentsDir, 0o700); err != nil {
		log.Fatalf("create attachments directory: %v", err)
	}

	textPath := filepath.Join(*dataDir, "text.txt")
	initialText, err := os.ReadFile(textPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Fatalf("read persisted text: %v", err)
	}

	app := &application{
		state:          newSharedState(textPath, string(initialText)),
		attachmentsDir: attachmentsDir,
		maxTextBytes:   maxTextBytes,
		maxUploadBytes: maxUploadBytes,
		broker:         newEventBroker(),
	}

	server := &http.Server{
		Addr:              *listen,
		Handler:           app.routes(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}

	log.Printf("Clipshare listening on http://%s", *listen)
	log.Printf("Data directory: %s", *dataDir)
	log.Printf("Tailscale example: tailscale serve --bg --https=8443 http://%s", *listen)
	if err := server.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
}

func (app *application) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /", app.handleIndex)
	mux.HandleFunc("GET /api/events", app.handleEvents)
	mux.HandleFunc("PUT /api/text", app.requireMutationHeader(app.handlePutText))
	mux.HandleFunc("GET /api/files", app.handleListFiles)
	mux.HandleFunc("POST /api/files", app.requireMutationHeader(app.handleUploadFiles))
	mux.HandleFunc("DELETE /api/files/{name}", app.requireMutationHeader(app.handleDeleteFile))
	mux.HandleFunc("GET /files/{name}", app.handleDownloadFile)
	return securityHeaders(mux)
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'self' 'unsafe-inline'; script-src 'self' 'unsafe-inline'; img-src 'self' blob:; connect-src 'self'")
		next.ServeHTTP(w, r)
	})
}

func (app *application) requireMutationHeader(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(requestHeaderName) != requestHeaderValue {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		next(w, r)
	}
}

func (app *application) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	data, err := webFiles.ReadFile("web/index.html")
	if err != nil {
		http.Error(w, "embedded UI unavailable", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(data)
}

func (app *application) handlePutText(w http.ResponseWriter, r *http.Request) {
	reader := io.Reader(r.Body)
	if app.maxTextBytes > 0 {
		reader = io.LimitReader(r.Body, app.maxTextBytes+1)
	}
	data, err := io.ReadAll(reader)
	if err != nil {
		http.Error(w, "read text: "+err.Error(), http.StatusBadRequest)
		return
	}
	if app.maxTextBytes > 0 && int64(len(data)) > app.maxTextBytes {
		http.Error(w, "shared text exceeds configured limit", http.StatusRequestEntityTooLarge)
		return
	}

	revision, changed, err := app.state.updateText(string(data))
	if err != nil {
		http.Error(w, "persist text: "+err.Error(), http.StatusInternalServerError)
		return
	}
	if changed {
		app.broker.publish(event{Type: "text", Text: string(data), Revision: revision, ClientID: r.Header.Get("X-Clipshare-Client")})
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"revision": revision, "changed": changed})
}

func (app *application) handleEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	ch := app.broker.subscribe()
	defer app.broker.unsubscribe(ch)

	text, revision := app.state.snapshot()
	writeSSE(w, event{Type: "text", Text: text, Revision: revision})
	writeSSE(w, event{Type: "files"})
	flusher.Flush()
	ticker := time.NewTicker(25 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case ev := <-ch:
			writeSSE(w, ev)
			flusher.Flush()
		case <-ticker.C:
			_, _ = io.WriteString(w, ": ping\n\n")
			flusher.Flush()
		}
	}
}

func writeSSE(w io.Writer, ev event) {
	data, err := json.Marshal(ev)
	if err != nil {
		return
	}
	_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev.Type, data)
}

func (app *application) handleListFiles(w http.ResponseWriter, r *http.Request) {
	files, err := app.listFiles()
	if err != nil {
		http.Error(w, "list attachments: "+err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(files)
}

func (app *application) listFiles() ([]fileInfo, error) {
	entries, err := os.ReadDir(app.attachmentsDir)
	if err != nil {
		return nil, err
	}
	result := make([]fileInfo, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return nil, err
		}
		result = append(result, fileInfo{Name: entry.Name(), Size: info.Size(), Modified: info.ModTime()})
	}
	return result, nil
}

func (app *application) handleUploadFiles(w http.ResponseWriter, r *http.Request) {
	contentType := r.Header.Get("Content-Type")
	if !strings.HasPrefix(contentType, "multipart/form-data") {
		http.Error(w, "expected multipart/form-data", http.StatusBadRequest)
		return
	}

	body := http.MaxBytesReader(w, r.Body, requestLimit(app.maxUploadBytes))
	r.Body = body
	reader, err := r.MultipartReader()
	if err != nil {
		http.Error(w, "invalid multipart request", http.StatusBadRequest)
		return
	}

	created := make([]string, 0)
	committed := false
	defer func() {
		if committed {
			return
		}
		for _, name := range created {
			_ = os.Remove(filepath.Join(app.attachmentsDir, name))
		}
	}()
	var uploadedBytes int64
	for {
		part, err := reader.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			if strings.Contains(err.Error(), "request body too large") {
				http.Error(w, "upload exceeds configured limit", http.StatusRequestEntityTooLarge)
			} else {
				http.Error(w, "read upload: "+err.Error(), http.StatusBadRequest)
			}
			return
		}
		if part.FormName() != "files" || part.FileName() == "" {
			_ = part.Close()
			continue
		}
		name, err := sanitizeFilename(part.FileName())
		if err != nil {
			_ = part.Close()
			http.Error(w, "invalid filename", http.StatusBadRequest)
			return
		}
		path, storedName, err := uniqueFilePath(app.attachmentsDir, name)
		if err != nil {
			_ = part.Close()
			http.Error(w, "prepare upload: "+err.Error(), http.StatusInternalServerError)
			return
		}

		remaining := int64(-1)
		if app.maxUploadBytes > 0 {
			remaining = app.maxUploadBytes - uploadedBytes
			if remaining <= 0 {
				_ = part.Close()
				http.Error(w, "upload exceeds configured limit", http.StatusRequestEntityTooLarge)
				return
			}
		}
		written, err := saveMultipartPart(path, part, remaining)
		if err != nil {
			_ = part.Close()
			if errors.Is(err, errUploadTooLarge) || strings.Contains(err.Error(), "request body too large") {
				http.Error(w, "upload exceeds configured limit", http.StatusRequestEntityTooLarge)
			} else {
				http.Error(w, "save upload: "+err.Error(), http.StatusInternalServerError)
			}
			return
		}
		uploadedBytes += written
		_ = part.Close()
		created = append(created, storedName)
	}

	if len(created) == 0 {
		http.Error(w, "no files provided", http.StatusBadRequest)
		return
	}
	committed = true
	app.broker.publish(event{Type: "files"})
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]any{"files": created})
}

var errUploadTooLarge = errors.New("upload too large")

func saveMultipartPart(path string, part *multipart.Part, maxBytes int64) (int64, error) {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return 0, err
	}
	ok := false
	defer func() {
		_ = file.Close()
		if !ok {
			_ = os.Remove(path)
		}
	}()

	reader := io.Reader(part)
	if maxBytes >= 0 {
		reader = io.LimitReader(part, maxBytes+1)
	}
	written, err := io.Copy(file, reader)
	if err != nil {
		return written, err
	}
	if maxBytes >= 0 && written > maxBytes {
		return written, errUploadTooLarge
	}
	if err := file.Sync(); err != nil {
		return written, err
	}
	ok = true
	return written, nil
}

func requestLimit(maxUploadBytes int64) int64 {
	if maxUploadBytes <= 0 {
		return 1<<63 - 1
	}
	// Multipart framing adds a small amount of overhead beyond file content.
	const multipartOverheadAllowance = 1 << 20
	if maxUploadBytes > (1<<63-1)-multipartOverheadAllowance {
		return 1<<63 - 1
	}
	return maxUploadBytes + multipartOverheadAllowance
}

func (app *application) handleDeleteFile(w http.ResponseWriter, r *http.Request) {
	name, err := sanitizeFilename(r.PathValue("name"))
	if err != nil {
		http.Error(w, "invalid filename", http.StatusBadRequest)
		return
	}
	path := filepath.Join(app.attachmentsDir, name)
	if err := os.Remove(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			http.NotFound(w, r)
			return
		}
		http.Error(w, "delete attachment: "+err.Error(), http.StatusInternalServerError)
		return
	}
	app.broker.publish(event{Type: "files"})
	w.WriteHeader(http.StatusNoContent)
}

func (app *application) handleDownloadFile(w http.ResponseWriter, r *http.Request) {
	name, err := sanitizeFilename(r.PathValue("name"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	path := filepath.Join(app.attachmentsDir, name)
	file, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			http.NotFound(w, r)
		} else {
			http.Error(w, "open attachment", http.StatusInternalServerError)
		}
		return
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Disposition", "attachment; filename*=UTF-8''"+url.PathEscape(name))
	w.Header().Set("Content-Type", "application/octet-stream")
	http.ServeContent(w, r, name, info.ModTime(), file)
}

func sanitizeFilename(name string) (string, error) {
	if name == "" || name == "." || name == ".." || strings.ContainsRune(name, '\x00') {
		return "", errors.New("invalid filename")
	}
	if strings.ContainsAny(name, "/\\") || filepath.Base(name) != name {
		return "", errors.New("path components are not allowed")
	}
	return name, nil
}

func uniqueFilePath(dir, name string) (string, string, error) {
	ext := filepath.Ext(name)
	base := strings.TrimSuffix(name, ext)
	for n := 1; ; n++ {
		candidate := name
		if n > 1 {
			candidate = fmt.Sprintf("%s (%d)%s", base, n, ext)
		}
		path := filepath.Join(dir, candidate)
		_, err := os.Stat(path)
		if errors.Is(err, os.ErrNotExist) {
			return path, candidate, nil
		}
		if err != nil {
			return "", "", err
		}
	}
}

func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	temp, err := os.CreateTemp(dir, ".text-*")
	if err != nil {
		return err
	}
	tempName := temp.Name()
	keep := false
	defer func() {
		_ = temp.Close()
		if !keep {
			_ = os.Remove(tempName)
		}
	}()
	if err := temp.Chmod(mode); err != nil {
		return err
	}
	writer := bufio.NewWriter(temp)
	if _, err := writer.Write(data); err != nil {
		return err
	}
	if err := writer.Flush(); err != nil {
		return err
	}
	if err := temp.Sync(); err != nil {
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	if err := replaceFile(tempName, path); err != nil {
		return err
	}
	keep = true
	return nil
}

func replaceFile(source, destination string) error {
	if err := os.Rename(source, destination); err == nil {
		return nil
	}
	// Windows does not replace an existing file with os.Rename.
	if err := os.Remove(destination); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return os.Rename(source, destination)
}

func parseByteSize(value string) (int64, error) {
	value = strings.TrimSpace(strings.ToUpper(value))
	if value == "0" {
		return 0, nil
	}
	multipliers := map[string]int64{"K": 1 << 10, "M": 1 << 20, "G": 1 << 30, "T": 1 << 40}
	multiplier := int64(1)
	if len(value) > 0 {
		if m, ok := multipliers[value[len(value)-1:]]; ok {
			multiplier = m
			value = strings.TrimSpace(value[:len(value)-1])
		}
	}
	if value == "" {
		return 0, errors.New("missing size")
	}
	number, err := strconv.ParseInt(value, 10, 64)
	if err != nil || number < 0 {
		return 0, errors.New("use a non-negative integer optionally followed by K, M, G, or T")
	}
	if number > (1<<63-1)/multiplier {
		return 0, errors.New("size is too large")
	}
	return number * multiplier, nil
}
