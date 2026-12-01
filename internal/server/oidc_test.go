package server

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	jose "github.com/go-jose/go-jose/v4"
	"golang.org/x/oauth2"
)

// Exercise signed tokens and JWKS verification without Google credentials.
func TestVerifiedOIDCCallback(t *testing.T) {
	public, private, _ := ed25519.GenerateKey(rand.Reader)
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.EdDSA, Key: private}, (&jose.SignerOptions{}).WithHeader("kid", "fixture"))
	if err != nil {
		t.Fatal(err)
	}
	var issuer, signed string
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			json.NewEncoder(w).Encode(map[string]any{"issuer": issuer, "authorization_endpoint": issuer + "/authorize", "token_endpoint": issuer + "/token", "jwks_uri": issuer + "/keys", "id_token_signing_alg_values_supported": []string{"EdDSA"}})
		case "/keys":
			json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: public, KeyID: "fixture", Algorithm: "EdDSA", Use: "sig"}}})
		case "/token":
			json.NewEncoder(w).Encode(map[string]any{"access_token": "fixture-only", "token_type": "Bearer", "id_token": signed})
		default:
			w.WriteHeader(404)
		}
	}))
	defer provider.Close()
	issuer = provider.URL
	p, err := oidc.NewProvider(context.Background(), issuer)
	if err != nil {
		t.Fatal(err)
	}
	for _, variant := range []string{"valid", "nonce", "audience", "expired", "unverified", "domain"} {
		t.Run(variant, func(t *testing.T) {
			s := testServer(t)
			s.Core.Config.GoogleID = "fixture-client"
			s.auth.provider = p
			s.auth.oauth.ClientID = "fixture-client"
			s.auth.oauth.Endpoint = oauth2.Endpoint{AuthURL: issuer + "/authorize", TokenURL: issuer + "/token", AuthStyle: oauth2.AuthStyleInParams}
			start := request(s, "GET", "/api/auth/sign-in/google", "", "", nil, false)
			location, _ := url.Parse(start.Header().Get("Location"))
			nonce := location.Query().Get("nonce")
			claims := map[string]any{"iss": issuer, "sub": "fixture-user", "aud": "fixture-client", "exp": time.Now().Add(time.Hour).Unix(), "iat": time.Now().Unix(), "nonce": nonce, "email": "student@ubu.ac.th", "email_verified": true, "hd": "ubu.ac.th", "name": "Student"}
			switch variant {
			case "nonce":
				claims["nonce"] = "wrong"
			case "audience":
				claims["aud"] = "other-client"
			case "expired":
				claims["exp"] = time.Now().Add(-time.Hour).Unix()
			case "unverified":
				claims["email_verified"] = false
			case "domain":
				claims["hd"] = "other.edu"
			}
			payload, _ := json.Marshal(claims)
			object, _ := signer.Sign(payload)
			signed, _ = object.CompactSerialize()
			r := httptest.NewRequest("GET", "/api/auth/callback/google?code=fixture&state="+url.QueryEscape(location.Query().Get("state")), nil)
			for _, cookie := range start.Result().Cookies() {
				r.AddCookie(cookie)
			}
			w := httptest.NewRecorder()
			s.Handler().ServeHTTP(w, r)
			if variant != "valid" {
				if w.Code != 403 {
					t.Fatalf("unverified identity accepted: %d", w.Code)
				}
				return
			}
			if w.Code != 302 {
				t.Fatalf("valid callback failed: %d %s", w.Code, w.Body.String())
			}
			found := false
			for _, cookie := range w.Result().Cookies() {
				if cookie.Name == "labgate_session" && cookie.Value != "" {
					found = true
					if !cookie.HttpOnly || cookie.SameSite != http.SameSiteLaxMode {
						t.Fatal("unsafe session cookie")
					}
				}
			}
			if !found {
				t.Fatal("session missing")
			}
		})
	}
}

// Pre-auth CLI traffic through a shared proxy address must not block sign-in.
func TestSignInSurvivesSharedLimiterExhaustion(t *testing.T) {
	s := testServer(t)
	for i := 0; i < 40; i++ {
		r := httptest.NewRequest("POST", "/api/cli/start", nil)
		r.RemoteAddr = "127.0.0.1:40000"
		s.Handler().ServeHTTP(httptest.NewRecorder(), r)
	}
	r := httptest.NewRequest("GET", "/api/auth/sign-in/google", nil)
	r.RemoteAddr = "127.0.0.1:40001"
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	if w.Code != 302 {
		t.Fatalf("sign-in blocked by shared limiter: %d", w.Code)
	}
	location, _ := url.Parse(w.Header().Get("Location"))
	var binding []string
	for _, cookie := range w.Result().Cookies() {
		if cookie.Name == "labgate_oauth" {
			if !cookie.HttpOnly || cookie.SameSite != http.SameSiteLaxMode || cookie.MaxAge != 300 {
				t.Fatal("unsafe OAuth binding cookie")
			}
			binding = strings.Split(cookie.Value, ".")
		}
	}
	q := location.Query()
	if len(binding) != 5 || binding[0] != q.Get("state") || binding[1] != q.Get("nonce") || oauth2.S256ChallengeFromVerifier(binding[2]) != q.Get("code_challenge") {
		t.Fatal("OAuth cookie does not bind state, nonce, and PKCE verifier")
	}
	valid := strings.Join(binding, ".")
	forged := strings.Join(append(append([]string{}, binding[:4]...), "AAAA"), ".")
	expired := s.auth.bind(binding[0], binding[1], binding[2], s.Core.Now().Add(-time.Second))
	for _, value := range []string{binding[0], strings.Join(binding[:3], "."), "other" + valid[len(binding[0]):], forged, expired} {
		r = httptest.NewRequest("GET", "/api/auth/callback/google?code=x&state="+url.QueryEscape(binding[0]), nil)
		r.AddCookie(&http.Cookie{Name: "labgate_oauth", Value: value})
		w = httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		if w.Code != 400 {
			t.Fatalf("forged, expired, or malformed OAuth binding %q accepted: %d", value, w.Code)
		}
	}
}

func TestCLIPairingPersistsOnlyApprovals(t *testing.T) {
	s := testServer(t)
	start := func() (string, string, string) {
		secret := strings.Repeat("s", 32)
		r := httptest.NewRequest("POST", "/api/cli/start", strings.NewReader(`{"secret":"`+secret+`"}`))
		r.RemoteAddr = "127.0.0.1:40000"
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		if w.Code != 200 {
			t.Fatalf("pairing start refused: %d", w.Code)
		}
		var v struct{ ID, Code string }
		json.Unmarshal(w.Body.Bytes(), &v)
		return v.ID, v.Code, secret
	}
	id, code, secret := start()
	otherID, otherCode, otherSecret := start()
	if w := request(s, "POST", "/api/cli/poll", "", "", map[string]string{"id": id, "secret": secret}, false); w.Code != 202 {
		t.Fatal("terminal should wait for administrator approval", w.Code, w.Body.String())
	}
	var stored int
	if err := s.Core.Store.DB.QueryRow("SELECT COUNT(*) FROM go_pairings").Scan(&stored); err != nil || stored != 0 {
		t.Fatalf("anonymous starts saved %d records, query error %v", stored, err)
	}
	admin := session(t, s, "admin@ubu.ac.th", "web")
	for _, pair := range []struct{ id, code, secret string }{{otherID, otherCode, otherSecret}, {id, code, secret}} {
		approve := func() *httptest.ResponseRecorder {
			return request(s, "POST", "/api/cli/approve", admin, "web", map[string]string{"code": pair.code}, true)
		}
		if w := approve(); w.Code != 200 {
			t.Fatal("approval failed", w.Code, w.Body.String())
		}
		w := request(s, "POST", "/api/cli/poll", "", "", map[string]string{"id": pair.id, "secret": pair.secret}, false)
		if w.Code != 200 || !strings.Contains(w.Body.String(), "token") {
			t.Fatal("approved terminal did not receive a session", w.Code, w.Body.String())
		}
		if w := approve(); w.Code != 400 {
			t.Fatal("consumed approval should remain closed", w.Code, w.Body.String())
		}
	}
	if err := s.Core.Store.DB.QueryRow("SELECT COUNT(*) FROM go_pairings WHERE approved_at IS NOT NULL AND email IS NULL").Scan(&stored); err != nil || stored != 2 {
		t.Fatalf("expected two consumed records, got %d, query error %v", stored, err)
	}
}

func TestBrowserSignOutClearsAndRevokesTheSession(t *testing.T) {
	s := testServer(t)
	raw := session(t, s, "admin@ubu.ac.th", "web")
	w := request(s, "POST", "/api/auth/sign-out", raw, "web", nil, true)
	cookies := w.Result().Cookies()
	if w.Code != 200 || len(cookies) != 1 || cookies[0].Name != "labgate_session" || cookies[0].MaxAge >= 0 {
		t.Fatalf("expected a cleared browser session, got %d with %v", w.Code, cookies)
	}
	if w = request(s, "GET", "/api/session", raw, "web", nil, false); w.Code != 401 {
		t.Fatal("browser session continued after sign-out", w.Code)
	}
	w = request(s, "POST", "/api/auth/sign-out", "", "web", nil, false)
	if w.Code != 403 || len(w.Result().Cookies()) != 0 {
		t.Fatal("sign-out outside a browser context changed cookies", w.Code)
	}
}

func TestCLIPairingExpiresWhileWaitingForApproval(t *testing.T) {
	s := testServer(t)
	now := time.Unix(1800000005, 0).UTC()
	s.Core.Now = func() time.Time { return now }
	secret := strings.Repeat("s", 32)
	w := request(s, "POST", "/api/cli/start", "", "", map[string]string{"secret": secret}, false)
	var pair struct {
		ID, Code  string
		ExpiresIn int
	}
	if err := json.Unmarshal(w.Body.Bytes(), &pair); err != nil || w.Code != 200 || pair.ExpiresIn < 300 || pair.ExpiresIn > 360 {
		t.Fatalf("expected terminal pairing with its deadline, got %d and %v", w.Code, err)
	}
	admin := session(t, s, "admin@ubu.ac.th", "web")
	now = now.Add(time.Duration(pair.ExpiresIn) * time.Second)
	if w = request(s, "POST", "/api/cli/approve", admin, "web", map[string]string{"code": pair.Code}, true); w.Code != 400 {
		t.Fatal("expired pairing should ask the administrator to start again", w.Code)
	}
	if w = request(s, "POST", "/api/cli/poll", "", "", map[string]string{"id": pair.ID, "secret": secret}, false); w.Code != 400 {
		t.Fatal("expired pairing should stop waiting in the terminal", w.Code)
	}
}
