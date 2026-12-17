package canvas

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	maxVideo     = 10 * 1024 * 1024
	uploadOrigin = "https://canvas.ciel.party"
)

type Handler struct {
	store    store
	origin   string
	codeHash [32]byte
	hasCode  bool
	uploads  chan struct{}
}

func NewFromEnv() *Handler {
	origin := strings.TrimRight(strings.TrimSpace(os.Getenv("CANVAS_PUBLIC_ORIGIN")), "/")
	if origin == "" {
		origin = "https://listen.ciel.party"
	}
	u, err := url.Parse(origin)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		log.Print("Invalid CANVAS_PUBLIC_ORIGIN; using https://listen.ciel.party")
		origin = "https://listen.ciel.party"
	}
	code := os.Getenv("CANVAS_MAINTAINER_CODE")
	return &Handler{store: newR2Store(), origin: origin, codeHash: sha256.Sum256([]byte(code)),
		hasCode: code != "", uploads: make(chan struct{}, 8)}
}

// CORS handles Canvas separately from the Listen Together allowed-origin list.
func CORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/canvas" && r.URL.Path != "/canvas.json" && !strings.HasPrefix(r.URL.Path, "/canvas/") {
			next.ServeHTTP(w, r)
			return
		}
		origin := r.Header.Get("Origin")
		if r.URL.Path == "/canvas" {
			w.Header().Add("Vary", "Origin")
			if origin != "" && origin != uploadOrigin {
				fail(w, http.StatusForbidden, "Origin is not allowed.")
				return
			}
			if origin != "" {
				w.Header().Set("Access-Control-Allow-Origin", origin)
				w.Header().Set("Access-Control-Allow-Methods", "POST, OPTIONS")
				w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
			}
		} else {
			w.Header().Set("Access-Control-Allow-Origin", "*")
			w.Header().Set("Access-Control-Expose-Headers", "ETag, Content-Range, Accept-Ranges")
			w.Header().Set("Access-Control-Allow-Methods", "GET, HEAD, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Range, If-None-Match")
		}
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func respond(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func fail(w http.ResponseWriter, status int, message string) {
	respond(w, status, map[string]string{"error": message})
}

func (h *Handler) ready(w http.ResponseWriter) bool {
	if h.store == nil {
		fail(w, http.StatusServiceUnavailable, "Canvas storage is not configured.")
		return false
	}
	return true
}

func validText(s string) bool {
	return utf8.ValidString(s) && utf8.RuneCountInString(s) <= 300 && len(s) <= 600 &&
		!strings.ContainsAny(s, "\x00\r\n")
}

func metadata(title, artist string) map[string]string {
	return map[string]string{
		"canvas-title":  base64.RawURLEncoding.EncodeToString([]byte(title)),
		"canvas-artist": base64.RawURLEncoding.EncodeToString([]byte(artist)),
	}
}

func decodeText(s string) string {
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil || !validText(string(b)) {
		return ""
	}
	return string(b)
}

func (h *Handler) Upload(w http.ResponseWriter, r *http.Request) {
	if !h.ready(w) {
		return
	}
	select {
	case h.uploads <- struct{}{}:
		defer func() { <-h.uploads }()
	default:
		fail(w, http.StatusTooManyRequests, "Too many simultaneous uploads.")
		return
	}
	// Allow slower uploads while retaining a bounded deadline.
	controller := http.NewResponseController(w)
	_ = controller.SetReadDeadline(time.Now().Add(90 * time.Second))
	_ = controller.SetWriteDeadline(time.Now().Add(120 * time.Second))
	r.Body = http.MaxBytesReader(w, r.Body, maxVideo+64*1024)
	reader, err := r.MultipartReader()
	if err != nil {
		fail(w, http.StatusBadRequest, "Expected a multipart upload.")
		return
	}
	fields := make(map[string]string)
	var video []byte
	for count := 0; ; count++ {
		part, err := reader.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil || count >= 6 {
			fail(w, http.StatusBadRequest, "Invalid upload.")
			return
		}
		name := part.FormName()
		if name == "video" {
			if video != nil || part.FileName() == "" {
				fail(w, http.StatusBadRequest, "Invalid video field.")
				return
			}
			video, err = io.ReadAll(io.LimitReader(part, maxVideo+1))
			if err != nil {
				fail(w, http.StatusBadRequest, "Could not read video.")
				return
			}
			if len(video) > maxVideo {
				fail(w, http.StatusRequestEntityTooLarge, "Video exceeds 10 MB.")
				return
			}
		} else {
			switch name {
			case "link", "title", "artist", "rights", "passcode":
			default:
				fail(w, http.StatusBadRequest, "Unknown upload field.")
				return
			}
			if _, exists := fields[name]; exists || part.FileName() != "" {
				fail(w, http.StatusBadRequest, "Duplicate or invalid field.")
				return
			}
			value, err := io.ReadAll(io.LimitReader(part, 4097))
			if err != nil || len(value) > 4096 {
				fail(w, http.StatusBadRequest, "Invalid field.")
				return
			}
			fields[name] = string(value)
		}
		_ = part.Close()
	}
	target, ok := TargetFromLink(fields["link"])
	if !ok {
		fail(w, http.StatusUnprocessableEntity, "Invalid music link.")
		return
	}
	if fields["rights"] != "yes" {
		fail(w, http.StatusUnprocessableEntity, "You must confirm the right to share this video.")
		return
	}
	title, artist := strings.TrimSpace(fields["title"]), strings.TrimSpace(fields["artist"])
	if !validText(title) || !validText(artist) {
		fail(w, http.StatusUnprocessableEntity, "Title or artist is too long or invalid.")
		return
	}
	if !isVideoMP4(video) {
		fail(w, http.StatusUnprocessableEntity, "Upload a valid MP4 containing a video track.")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()
	meta := metadata(title, artist)
	err = h.store.Put(ctx, target.key(), video, meta, true, "")
	replaced := false
	if errors.Is(err, errConflict) {
		codeHash := sha256.Sum256([]byte(fields["passcode"]))
		if !h.hasCode || subtle.ConstantTimeCompare(codeHash[:], h.codeHash[:]) != 1 {
			fail(w, http.StatusForbidden, "A valid maintainer code is required to replace a canvas.")
			return
		}
		current, headErr := h.store.Head(ctx, target.key())
		if headErr != nil || current.ETag == "" {
			fail(w, http.StatusConflict, "Canvas changed. Try again.")
			return
		}
		err = h.store.Put(ctx, target.key(), video, meta, false, current.ETag)
		replaced = true
	}
	if errors.Is(err, errConflict) {
		fail(w, http.StatusConflict, "Canvas changed. Try again.")
		return
	}
	if err != nil {
		log.Printf("canvas upload storage error: %v", err)
		fail(w, http.StatusBadGateway, "Could not store the canvas.")
		return
	}
	respond(w, http.StatusOK, map[string]any{"replaced": replaced, "kind": target.Kind, "id": target.ID,
		"url": h.origin + "/canvas/" + target.Kind + "/" + target.ID + ".mp4"})
}

func parseKey(key string) (Target, bool) {
	parts := strings.Split(key, "/")
	if len(parts) != 3 || parts[0] != "canvas" || !validKind(parts[1]) || !strings.HasSuffix(parts[2], ".mp4") {
		return Target{}, false
	}
	id := strings.TrimSuffix(parts[2], ".mp4")
	if !safeID.MatchString(id) {
		return Target{}, false
	}
	return Target{Kind: parts[1], ID: id}, true
}

func (h *Handler) Video(w http.ResponseWriter, r *http.Request) {
	target, ok := parseKey("canvas/" + r.PathValue("kind") + "/" + r.PathValue("file"))
	if !ok {
		http.NotFound(w, r)
		return
	}
	if !h.ready(w) {
		return
	}
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(2 * time.Minute))
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	var obj object
	var err error
	if r.Method == http.MethodHead {
		obj, err = h.store.Head(ctx, target.key())
	} else {
		obj, err = h.store.Get(ctx, target.key(), r.Header.Get("Range"), r.Header.Get("If-None-Match"))
		if obj.Body != nil {
			defer obj.Body.Close()
		}
	}
	switch {
	case errors.Is(err, errMissing):
		http.NotFound(w, r)
		return
	case errors.Is(err, errNotModified):
		w.WriteHeader(http.StatusNotModified)
		return
	case errors.Is(err, errRange):
		w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
		return
	case err != nil:
		log.Printf("canvas read storage error: %v", err)
		fail(w, http.StatusBadGateway, "Could not read the canvas.")
		return
	}
	w.Header().Set("Content-Type", "video/mp4")
	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("Cache-Control", "public, max-age=60")
	w.Header().Set("Content-Length", strconv.FormatInt(obj.Size, 10))
	if obj.ETag != "" {
		w.Header().Set("ETag", obj.ETag)
	}
	if !obj.Modified.IsZero() {
		w.Header().Set("Last-Modified", obj.Modified.UTC().Format(http.TimeFormat))
	}
	if obj.ContentRange != "" {
		w.Header().Set("Content-Range", obj.ContentRange)
		w.WriteHeader(http.StatusPartialContent)
	}
	if obj.Body != nil {
		_, _ = io.Copy(w, obj.Body)
	}
}

type Item struct {
	Target
	Title  string `json:"title"`
	Song   string `json:"song"`
	Artist string `json:"artist"`
	Album  string `json:"album"`
	URL    string `json:"url"`
}

func (h *Handler) item(target Target, meta map[string]string) Item {
	title, artist := decodeText(meta["canvas-title"]), decodeText(meta["canvas-artist"])
	item := Item{Target: target, Title: title, Artist: artist,
		URL: h.origin + "/canvas/" + target.Kind + "/" + target.ID + ".mp4"}
	switch target.Kind {
	case "album":
		item.Album = title
	case "artist":
		if item.Artist == "" {
			item.Artist = title
		}
	default:
		item.Song = title
	}
	return item
}

// Manifest returns one page of public canvases. Continue using next_cursor.
func (h *Handler) Manifest(w http.ResponseWriter, r *http.Request) {
	if !h.ready(w) {
		return
	}
	cursor := r.URL.Query().Get("cursor")
	if len(cursor) > 4096 {
		fail(w, http.StatusBadRequest, "Invalid cursor.")
		return
	}
	limit := 100
	if raw := r.URL.Query().Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 100 {
			fail(w, http.StatusBadRequest, "Limit must be between 1 and 100.")
			return
		}
		limit = n
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	p, err := h.store.List(ctx, "canvas/", cursor, int32(limit))
	if err != nil {
		fail(w, http.StatusBadGateway, "Could not list canvases.")
		return
	}
	items := make([]Item, len(p.Keys))
	valid := make([]bool, len(p.Keys))
	jobs := make(chan int)
	var wg sync.WaitGroup
	var once sync.Once
	var readErr error
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobs {
				target, ok := parseKey(p.Keys[i])
				if !ok {
					continue
				}
				obj, err := h.store.Head(ctx, p.Keys[i])
				if errors.Is(err, errMissing) {
					continue
				}
				if err != nil {
					once.Do(func() { readErr = err })
					continue
				}
				items[i], valid[i] = h.item(target, obj.Metadata), true
			}
		}()
	}
	for i := range p.Keys {
		jobs <- i
	}
	close(jobs)
	wg.Wait()
	if readErr != nil {
		fail(w, http.StatusBadGateway, "Could not read canvas metadata.")
		return
	}
	result := make([]Item, 0, len(items))
	for i, item := range items {
		if valid[i] {
			result = append(result, item)
		}
	}
	respond(w, http.StatusOK, struct {
		Items []Item `json:"items"`
		Next  string `json:"next_cursor,omitempty"`
	}{result, p.Next})
}
