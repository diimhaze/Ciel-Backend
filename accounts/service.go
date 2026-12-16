package accounts

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"image/jpeg"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	SessionTTL     = 60 * 24 * time.Hour
	loginTTL       = 10 * time.Minute
	codeTTL        = 2 * time.Minute
	deviceTTL      = 10 * time.Minute
	devicePollSec  = 5
	maxPending     = 10000
	MaxProfileSize = 64 * 1024
	maxAvatarSize  = 64 * 1024
	maxAvatarSide  = 256
	avatarPrefix   = "data:image/jpeg;base64,"
)

// Provider is one OAuth 2.0 sign-in service. The server holds the client
// secret (environment only), so the code exchange never happens on a device.
type Provider struct {
	Name, AuthURL, TokenURL, UserURL, Scope, ClientID, ClientSecret string
	// Extra query parameters on the authorization URL.
	AuthParams url.Values
	parse      func(map[string]any) (subject, name, avatar string)
}

func GoogleProvider(clientID, secret string) *Provider {
	return &Provider{
		Name: "google", ClientID: clientID, ClientSecret: secret,
		AuthURL:    "https://accounts.google.com/o/oauth2/v2/auth",
		TokenURL:   "https://oauth2.googleapis.com/token",
		UserURL:    "https://openidconnect.googleapis.com/v1/userinfo",
		Scope:      "openid profile",
		AuthParams: url.Values{"prompt": {"select_account"}},
		parse: func(m map[string]any) (string, string, string) {
			return str(m["sub"]), str(m["name"]), str(m["picture"])
		},
	}
}

func DiscordProvider(clientID, secret string) *Provider {
	return &Provider{
		Name: "discord", ClientID: clientID, ClientSecret: secret,
		AuthURL:  "https://discord.com/oauth2/authorize",
		TokenURL: "https://discord.com/api/oauth2/token",
		UserURL:  "https://discord.com/api/users/@me",
		Scope:    "identify",
		parse: func(m map[string]any) (string, string, string) {
			id := str(m["id"])
			name := str(m["global_name"])
			if name == "" {
				name = str(m["username"])
			}
			avatar := ""
			if h := str(m["avatar"]); h != "" && id != "" {
				avatar = "https://cdn.discordapp.com/avatars/" + url.PathEscape(id) + "/" + url.PathEscape(h) + ".png"
			}
			return id, name, avatar
		},
	}
}

func str(v any) string { s, _ := v.(string); return s }

type pendingLogin struct {
	provider, redirect, clientState, challenge, userCode string
	expires                                              time.Time
}

type issuedCode struct {
	user      User
	challenge string
	expires   time.Time
}

type deviceLogin struct {
	userCode string
	user     *User
	expires  time.Time
}

// Service runs the sign-in flows and the account routes.
//
// shortcut: pending logins, one-time codes and device codes live in this
// process's memory, which is right for the single instance render.yaml runs;
// move them into the Store before running more than one instance.
type Service struct {
	Store     Store
	Providers map[string]*Provider
	// Origin returns the server's public origin for building callback URLs.
	Origin func(*http.Request) string
	// AllowedWebOrigin says whether a web app at this origin may receive codes.
	AllowedWebOrigin func(string) bool
	HTTP             *http.Client
	Now              func() time.Time

	mu        sync.Mutex
	logins    map[string]pendingLogin
	codes     map[string]issuedCode
	devices   map[string]*deviceLogin
	userCodes map[string]string
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Service) client() *http.Client {
	if s.HTTP != nil {
		return s.HTTP
	}
	return &http.Client{Timeout: 10 * time.Second}
}

// Register adds the account routes to mux. Callers wrap the start and device
// routes in their own rate limiting.
func (s *Service) Register(mux *http.ServeMux, limit func(http.HandlerFunc) http.HandlerFunc) {
	s.logins = map[string]pendingLogin{}
	s.codes = map[string]issuedCode{}
	s.devices = map[string]*deviceLogin{}
	s.userCodes = map[string]string{}
	mux.HandleFunc("GET /api/auth/providers", s.handleProviders)
	mux.HandleFunc("GET /api/auth/{provider}/start", limit(s.handleStart))
	mux.HandleFunc("GET /api/auth/{provider}/callback", s.handleCallback)
	mux.HandleFunc("POST /api/auth/token", limit(s.handleToken))
	mux.HandleFunc("POST /api/auth/device", limit(s.handleDevice))
	mux.HandleFunc("GET /api/auth/device/verify", s.handleDeviceVerify)
	mux.HandleFunc("POST /api/auth/logout", s.authed(s.handleLogout))
	mux.HandleFunc("POST /api/auth/logout-all", s.authed(s.handleLogoutAll))
	mux.HandleFunc("GET /api/me", s.authed(s.handleMe))
	mux.HandleFunc("PUT /api/me/identity", limit(s.authed(s.handlePutIdentity)))
	mux.HandleFunc("DELETE /api/me", s.authed(s.handleDeleteMe))
	mux.HandleFunc("GET /api/me/profile", s.authed(s.handleGetProfile))
	mux.HandleFunc("PUT /api/me/profile", s.authed(s.handlePutProfile))
}

// AllowedRedirect is where a one-time code may be sent: the apps' own scheme,
// a loopback port (desktop, RFC 8252), the extension's identity URL, or a web
// app origin the server allows. PKCE keeps a code sent elsewhere useless.
func (s *Service) AllowedRedirect(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || u.Fragment != "" {
		return false
	}
	switch {
	case u.Scheme == "ciel" && u.Host == "auth":
		return true
	case u.Scheme == "http" && (u.Hostname() == "127.0.0.1" || u.Hostname() == "::1"):
		return true
	case u.Scheme == "https" && strings.HasSuffix(u.Hostname(), ".chromiumapp.org"):
		return true
	case (u.Scheme == "https" || u.Scheme == "http") && s.AllowedWebOrigin != nil:
		return s.AllowedWebOrigin(u.Scheme + "://" + u.Host)
	}
	return false
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, code string) {
	writeJSON(w, status, map[string]string{"error": code})
}

func (s *Service) handleProviders(w http.ResponseWriter, _ *http.Request) {
	names := []string{}
	for _, n := range []string{"google", "discord"} {
		if s.Providers[n] != nil {
			names = append(names, n)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"providers": names})
}

// put stores v under a fresh key, refusing once maxPending live entries exist.
func put[V any](m map[string]V, v V, expired func(V) bool) (string, bool) {
	if len(m) >= maxPending {
		for k, old := range m {
			if expired(old) {
				delete(m, k)
			}
		}
		if len(m) >= maxPending {
			return "", false
		}
	}
	k := randomToken(24)
	m[k] = v
	return k, true
}

func (s *Service) handleStart(w http.ResponseWriter, r *http.Request) {
	p := s.Providers[r.PathValue("provider")]
	if p == nil {
		writeError(w, http.StatusNotFound, "unknown_provider")
		return
	}
	q := r.URL.Query()
	login := pendingLogin{provider: p.Name, expires: s.now().Add(loginTTL)}
	if uc := userCode(q.Get("user_code")); uc != "" {
		login.userCode = uc
	} else {
		login.redirect, login.clientState, login.challenge = q.Get("redirect_uri"), q.Get("state"), q.Get("code_challenge")
		if !s.AllowedRedirect(login.redirect) || len(login.challenge) != 43 || q.Get("code_challenge_method") != "S256" {
			writeError(w, http.StatusBadRequest, "invalid_request")
			return
		}
	}
	now := s.now()
	s.mu.Lock()
	state, ok := put(s.logins, login, func(l pendingLogin) bool { return now.After(l.expires) })
	s.mu.Unlock()
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "busy")
		return
	}
	v := url.Values{
		"client_id": {p.ClientID}, "redirect_uri": {s.callbackURL(r, p)},
		"response_type": {"code"}, "scope": {p.Scope}, "state": {state},
	}
	for k, vals := range p.AuthParams {
		v[k] = vals
	}
	http.Redirect(w, r, p.AuthURL+"?"+v.Encode(), http.StatusFound)
}

func (s *Service) callbackURL(r *http.Request, p *Provider) string {
	return s.Origin(r) + "/api/auth/" + p.Name + "/callback"
}

func (s *Service) handleCallback(w http.ResponseWriter, r *http.Request) {
	p := s.Providers[r.PathValue("provider")]
	q := r.URL.Query()
	s.mu.Lock()
	login, ok := s.logins[q.Get("state")]
	delete(s.logins, q.Get("state"))
	s.mu.Unlock()
	if p == nil || !ok || login.provider != p.Name || s.now().After(login.expires) {
		writePage(w, http.StatusBadRequest, "This sign-in link has expired. Start again from the app.")
		return
	}
	fail := func(reason string) {
		if login.redirect != "" {
			http.Redirect(w, r, withQuery(login.redirect, url.Values{"error": {reason}, "state": {login.clientState}}), http.StatusFound)
			return
		}
		writePage(w, http.StatusBadRequest, "Sign-in didn't finish. Start again from your TV.")
	}
	if q.Get("code") == "" {
		fail("access_denied")
		return
	}
	user, err := s.exchange(r.Context(), p, q.Get("code"), s.callbackURL(r, p))
	if err != nil {
		log.Printf("accounts: %s sign-in failed: %v", p.Name, err)
		fail("server_error")
		return
	}
	now := s.now()
	if login.userCode != "" {
		s.mu.Lock()
		d := s.devices[s.userCodes[login.userCode]]
		live := d != nil && now.Before(d.expires)
		if live {
			d.user = &user
		}
		s.mu.Unlock()
		if !live {
			writePage(w, http.StatusBadRequest, "That code has expired. Show a new one on your TV.")
			return
		}
		writePage(w, http.StatusOK, "Signed in as "+user.Name+". You can go back to your TV.")
		return
	}
	s.mu.Lock()
	code, ok := put(s.codes, issuedCode{user: user, challenge: login.challenge, expires: now.Add(codeTTL)},
		func(c issuedCode) bool { return now.After(c.expires) })
	s.mu.Unlock()
	if !ok {
		fail("temporarily_unavailable")
		return
	}
	http.Redirect(w, r, withQuery(login.redirect, url.Values{"code": {code}, "state": {login.clientState}}), http.StatusFound)
}

func withQuery(raw string, v url.Values) string {
	u, _ := url.Parse(raw)
	q := u.Query()
	for k, vals := range v {
		q[k] = vals
	}
	u.RawQuery = q.Encode()
	return u.String()
}

// exchange trades the provider's code for its access token, then asks the
// provider who that is. The answer comes straight from the provider over TLS,
// so there is no token signature to verify here.
func (s *Service) exchange(ctx context.Context, p *Provider, code, redirect string) (User, error) {
	form := url.Values{
		"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {redirect},
		"client_id": {p.ClientID}, "client_secret": {p.ClientSecret},
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, p.TokenURL, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	var tok struct {
		AccessToken string `json:"access_token"`
	}
	if err := s.doJSON(req, &tok); err != nil {
		return User{}, fmt.Errorf("token: %w", err)
	}
	if tok.AccessToken == "" {
		return User{}, errors.New("token: no access_token")
	}
	req, _ = http.NewRequestWithContext(ctx, http.MethodGet, p.UserURL, nil)
	req.Header.Set("Authorization", "Bearer "+tok.AccessToken)
	var info map[string]any
	if err := s.doJSON(req, &info); err != nil {
		return User{}, fmt.Errorf("userinfo: %w", err)
	}
	subject, name, avatar := p.parse(info)
	if subject == "" {
		return User{}, errors.New("userinfo: no subject")
	}
	if name == "" {
		name = "Ciel listener"
	}
	return s.Store.UpsertUser(ctx, p.Name, subject, name, avatar)
}

func (s *Service) doJSON(req *http.Request, out any) error {
	resp, err := s.client().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("status %d", resp.StatusCode)
	}
	return json.Unmarshal(body, out)
}

type tokenRequest struct {
	Code         string `json:"code"`
	CodeVerifier string `json:"code_verifier"`
	DeviceCode   string `json:"device_code"`
	DeviceName   string `json:"device_name"`
}

type sessionResponse struct {
	Token     string `json:"token"`
	ExpiresAt int64  `json:"expires_at"`
	User      User   `json:"user"`
}

func (s *Service) handleToken(w http.ResponseWriter, r *http.Request) {
	var req tokenRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	now := s.now()
	var user User
	s.mu.Lock()
	switch {
	case req.Code != "":
		c, ok := s.codes[req.Code]
		delete(s.codes, req.Code) // single use, even when the verifier is wrong
		sum := sha256.Sum256([]byte(req.CodeVerifier))
		challenge := base64.RawURLEncoding.EncodeToString(sum[:])
		if !ok || now.After(c.expires) || subtle.ConstantTimeCompare([]byte(challenge), []byte(c.challenge)) != 1 {
			s.mu.Unlock()
			writeError(w, http.StatusBadRequest, "invalid_grant")
			return
		}
		user = c.user
	case req.DeviceCode != "":
		d := s.devices[req.DeviceCode]
		if d == nil || now.After(d.expires) {
			s.mu.Unlock()
			writeError(w, http.StatusBadRequest, "expired_token")
			return
		}
		if d.user == nil {
			s.mu.Unlock()
			writeError(w, http.StatusBadRequest, "authorization_pending")
			return
		}
		user = *d.user
		delete(s.devices, req.DeviceCode)
		delete(s.userCodes, d.userCode)
	default:
		s.mu.Unlock()
		writeError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	s.mu.Unlock()
	device := strings.TrimSpace(req.DeviceName)
	if len(device) > 64 {
		device = device[:64]
	}
	token, expires, err := s.Store.CreateSession(r.Context(), user.ID, device, SessionTTL)
	if err != nil {
		log.Printf("accounts: create session: %v", err)
		writeError(w, http.StatusInternalServerError, "server_error")
		return
	}
	writeJSON(w, http.StatusOK, sessionResponse{Token: token, ExpiresAt: expires.UnixMilli(), User: user})
}

// User codes avoid letters and digits that read alike on a TV across a room.
const userCodeAlphabet = "BCDFGHJKLMNPQRSTVWXZ"

func newUserCode() string {
	b := []byte(randomToken(8))
	out := make([]byte, 8)
	for i := range out {
		out[i] = userCodeAlphabet[int(b[i])%len(userCodeAlphabet)]
	}
	return string(out)
}

func (s *Service) handleDevice(w http.ResponseWriter, r *http.Request) {
	now := s.now()
	d := &deviceLogin{userCode: newUserCode(), expires: now.Add(deviceTTL)}
	s.mu.Lock()
	for s.userCodes[d.userCode] != "" {
		d.userCode = newUserCode()
	}
	dc, ok := put(s.devices, d, func(old *deviceLogin) bool {
		if now.After(old.expires) {
			delete(s.userCodes, old.userCode)
			return true
		}
		return false
	})
	if ok {
		s.userCodes[d.userCode] = dc
	}
	s.mu.Unlock()
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "busy")
		return
	}
	verify := s.Origin(r) + "/api/auth/device/verify"
	writeJSON(w, http.StatusOK, map[string]any{
		"device_code": dc, "user_code": d.userCode,
		"verification_uri": verify, "verification_uri_complete": verify + "?user_code=" + d.userCode,
		"expires_in": int(deviceTTL.Seconds()), "interval": devicePollSec,
	})
}

func (s *Service) handleDeviceVerify(w http.ResponseWriter, r *http.Request) {
	code := userCode(r.URL.Query().Get("user_code"))
	if code == "" {
		writeHTML(w, http.StatusOK, `<form><p><label>Code shown on your TV<br><input name="user_code" autocomplete="off" autocapitalize="characters" autofocus></label></p><p><button>Continue</button></p></form>`)
		return
	}
	s.mu.Lock()
	dc := s.userCodes[code]
	d := s.devices[dc]
	live := d != nil && s.now().Before(d.expires)
	s.mu.Unlock()
	if !live {
		writePage(w, http.StatusNotFound, "That code has expired. Show a new one on your TV.")
		return
	}
	var links strings.Builder
	for _, n := range []string{"google", "discord"} {
		if s.Providers[n] != nil {
			fmt.Fprintf(&links, `<p><a href="/api/auth/%s/start?user_code=%s">Continue with %s</a></p>`,
				n, url.QueryEscape(code), strings.ToUpper(n[:1])+n[1:])
		}
	}
	writeHTML(w, http.StatusOK, "<p>Sign in to Ciel on the TV showing code <b>"+html.EscapeString(code)+"</b>.</p>"+links.String())
}

// userCode accepts a code as typed: any case, with the space or dash the TV shows.
func userCode(s string) string {
	return strings.ToUpper(strings.NewReplacer(" ", "", "-", "").Replace(strings.TrimSpace(s)))
}

func writePage(w http.ResponseWriter, status int, message string) {
	writeHTML(w, status, "<p>"+html.EscapeString(message)+"</p>")
}

func writeHTML(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'")
	w.WriteHeader(status)
	fmt.Fprintf(w, `<!doctype html><meta name="viewport" content="width=device-width"><title>Ciel</title><body style="font:17px system-ui;max-width:28em;margin:3em auto;padding:0 1em">%s</body>`, body)
}

func bearer(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if len(h) > 7 && strings.EqualFold(h[:7], "Bearer ") {
		return strings.TrimSpace(h[7:])
	}
	return ""
}

// authed is the server-side gate: every account route runs only with a live
// session, whatever the client's UI showed.
func (s *Service) authed(h func(http.ResponseWriter, *http.Request, Session)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sess, err := s.Store.Session(r.Context(), bearer(r))
		if err != nil {
			if !errors.Is(err, ErrNoSession) {
				log.Printf("accounts: session lookup: %v", err)
				writeError(w, http.StatusInternalServerError, "server_error")
				return
			}
			w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
			writeError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		h(w, r, sess)
	}
}

func (s *Service) handleMe(w http.ResponseWriter, _ *http.Request, sess Session) {
	writeJSON(w, http.StatusOK, map[string]any{"user": sess.User, "expires_at": sess.ExpiresAt.UnixMilli(), "device": sess.Device})
}

func (s *Service) handlePutIdentity(w http.ResponseWriter, r *http.Request, sess Session) {
	limit := int64(base64.StdEncoding.EncodedLen(maxAvatarSize) + len(avatarPrefix) + 256)
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err != nil {
		writeError(w, http.StatusRequestEntityTooLarge, "too_large")
		return
	}
	var update IdentityUpdate
	parseErr := json.Unmarshal(data, &update)
	if update.Name != nil {
		trimmed := strings.TrimSpace(*update.Name)
		update.Name = &trimmed
	}
	if parseErr != nil || (update.Avatar == nil && update.AppLockEnabled == nil && update.Name == nil) ||
		(update.Avatar != nil && !validAvatar(*update.Avatar)) ||
		(update.Name != nil && utf8.RuneCountInString(*update.Name) > maxNameRunes) {
		writeError(w, http.StatusBadRequest, "invalid_identity")
		return
	}
	user, err := s.Store.UpdateIdentity(r.Context(), sess.User.ID, update)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "server_error")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"user": user})
}

// The app caps names at 40; the party server keeps 80.
const maxNameRunes = 80

func validAvatar(avatar string) bool {
	if avatar == "" {
		return true
	}
	encoded, ok := strings.CutPrefix(avatar, avatarPrefix)
	if !ok {
		return false
	}
	data, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || len(data) > maxAvatarSize {
		return false
	}
	info, err := jpeg.DecodeConfig(bytes.NewReader(data))
	if err != nil || info.Width < 1 || info.Width > maxAvatarSide || info.Height < 1 || info.Height > maxAvatarSide {
		return false
	}
	_, err = jpeg.Decode(bytes.NewReader(data))
	return err == nil
}

func (s *Service) handleLogout(w http.ResponseWriter, r *http.Request, _ Session) {
	if err := s.Store.RevokeSession(r.Context(), bearer(r)); err != nil {
		writeError(w, http.StatusInternalServerError, "server_error")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Service) handleLogoutAll(w http.ResponseWriter, r *http.Request, sess Session) {
	if err := s.Store.RevokeAllSessions(r.Context(), sess.User.ID); err != nil {
		writeError(w, http.StatusInternalServerError, "server_error")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Service) handleDeleteMe(w http.ResponseWriter, r *http.Request, sess Session) {
	if err := s.Store.DeleteUser(r.Context(), sess.User.ID); err != nil {
		writeError(w, http.StatusInternalServerError, "server_error")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Service) handleGetProfile(w http.ResponseWriter, r *http.Request, sess Session) {
	data, updated, err := s.Store.Profile(r.Context(), sess.User.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "server_error")
		return
	}
	if data == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	w.Header().Set("Last-Modified", updated.UTC().Format(http.TimeFormat))
	w.Header().Set("X-Ciel-Updated-At", fmt.Sprint(updated.UnixMilli()))
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(data)
}

// The profile is the customization JSON the apps sync. The server keeps it
// opaque beyond checking it is one JSON object under the size cap; the apps
// validate (and clamp) what they read back.
func (s *Service) handlePutProfile(w http.ResponseWriter, r *http.Request, sess Session) {
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxProfileSize))
	if err != nil {
		writeError(w, http.StatusRequestEntityTooLarge, "too_large")
		return
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(data, &obj) != nil {
		writeError(w, http.StatusBadRequest, "invalid_profile")
		return
	}
	updated, err := s.Store.PutProfile(r.Context(), sess.User.ID, data)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "server_error")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"updated_at": updated.UnixMilli()})
}
