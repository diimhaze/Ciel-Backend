package canvas

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

type memoryStore struct {
	mu   sync.Mutex
	data map[string][]byte
	meta map[string]map[string]string
}

func newMemoryStore() *memoryStore {
	return &memoryStore{data: map[string][]byte{}, meta: map[string]map[string]string{}}
}
func (s *memoryStore) Put(_ context.Context, key string, data []byte, meta map[string]string, create bool, etag string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, exists := s.data[key]
	if create && exists || !create && (!exists || etag != `"test"`) {
		return errConflict
	}
	s.data[key], s.meta[key] = bytes.Clone(data), meta
	return nil
}
func (s *memoryStore) Head(_ context.Context, key string) (object, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	data, ok := s.data[key]
	if !ok {
		return object{}, errMissing
	}
	return object{ETag: `"test"`, Size: int64(len(data)), Metadata: s.meta[key]}, nil
}
func (s *memoryStore) Get(_ context.Context, key, byteRange, noneMatch string) (object, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	data, ok := s.data[key]
	if !ok {
		return object{}, errMissing
	}
	if noneMatch == `"test"` {
		return object{}, errNotModified
	}
	if byteRange != "" {
		return object{}, errRange
	}
	return object{ETag: `"test"`, Size: int64(len(data)), Body: io.NopCloser(bytes.NewReader(data))}, nil
}
func (s *memoryStore) List(_ context.Context, prefix, cursor string, limit int32) (page, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := page{}
	for k := range s.data {
		if strings.HasPrefix(k, prefix) {
			p.Keys = append(p.Keys, k)
		}
	}
	return p, nil
}

func box(kind string, body []byte) []byte {
	b := make([]byte, 8, 8+len(body))
	binary.BigEndian.PutUint32(b[:4], uint32(8+len(body)))
	copy(b[4:], kind)
	return append(b, body...)
}
func videoFixture() []byte {
	ftyp := box("ftyp", []byte("isom\x00\x00\x00\x00mp42"))
	hdlr := box("hdlr", []byte("        vide"))
	moov := box("moov", box("trak", box("mdia", hdlr)))
	return bytes.Join([][]byte{ftyp, moov, box("mdat", []byte{1, 2, 3})}, nil)
}

func TestTargets(t *testing.T) {
	tests := []struct {
		link string
		want Target
	}{
		{"https://ciel.party/watch?v=abcdefghijk", Target{"song", "abcdefghijk"}},
		{"https://youtu.be/abcdefghijk", Target{"song", "abcdefghijk"}},
		{"https://music.youtube.com/browse/MPREabc", Target{"album", "MPREabc"}},
		{"https://ciel.party/browse/VLPL123", Target{"playlist", "PL123"}},
		{"https://youtube.com/channel/UCabc", Target{"artist", "UCabc"}},
		{"https://ciel.party/open/song/abc", Target{"song", "abc"}},
		{"https://evil.example/watch?v=abcdefghijk", Target{}},
		{"https://ciel.party/open/song/..%2Fsecret", Target{}},
		{"https://ciel.party:443/watch?v=abcdefghijk", Target{}},
	}
	for _, tt := range tests {
		got, ok := TargetFromLink(tt.link)
		if got != tt.want || ok != (tt.want.Kind != "") {
			t.Errorf("%s: got %+v, %v", tt.link, got, ok)
		}
	}
}

func TestVideoValidation(t *testing.T) {
	good := videoFixture()
	if !isVideoMP4(good) {
		t.Fatal("valid fixture rejected")
	}
	for _, bad := range [][]byte{nil, []byte("not mp4"), good[:len(good)-1],
		bytes.ReplaceAll(good, []byte("vide"), []byte("soun")),
		bytes.ReplaceAll(good, []byte("mdat"), []byte("free")),
		{0, 0, 0, 1, 'f', 't', 'y', 'p'}} {
		if isVideoMP4(bad) {
			t.Errorf("invalid MP4 accepted: %x", bad)
		}
	}
}

func testHandler() http.Handler {
	h := &Handler{store: newMemoryStore(), origin: "https://listen.ciel.party",
		codeHash: sha256.Sum256([]byte("secret")), hasCode: true, uploads: make(chan struct{}, 8)}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /canvas", h.Upload)
	mux.HandleFunc("GET /canvas.json", h.Manifest)
	mux.HandleFunc("GET /canvas/{kind}/{file}", h.Video)
	return CORS(mux)
}

func uploadRequest(t *testing.T, video []byte, fields map[string]string, origin string) *http.Request {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	for key, val := range fields {
		if err := mw.WriteField(key, val); err != nil {
			t.Fatal(err)
		}
	}
	part, err := mw.CreateFormFile("video", "ignored.mp4")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(video); err != nil {
		t.Fatal(err)
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("POST", "/canvas", &body)
	r.Header.Set("Content-Type", mw.FormDataContentType())
	r.Header.Set("Origin", origin)
	return r
}

func TestUploadLifecycle(t *testing.T) {
	handler := testHandler()
	fields := map[string]string{"link": "https://ciel.party/watch?v=abcdefghijk", "title": "Track", "artist": "Artist", "rights": "yes"}
	run := func(origin string, data []byte, want int) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, uploadRequest(t, data, fields, origin))
		if w.Code != want {
			t.Fatalf("got %d, want %d: %s", w.Code, want, w.Body.String())
		}
		return w
	}
	run("https://evil.example", videoFixture(), 403)
	fields["rights"] = "no"
	run(uploadOrigin, videoFixture(), 422)
	fields["rights"] = "yes"
	run(uploadOrigin, []byte("invalid"), 422)
	w := run(uploadOrigin, videoFixture(), 200)
	if w.Header().Get("Access-Control-Allow-Origin") != uploadOrigin || !strings.Contains(w.Body.String(), `"replaced":false`) {
		t.Fatal(w.Body.String())
	}
	run(uploadOrigin, videoFixture(), 403)
	fields["passcode"] = "wrong"
	run(uploadOrigin, videoFixture(), 403)
	fields["passcode"] = "secret"
	w = run(uploadOrigin, videoFixture(), 200)
	if !strings.Contains(w.Body.String(), `"replaced":true`) {
		t.Fatal(w.Body.String())
	}

	w = httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest("GET", "/canvas.json", nil))
	var manifest struct {
		Items []Item `json:"items"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &manifest); err != nil {
		t.Fatal(err)
	}
	if len(manifest.Items) != 1 || manifest.Items[0].Song != "Track" || manifest.Items[0].Artist != "Artist" {
		t.Fatalf("bad manifest: %s", w.Body.String())
	}
	for _, method := range []string{"GET", "HEAD"} {
		w = httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest(method, "/canvas/song/abcdefghijk.mp4", nil))
		if w.Code != 200 || w.Header().Get("Content-Type") != "video/mp4" {
			t.Fatalf("%s: %d", method, w.Code)
		}
		if method == "GET" && !bytes.Equal(w.Body.Bytes(), videoFixture()) {
			t.Fatal("video mismatch")
		}
	}
}

func TestLimitsAndPreflight(t *testing.T) {
	handler := testHandler()
	r := httptest.NewRequest("OPTIONS", "/canvas", nil)
	r.Header.Set("Origin", uploadOrigin)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	if w.Code != 204 {
		t.Fatal(w.Code)
	}
	r = uploadRequest(t, make([]byte, maxVideo+1), map[string]string{"rights": "yes"}, uploadOrigin)
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	if w.Code != 413 {
		t.Fatalf("oversized: %d %s", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest("GET", "/canvas.json?limit=101", nil))
	if w.Code != 400 {
		t.Fatal(w.Code)
	}
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest("GET", "/canvas/song/missing.mp4", nil))
	if w.Code != 404 {
		t.Fatal(w.Code)
	}
}
