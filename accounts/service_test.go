package accounts

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeProvider answers the token and userinfo calls the way Google and Discord do.
func fakeProvider(t *testing.T, subject string) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /token", func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		if r.Form.Get("code") != "provider-code" || r.Form.Get("client_secret") != "secret" {
			http.Error(w, "bad", http.StatusBadRequest)
			return
		}
		json.NewEncoder(w).Encode(map[string]string{"access_token": "at"})
	})
	mux.HandleFunc("GET /me", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer at" {
			http.Error(w, "no", http.StatusUnauthorized)
			return
		}
		json.NewEncoder(w).Encode(map[string]string{"sub": subject, "name": "Ada", "picture": "https://x/p.png"})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

type harness struct {
	t     *testing.T
	srv   *httptest.Server
	svc   *Service
	store Store
	now   time.Time
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	store, err := OpenSQLite(filepath.Join(t.TempDir(), "accounts.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.(*sqliteStore).db.Close() })
	h := &harness{t: t, store: store, now: time.Unix(1_800_000_000, 0)}
	prov := fakeProvider(t, "google-sub-1")
	google := GoogleProvider("client", "secret")
	google.TokenURL, google.UserURL = prov.URL+"/token", prov.URL+"/me"
	h.svc = &Service{
		Store:            store,
		Providers:        map[string]*Provider{"google": google},
		AllowedWebOrigin: func(o string) bool { return o == "https://app.ciel.test" },
		Now:              func() time.Time { return h.now },
	}
	store.(*sqliteStore).now = func() time.Time { return h.now }
	mux := http.NewServeMux()
	h.svc.Register(mux, func(f http.HandlerFunc) http.HandlerFunc { return f })
	h.srv = httptest.NewServer(mux)
	h.svc.Origin = func(*http.Request) string { return h.srv.URL }
	t.Cleanup(h.srv.Close)
	return h
}

var noRedirect = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func (h *harness) get(path, token string) *http.Response {
	return h.do(http.MethodGet, path, token, "")
}

func (h *harness) do(method, path, token, body string) *http.Response {
	h.t.Helper()
	req, _ := http.NewRequest(method, h.srv.URL+path, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := noRedirect.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func challengeOf(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

const verifier = "a-verifier-that-is-long-enough-for-pkce-0123456789"

// signIn runs the browser half of the flow and returns the one-time code.
func (h *harness) signIn(redirect string) string {
	h.t.Helper()
	q := url.Values{"redirect_uri": {redirect}, "state": {"client-state"}, "code_challenge": {challengeOf(verifier)}, "code_challenge_method": {"S256"}}
	resp := h.get("/api/auth/google/start?"+q.Encode(), "")
	if resp.StatusCode != http.StatusFound {
		h.t.Fatalf("start: %d", resp.StatusCode)
	}
	auth, _ := url.Parse(resp.Header.Get("Location"))
	if auth.Query().Get("redirect_uri") != h.srv.URL+"/api/auth/google/callback" {
		h.t.Fatalf("provider redirect_uri = %q", auth.Query().Get("redirect_uri"))
	}
	resp = h.get("/api/auth/google/callback?code=provider-code&state="+url.QueryEscape(auth.Query().Get("state")), "")
	back, _ := url.Parse(resp.Header.Get("Location"))
	if resp.StatusCode != http.StatusFound || back.Query().Get("state") != "client-state" || back.Query().Get("code") == "" {
		h.h(resp, "callback")
	}
	return back.Query().Get("code")
}

func (h *harness) h(resp *http.Response, what string) {
	h.t.Fatalf("%s: %d %s", what, resp.StatusCode, resp.Header.Get("Location"))
}

func (h *harness) token(body string) (int, sessionResponse, string) {
	h.t.Helper()
	resp := h.do(http.MethodPost, "/api/auth/token", "", body)
	var out sessionResponse
	var raw map[string]any
	dec := json.NewDecoder(resp.Body)
	dec.Decode(&raw)
	b, _ := json.Marshal(raw)
	json.Unmarshal(b, &out)
	errCode, _ := raw["error"].(string)
	return resp.StatusCode, out, errCode
}

func TestSignInWithPKCEIssuesASessionTheServerHonours(t *testing.T) {
	h := newHarness(t)
	code := h.signIn("ciel://auth/callback")
	status, sess, _ := h.token(`{"code":"` + code + `","code_verifier":"` + verifier + `","device_name":"Pixel"}`)
	if status != http.StatusOK || sess.Token == "" || sess.User.Name != "Ada" {
		t.Fatalf("token: %d %+v", status, sess)
	}
	if resp := h.get("/api/me", sess.Token); resp.StatusCode != http.StatusOK {
		t.Fatalf("me: %d", resp.StatusCode)
	}
	// The same person signing in again is the same account.
	code = h.signIn("http://127.0.0.1:53682/cb")
	_, again, _ := h.token(`{"code":"` + code + `","code_verifier":"` + verifier + `"}`)
	if again.User.ID != sess.User.ID {
		t.Fatalf("second sign-in made a new user: %s vs %s", again.User.ID, sess.User.ID)
	}
}

func TestCodeNeedsItsVerifierAndIsSingleUse(t *testing.T) {
	h := newHarness(t)
	code := h.signIn("ciel://auth/callback")
	if status, _, e := h.token(`{"code":"` + code + `","code_verifier":"wrong"}`); status != http.StatusBadRequest || e != "invalid_grant" {
		t.Fatalf("wrong verifier: %d %s", status, e)
	}
	// A failed attempt burns the code, so it can't then be guessed at.
	if status, _, _ := h.token(`{"code":"` + code + `","code_verifier":"` + verifier + `"}`); status != http.StatusBadRequest {
		t.Fatalf("reused code: %d", status)
	}
}

func TestCodeExpires(t *testing.T) {
	h := newHarness(t)
	code := h.signIn("ciel://auth/callback")
	h.now = h.now.Add(codeTTL + time.Second)
	if status, _, _ := h.token(`{"code":"` + code + `","code_verifier":"` + verifier + `"}`); status != http.StatusBadRequest {
		t.Fatalf("expired code: %d", status)
	}
}

func TestStartRefusesRedirectsOutsideTheAllowList(t *testing.T) {
	h := newHarness(t)
	for _, redirect := range []string{"https://evil.example/cb", "javascript:alert(1)", "ciel://other", "https://app.ciel.test.evil.example/cb", ""} {
		q := url.Values{"redirect_uri": {redirect}, "code_challenge": {challengeOf(verifier)}, "code_challenge_method": {"S256"}}
		if resp := h.get("/api/auth/google/start?"+q.Encode(), ""); resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%q: %d", redirect, resp.StatusCode)
		}
	}
	for _, redirect := range []string{"ciel://auth/callback", "http://127.0.0.1:4000/cb", "https://abc.chromiumapp.org/", "https://app.ciel.test/auth/callback"} {
		if !h.svc.AllowedRedirect(redirect) {
			t.Errorf("%q refused", redirect)
		}
	}
	// PKCE is required, and only S256.
	q := url.Values{"redirect_uri": {"ciel://auth/callback"}, "code_challenge": {challengeOf(verifier)}, "code_challenge_method": {"plain"}}
	if resp := h.get("/api/auth/google/start?"+q.Encode(), ""); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("plain PKCE accepted: %d", resp.StatusCode)
	}
}

func TestEveryAccountRouteRefusesWithoutALiveSession(t *testing.T) {
	h := newHarness(t)
	code := h.signIn("ciel://auth/callback")
	_, sess, _ := h.token(`{"code":"` + code + `","code_verifier":"` + verifier + `"}`)
	routes := [][2]string{
		{http.MethodGet, "/api/me"}, {http.MethodDelete, "/api/me"},
		{http.MethodGet, "/api/me/profile"}, {http.MethodPut, "/api/me/profile"},
		{http.MethodPost, "/api/auth/logout"}, {http.MethodPost, "/api/auth/logout-all"},
	}
	check := func(label, token string) {
		for _, r := range routes {
			resp := h.do(r[0], r[1], token, `{}`)
			if resp.StatusCode != http.StatusUnauthorized || !strings.Contains(resp.Header.Get("WWW-Authenticate"), "invalid_token") {
				t.Errorf("%s %s %s: %d", label, r[0], r[1], resp.StatusCode)
			}
		}
	}
	check("guest", "")
	check("forged", "not-a-token")

	// Expiry.
	h.now = h.now.Add(SessionTTL)
	check("expired", sess.Token)
}

func TestLogoutRevokesOneSessionAndLogoutAllRevokesEvery(t *testing.T) {
	h := newHarness(t)
	session := func() string {
		_, s, _ := h.token(`{"code":"` + h.signIn("ciel://auth/callback") + `","code_verifier":"` + verifier + `"}`)
		return s.Token
	}
	phone, tv, web := session(), session(), session()
	if resp := h.do(http.MethodPost, "/api/auth/logout", phone, ""); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("logout: %d", resp.StatusCode)
	}
	if h.get("/api/me", phone).StatusCode != http.StatusUnauthorized || h.get("/api/me", tv).StatusCode != http.StatusOK {
		t.Fatal("logout should end only its own session")
	}
	h.do(http.MethodPost, "/api/auth/logout-all", tv, "")
	if h.get("/api/me", tv).StatusCode != http.StatusUnauthorized || h.get("/api/me", web).StatusCode != http.StatusUnauthorized {
		t.Fatal("logout-all should end every session")
	}
}

func TestDeviceFlowForTV(t *testing.T) {
	h := newHarness(t)
	resp := h.do(http.MethodPost, "/api/auth/device", "", "")
	var dev struct {
		DeviceCode string `json:"device_code"`
		UserCode   string `json:"user_code"`
		Complete   string `json:"verification_uri_complete"`
	}
	json.NewDecoder(resp.Body).Decode(&dev)
	if len(dev.UserCode) != 8 || dev.DeviceCode == "" {
		t.Fatalf("device: %+v", dev)
	}
	if status, _, e := h.token(`{"device_code":"` + dev.DeviceCode + `"}`); status != http.StatusBadRequest || e != "authorization_pending" {
		t.Fatalf("before approval: %d %s", status, e)
	}
	if page := h.get("/api/auth/device/verify?user_code="+strings.ToLower(dev.UserCode), ""); page.StatusCode != http.StatusOK {
		t.Fatalf("verify page: %d", page.StatusCode)
	}
	if page := h.get("/api/auth/device/verify", ""); page.StatusCode != http.StatusOK {
		t.Fatalf("bare verify address should show the code form: %d", page.StatusCode)
	}
	typed := strings.ToLower(dev.UserCode[:4]) + " " + dev.UserCode[4:]
	if page := h.get("/api/auth/device/verify?user_code="+url.QueryEscape(typed), ""); page.StatusCode != http.StatusOK {
		t.Fatalf("code typed as shown on the TV: %d", page.StatusCode)
	}
	start := h.get("/api/auth/google/start?user_code="+dev.UserCode, "")
	auth, _ := url.Parse(start.Header.Get("Location"))
	if r := h.get("/api/auth/google/callback?code=provider-code&state="+url.QueryEscape(auth.Query().Get("state")), ""); r.StatusCode != http.StatusOK {
		t.Fatalf("callback: %d", r.StatusCode)
	}
	status, sess, _ := h.token(`{"device_code":"` + dev.DeviceCode + `","device_name":"Living room TV"}`)
	if status != http.StatusOK || h.get("/api/me", sess.Token).StatusCode != http.StatusOK {
		t.Fatalf("after approval: %d", status)
	}
	if status, _, _ := h.token(`{"device_code":"` + dev.DeviceCode + `"}`); status != http.StatusBadRequest {
		t.Fatal("a device code should give out one session")
	}
}

func TestProfileRoundTripLimitsAndAccountDeletion(t *testing.T) {
	h := newHarness(t)
	_, sess, _ := h.token(`{"code":"` + h.signIn("ciel://auth/callback") + `","code_verifier":"` + verifier + `"}`)
	if r := h.get("/api/me/profile", sess.Token); r.StatusCode != http.StatusNoContent {
		t.Fatalf("empty profile: %d", r.StatusCode)
	}
	if r := h.do(http.MethodPut, "/api/me/profile", sess.Token, `[1,2]`); r.StatusCode != http.StatusBadRequest {
		t.Fatalf("non-object: %d", r.StatusCode)
	}
	big := `{"x":"` + strings.Repeat("a", MaxProfileSize) + `"}`
	if r := h.do(http.MethodPut, "/api/me/profile", sess.Token, big); r.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("too large: %d", r.StatusCode)
	}
	if r := h.do(http.MethodPut, "/api/me/profile", sess.Token, `{"schema":1,"glass":{"blurDp":8}}`); r.StatusCode != http.StatusOK {
		t.Fatalf("put: %d", r.StatusCode)
	}
	r := h.get("/api/me/profile", sess.Token)
	var got map[string]any
	json.NewDecoder(r.Body).Decode(&got)
	if got["schema"] != float64(1) {
		t.Fatalf("round trip: %v", got)
	}
	if r := h.do(http.MethodDelete, "/api/me", sess.Token, ""); r.StatusCode != http.StatusNoContent {
		t.Fatalf("delete: %d", r.StatusCode)
	}
	if h.get("/api/me", sess.Token).StatusCode != http.StatusUnauthorized {
		t.Fatal("deleting the account should end its sessions")
	}
}

func TestIdentitySyncKeepsCustomPhotoAcrossGoogleSignIns(t *testing.T) {
	h := newHarness(t)
	signIn := func() sessionResponse {
		t.Helper()
		status, sess, _ := h.token(`{"code":"` + h.signIn("ciel://auth/callback") + `","code_verifier":"` + verifier + `"}`)
		if status != http.StatusOK {
			t.Fatalf("sign-in: %d", status)
		}
		return sess
	}
	first := signIn()
	if first.User.Avatar != "https://x/p.png" {
		t.Fatal("the provider photo should be the default")
	}

	put := func(token, body string, status int) User {
		t.Helper()
		resp := h.do(http.MethodPut, "/api/me/identity", token, body)
		if resp.StatusCode != status {
			t.Fatalf("identity update: got %d, want %d", resp.StatusCode, status)
		}
		var out struct{ User User }
		if status == http.StatusOK {
			if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
				t.Fatal(err)
			}
		}
		return out.User
	}
	put("", `{"app_lock_enabled":true}`, http.StatusUnauthorized)
	put(first.Token, `{"avatar":"https://example.com/avatar.jpg"}`, http.StatusBadRequest)
	put(first.Token, `{"avatar":"data:image/jpeg;base64,dGVzdA=="}`, http.StatusBadRequest)

	var picture bytes.Buffer
	if err := jpeg.Encode(&picture, image.NewRGBA(image.Rect(0, 0, 32, 32)), nil); err != nil {
		t.Fatal(err)
	}
	avatar := avatarPrefix + base64.StdEncoding.EncodeToString(picture.Bytes())
	put(first.Token, `{"avatar":"`+avatar+`"}`, http.StatusOK)
	enabled := put(first.Token, `{"app_lock_enabled":true}`, http.StatusOK)
	if !enabled.CustomAvatar || enabled.Avatar != avatar || enabled.AppLockEnabled == nil || !*enabled.AppLockEnabled {
		t.Fatal("setting App Lock should leave the photo intact")
	}
	second := signIn()
	if second.User.ID != first.User.ID || second.User.Avatar != avatar ||
		second.User.AppLockEnabled == nil || !*second.User.AppLockEnabled {
		t.Fatal("another device should receive the same photo and lock policy")
	}
	reset := put(second.Token, `{"avatar":""}`, http.StatusOK)
	if reset.CustomAvatar || reset.Avatar != first.User.Avatar || reset.AppLockEnabled == nil || !*reset.AppLockEnabled {
		t.Fatal("reset should restore the Google photo while keeping App Lock")
	}
	named := put(second.Token, `{"name":"  Haze  "}`, http.StatusOK)
	if named.Name != "Haze" || named.AppLockEnabled == nil || !*named.AppLockEnabled {
		t.Fatal("a chosen name should be trimmed and leave the rest intact")
	}
	if again := signIn(); again.User.Name != "Haze" {
		t.Fatal("signing in again should keep the chosen name over the provider's")
	}
	put(second.Token, `{"name":"`+strings.Repeat("x", 81)+`"}`, http.StatusBadRequest)
	if back := put(second.Token, `{"name":""}`, http.StatusOK); back.Name != first.User.Name {
		t.Fatal("an empty name should go back to the provider's")
	}
}

func TestCallbackRejectsUnknownState(t *testing.T) {
	h := newHarness(t)
	if r := h.get("/api/auth/google/callback?code=provider-code&state=forged", ""); r.StatusCode != http.StatusBadRequest {
		t.Fatalf("forged state: %d", r.StatusCode)
	}
	if r := h.get("/api/auth/github/start", ""); r.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown provider: %d", r.StatusCode)
	}
}
