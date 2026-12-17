package cli

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os/exec"
	"strings"
	"testing"
	"time"

	"golang.org/x/oauth2"
)

// fakeIssuer serves OIDC discovery for itself and a token endpoint that answers
// every grant with the tokens it is given.
func fakeIssuer(t *testing.T, scopes []string, token map[string]any) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer":                 srv.URL,
			"authorization_endpoint": srv.URL + "/authorize",
			"token_endpoint":         srv.URL + "/token",
			"jwks_uri":               srv.URL + "/keys",
			"scopes_supported":       scopes,
		})
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(token)
	})
	return srv
}

// fakeControlPlane answers /api/v1/auth/config.
func fakeControlPlane(t *testing.T, cfg map[string]any) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/auth/config" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(cfg)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func unsignedJWT(t *testing.T, claims map[string]any) string {
	t.Helper()
	payload, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	enc := base64.RawURLEncoding.EncodeToString
	return enc([]byte(`{"alg":"none"}`)) + "." + enc(payload) + "."
}

// With nothing in the environment the CLI asks the control plane where to sign
// in, and takes the client it registered.
func TestResolveIdP_AsksTheControlPlane(t *testing.T) {
	issuer := fakeIssuer(t, []string{"openid", "email", "profile", "offline_access"}, nil)
	api := fakeControlPlane(t, map[string]any{"issuer": issuer.URL, "cli_client_id": "cli-client"})
	t.Setenv("FPCLOUD_OIDC_ISSUER", "")
	t.Setenv("FPCLOUD_API_URL", api.URL)

	idp, err := resolveIdP(context.Background())
	if err != nil {
		t.Fatalf("resolveIdP: %v", err)
	}
	if idp.Issuer != issuer.URL || idp.ClientID != "cli-client" || idp.ClientSecret != "" {
		t.Errorf("idp = %+v, want the control plane's issuer and client", idp)
	}
	if idp.AuthURL != issuer.URL+"/authorize" || idp.TokenURL != issuer.URL+"/token" {
		t.Errorf("endpoints %q / %q were not discovered from the issuer", idp.AuthURL, idp.TokenURL)
	}
	if !idp.OfflineAccess {
		t.Error("an issuer listing offline_access should be asked for it")
	}
}

// Every login asks for the account picker — a session the browser already
// holds must not decide who the CLI signs in as — unless the command names the
// account, which is then a login_hint and no picker. An issuer without
// offline_access is asked for a refresh token its own way on top.
func TestAuthOptions_PickAnAccountUnlessNamed(t *testing.T) {
	url := func(idp *identityProvider, account string) string {
		return oauthConfig(idp, "http://127.0.0.1:1").AuthCodeURL("s", authOptions(idp, account, false)...)
	}
	modern := &identityProvider{AuthURL: "https://id.example/authorize", ClientID: "c", OfflineAccess: true}
	with := url(modern, "")
	if !strings.Contains(with, "prompt=select_account") || strings.Contains(with, "access_type") {
		t.Errorf("offline_access issuer: %s", with)
	}
	named := url(modern, "alexander")
	if !strings.Contains(named, "login_hint=alexander") || strings.Contains(named, "prompt=") {
		t.Errorf("a named account skips the picker: %s", named)
	}
	legacy := &identityProvider{AuthURL: "https://id.example/authorize", ClientID: "c"}
	without := url(legacy, "")
	if !strings.Contains(without, "select_account") || !strings.Contains(without, "consent") || !strings.Contains(without, "access_type=offline") {
		t.Errorf("issuer without offline_access: %s", without)
	}
	if u := url(legacy, "alexander"); !strings.Contains(u, "prompt=consent") || strings.Contains(u, "select_account") {
		t.Errorf("named account on a legacy issuer keeps consent only: %s", u)
	}
}

// A fresh login asks the issuer to sign the person in again even over a live
// session, for the account it names.
func TestAuthOptions_FreshAsksForASignIn(t *testing.T) {
	idp := &identityProvider{AuthURL: "https://id.example/authorize", ClientID: "c", OfflineAccess: true}
	u := oauthConfig(idp, "http://127.0.0.1:1").AuthCodeURL("s", authOptions(idp, "alexander", true)...)
	if !strings.Contains(u, "prompt=login") || !strings.Contains(u, "login_hint=alexander") {
		t.Errorf("fresh login: %s", u)
	}
}

// The environment overrides the control plane for developing against another
// issuer, and needs both halves: an issuer without a client is a mistake, not a
// login against nothing.
func TestResolveIdP_EnvOverride(t *testing.T) {
	issuer := fakeIssuer(t, []string{"openid", "offline_access"}, nil)
	t.Setenv("FPCLOUD_OIDC_ISSUER", issuer.URL)
	t.Setenv("FPCLOUD_OIDC_CLIENT_ID", "")
	t.Setenv("FPCLOUD_API_URL", "http://127.0.0.1:1")

	if _, err := resolveIdP(context.Background()); err == nil || !strings.Contains(err.Error(), "FPCLOUD_OIDC_CLIENT_ID") {
		t.Fatalf("expected an error naming the missing client id, got %v", err)
	}

	t.Setenv("FPCLOUD_OIDC_CLIENT_ID", "dev-client")
	t.Setenv("FPCLOUD_OIDC_CLIENT_SECRET", "shh")
	idp, err := resolveIdP(context.Background())
	if err != nil {
		t.Fatalf("resolveIdP: %v", err)
	}
	if idp.ClientID != "dev-client" || idp.ClientSecret != "shh" || idp.TokenURL != issuer.URL+"/token" {
		t.Errorf("idp = %+v, want the environment's client against the issuer's own endpoints", idp)
	}
}

// A public client sends client_id in the body and asks for offline_access; a
// confidential one keeps its secret and the auto-detected auth style.
func TestOAuthConfig_PublicAndConfidentialClients(t *testing.T) {
	public := oauthConfig(&identityProvider{ClientID: "public", OfflineAccess: true}, "http://127.0.0.1:1234")
	if public.Endpoint.AuthStyle != oauth2.AuthStyleInParams {
		t.Errorf("expected AuthStyleInParams for a public client, got %v", public.Endpoint.AuthStyle)
	}
	if strings.Join(public.Scopes, " ") != "openid email profile offline_access" {
		t.Errorf("scopes = %v", public.Scopes)
	}
	confidential := oauthConfig(&identityProvider{ClientID: "conf", ClientSecret: "shh"}, "")
	if confidential.ClientSecret != "shh" || confidential.Endpoint.AuthStyle != oauth2.AuthStyleAutoDetect {
		t.Errorf("confidential client lost its secret or auth style: %+v", confidential)
	}
	if strings.Join(confidential.Scopes, " ") != "openid email profile" {
		t.Errorf("scopes = %v, offline_access must not be asked of an issuer that does not list it", confidential.Scopes)
	}
}

// A session minted by one issuer is not refreshed against another: the cache
// names its issuer, and a mismatch is a new login, not a confusing 401.
func TestCurrentIDToken_RefusesAnotherIssuersSession(t *testing.T) {
	issuer := fakeIssuer(t, nil, nil)
	isolateState(t)
	t.Setenv("FPCLOUD_OIDC_ISSUER", issuer.URL)
	t.Setenv("FPCLOUD_OIDC_CLIENT_ID", "cli")
	expired := unsignedJWT(t, map[string]any{"exp": time.Now().Add(-time.Hour).Unix()})
	if err := saveToken(&cachedToken{Issuer: "https://accounts.google.com", IDToken: expired, RefreshToken: "old"}); err != nil {
		t.Fatal(err)
	}

	withoutBrowser(t)

	_, err := currentIDToken()
	if err == nil || !strings.Contains(err.Error(), "fpcloud login") {
		t.Fatalf("expected a refusal pointing at fpcloud login, got %v", err)
	}
}

func withoutBrowser(t *testing.T) {
	t.Helper()
	previous := browserCommand
	browserCommand = func(string) *exec.Cmd { return &exec.Cmd{Err: errors.New("no browser")} }
	t.Cleanup(func() { browserCommand = previous })
}

func revokingIssuer(t *testing.T, fresh string) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer":                 srv.URL,
			"authorization_endpoint": srv.URL + "/authorize",
			"token_endpoint":         srv.URL + "/token",
			"jwks_uri":               srv.URL + "/keys",
			"scopes_supported":       []string{"openid", "offline_access"},
		})
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		w.Header().Set("Content-Type", "application/json")
		if r.Form.Get("grant_type") == "refresh_token" {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "invalid_request", "error_description": "Errors.OIDCSession.RefreshTokenInvalid"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "at", "refresh_token": "new", "id_token": fresh, "token_type": "Bearer", "expires_in": 3600,
		})
	})
	return srv
}

func TestCurrentIDToken_SignsInAgainWhenTheIssuerRefusesTheRefresh(t *testing.T) {
	fresh := unsignedJWT(t, map[string]any{"exp": time.Now().Add(time.Hour).Unix(), "email": "a@example.com"})
	issuer := revokingIssuer(t, fresh)
	isolateState(t)
	t.Setenv("FPCLOUD_OIDC_ISSUER", issuer.URL)
	t.Setenv("FPCLOUD_OIDC_CLIENT_ID", "cli")
	expired := unsignedJWT(t, map[string]any{"exp": time.Now().Add(-time.Hour).Unix(), "email": "a@example.com"})
	if err := saveToken(&cachedToken{Issuer: issuer.URL, IDToken: expired, RefreshToken: "revoked"}); err != nil {
		t.Fatal(err)
	}
	hints := make(chan string, 1)
	previous := browserCommand
	browserCommand = func(authURL string) *exec.Cmd {
		if authURL != "" {
			u, _ := url.Parse(authURL)
			q := u.Query()
			hints <- q.Get("login_hint")
			go func() {
				resp, err := http.Get(q.Get("redirect_uri") + "?code=c&state=" + url.QueryEscape(q.Get("state")))
				if err == nil {
					resp.Body.Close()
				}
			}()
		}
		return exec.Command("true")
	}
	t.Cleanup(func() { browserCommand = previous })

	got, err := currentIDToken()
	if err != nil {
		t.Fatalf("currentIDToken: %v", err)
	}
	if got != fresh {
		t.Errorf("returned %q, want the token from the new login", got)
	}
	if hint := <-hints; hint != "a@example.com" {
		t.Errorf("login_hint = %q, want the revoked session's account", hint)
	}
	saved, err := loadToken()
	if err != nil {
		t.Fatal(err)
	}
	if saved.RefreshToken != "new" {
		t.Errorf("saved refresh token = %q, want the new login's", saved.RefreshToken)
	}
}

func TestCurrentIDToken_ReturnsTheRefusalWithoutABrowser(t *testing.T) {
	issuer := revokingIssuer(t, "")
	isolateState(t)
	t.Setenv("FPCLOUD_OIDC_ISSUER", issuer.URL)
	t.Setenv("FPCLOUD_OIDC_CLIENT_ID", "cli")
	expired := unsignedJWT(t, map[string]any{"exp": time.Now().Add(-time.Hour).Unix()})
	if err := saveToken(&cachedToken{Issuer: issuer.URL, IDToken: expired, RefreshToken: "revoked"}); err != nil {
		t.Fatal(err)
	}
	withoutBrowser(t)

	_, err := currentIDToken()
	if err == nil || !strings.Contains(err.Error(), "RefreshTokenInvalid") || !strings.Contains(err.Error(), "fpcloud login") {
		t.Fatalf("expected the issuer's refusal pointing at fpcloud login, got %v", err)
	}
}

// A rotated refresh token is persisted, because the issuer has already
// invalidated the one it replaced.
func TestCurrentIDToken_PersistsRotatedRefreshToken(t *testing.T) {
	fresh := unsignedJWT(t, map[string]any{"exp": time.Now().Add(time.Hour).Unix(), "email": "a@example.com"})
	issuer := fakeIssuer(t, nil, map[string]any{
		"access_token": "at2", "refresh_token": "rotated", "id_token": fresh, "token_type": "Bearer", "expires_in": 3600,
	})
	isolateState(t)
	t.Setenv("FPCLOUD_OIDC_ISSUER", issuer.URL)
	t.Setenv("FPCLOUD_OIDC_CLIENT_ID", "cli")
	expired := unsignedJWT(t, map[string]any{"exp": time.Now().Add(-time.Hour).Unix()})
	if err := saveToken(&cachedToken{Issuer: issuer.URL, IDToken: expired, RefreshToken: "old"}); err != nil {
		t.Fatal(err)
	}

	got, err := currentIDToken()
	if err != nil {
		t.Fatalf("currentIDToken: %v", err)
	}
	if got != fresh {
		t.Errorf("returned the stale id token")
	}
	saved, err := loadToken()
	if err != nil {
		t.Fatal(err)
	}
	if saved.RefreshToken != "rotated" || saved.Issuer != issuer.URL {
		t.Errorf("saved = %+v, want the rotated refresh token under the same issuer", saved)
	}
}

// The redirect URI names the port actually bound, so an ephemeral port is a
// complete configuration rather than something the OAuth client had to agree to
// in advance.
func TestListenLoopback_RedirectNamesTheBoundPort(t *testing.T) {
	ln, redirect, err := listenLoopback(0)
	if err != nil {
		t.Fatalf("listenLoopback: %v", err)
	}
	defer ln.Close()
	if want := "http://" + ln.Addr().String(); redirect != want {
		t.Errorf("redirect = %q, want %q", redirect, want)
	}
	if strings.HasSuffix(redirect, ":0") {
		t.Errorf("redirect %q still names the placeholder port", redirect)
	}
}

// Two logins at once used to be a bind collision on one fixed port.
func TestListenLoopback_ConcurrentLoginsGetDistinctPorts(t *testing.T) {
	first, firstRedirect, err := listenLoopback(0)
	if err != nil {
		t.Fatalf("first listener: %v", err)
	}
	defer first.Close()
	second, secondRedirect, err := listenLoopback(0)
	if err != nil {
		t.Fatalf("second listener while the first holds a port: %v", err)
	}
	defer second.Close()
	if firstRedirect == secondRedirect {
		t.Errorf("both logins claimed %q", firstRedirect)
	}
}

// A pinned port is a promise the CLI cannot keep silently: it fails rather than
// falling back to one the IdP has not registered.
func TestListenLoopback_PinnedPortInUseFails(t *testing.T) {
	held, _, err := listenLoopback(0)
	if err != nil {
		t.Fatalf("listenLoopback: %v", err)
	}
	defer held.Close()
	port := held.Addr().(*net.TCPAddr).Port

	if _, _, err := listenLoopback(port); err == nil {
		t.Fatal("expected an error binding a port already held")
	} else if !strings.Contains(err.Error(), "login callback") {
		t.Errorf("error %q does not say what failed to bind", err)
	}
}
