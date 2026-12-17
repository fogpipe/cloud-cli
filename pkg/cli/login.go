package cli

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/charmbracelet/lipgloss"
	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/fogpipe/cloud-cli/pkg/client"
	"github.com/spf13/cobra"
	"golang.org/x/oauth2"
)

// listenLoopback binds the OAuth callback listener and returns it with the
// redirect URI naming the port it actually got. port 0 takes an ephemeral one:
// the loopback redirect is built from the bound address rather than agreed in
// advance, so nothing has to be free before login starts and two logins can run
// side by side. The platform registers the CLI as a native client whose
// loopback redirect matches on path alone, which is what makes that legal;
// --port pins one for an IdP that registers an exact URI.
//
// 127.0.0.1 rather than localhost, on both sides: a listener on the name binds
// whichever family resolves first, and a browser that picks the other one gets
// connection refused with no way to tell why.
func listenLoopback(port int) (net.Listener, string, error) {
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return nil, "", fmt.Errorf("cannot bind 127.0.0.1:%d for the login callback: %w", port, err)
	}
	return ln, "http://" + ln.Addr().String(), nil
}

// identityProvider is where this CLI signs people in: an issuer, the client the
// platform registered for the CLI, and the endpoints discovered from the issuer.
// This binary carries none of it (ADR-132 §5) — the control plane says where
// humans sign in through GET /api/v1/auth/config, the way it already says where
// the cluster is, so a from-source build logs in with nothing configured and a
// control plane someone else runs needs no environment on any machine.
//
// FPCLOUD_OIDC_ISSUER with FPCLOUD_OIDC_CLIENT_ID (and FPCLOUD_OIDC_CLIENT_SECRET
// for a confidential client) point at another issuer instead, for developing
// against one the control plane does not know yet.
type identityProvider struct {
	Issuer       string
	AuthURL      string
	TokenURL     string
	ClientID     string
	ClientSecret string
	// OfflineAccess reports whether the issuer grants a refresh token through
	// the standard offline_access scope. One that does not (Google) is asked
	// its own way, with access_type=offline and a consent prompt.
	OfflineAccess bool
}

// resolveIdP finds the identity provider and discovers its endpoints.
func resolveIdP(ctx context.Context) (*identityProvider, error) {
	idp := &identityProvider{}
	if issuer := os.Getenv("FPCLOUD_OIDC_ISSUER"); issuer != "" {
		idp.Issuer = issuer
		idp.ClientID = os.Getenv("FPCLOUD_OIDC_CLIENT_ID")
		idp.ClientSecret = os.Getenv("FPCLOUD_OIDC_CLIENT_SECRET")
		if idp.ClientID == "" {
			return nil, fmt.Errorf("FPCLOUD_OIDC_ISSUER is set without FPCLOUD_OIDC_CLIENT_ID")
		}
	} else {
		apiURL := resolveAPIURL()
		cfg, err := newClient(apiURL, "").AuthConfig(ctx)
		if err != nil {
			return nil, fmt.Errorf("ask %s where to sign in: %w", apiURL, err)
		}
		idp.Issuer = cfg.Issuer
		idp.ClientID = cfg.CLIClientID
	}
	provider, err := oidc.NewProvider(ctx, idp.Issuer)
	if err != nil {
		return nil, fmt.Errorf("discover identity provider %s: %w", idp.Issuer, err)
	}
	ep := provider.Endpoint()
	idp.AuthURL = ep.AuthURL
	if idp.TokenURL == "" {
		idp.TokenURL = ep.TokenURL
	}
	var meta struct {
		ScopesSupported []string `json:"scopes_supported"`
	}
	if err := provider.Claims(&meta); err == nil {
		idp.OfflineAccess = slices.Contains(meta.ScopesSupported, oidc.ScopeOfflineAccess)
	}
	return idp, nil
}

// oauthConfig builds the OAuth client. redirectURL names the loopback callback
// this login is listening on; a refresh grant sends no redirect_uri and passes "".
func oauthConfig(idp *identityProvider, redirectURL string) *oauth2.Config {
	endpoint := oauth2.Endpoint{AuthURL: idp.AuthURL, TokenURL: idp.TokenURL}
	if idp.ClientSecret == "" {
		// Public client: send client_id in the request body and don't attempt HTTP
		// Basic auth with an empty secret. PKCE (S256) secures the code exchange.
		endpoint.AuthStyle = oauth2.AuthStyleInParams
	}
	scopes := []string{oidc.ScopeOpenID, "email", "profile"}
	if idp.OfflineAccess {
		scopes = append(scopes, oidc.ScopeOfflineAccess)
	}
	return &oauth2.Config{
		ClientID:     idp.ClientID,
		ClientSecret: idp.ClientSecret,
		Endpoint:     endpoint,
		RedirectURL:  redirectURL,
		Scopes:       scopes,
	}
}

// authOptions are the extra authorize parameters a login sends. Every login
// asks for the account picker: a browser that holds a session at the issuer
// would otherwise be signed straight in as whoever that session is, which is
// single sign-on working as designed and the wrong account whenever a person
// holds more than one. An issuer without offline_access is also asked for a
// refresh token its own way — Google issues one only under
// access_type=offline with a consent prompt.
//
// account names the login instead: sent as login_hint, the issuer uses that
// account's session without asking, or asks for that account and no other. The
// account is then in the command that produced the credential, which is what
// makes skipping the picker safe.
//
// fresh asks the issuer for a new sign-in even when it holds a live session,
// for a change the platform takes only from someone who just signed in.
func authOptions(idp *identityProvider, account string, fresh bool) []oauth2.AuthCodeOption {
	var opts []oauth2.AuthCodeOption
	prompt := "select_account"
	if account != "" {
		opts = append(opts, oauth2.SetAuthURLParam("login_hint", account))
		prompt = ""
	}
	if fresh {
		prompt = "login"
	}
	if !idp.OfflineAccess {
		opts = append(opts, oauth2.AccessTypeOffline)
		prompt = strings.TrimSpace("consent " + prompt)
	}
	if prompt != "" {
		opts = append(opts, oauth2.SetAuthURLParam("prompt", prompt))
	}
	return opts
}

// cachedToken records the issuer beside the tokens, so a refresh is attempted
// only against the issuer that minted them: a session from one identity
// provider is not carried into another.
type cachedToken struct {
	Issuer       string    `json:"issuer"`
	AccessToken  string    `json:"access_token"`
	RefreshToken string    `json:"refresh_token"`
	IDToken      string    `json:"id_token"`
	Expiry       time.Time `json:"expiry"`
}

// The token resolves like every other state file: the nearest .fpcloud/ holding
// one, else ~/.fpcloud. So a directory that has never been logged into keeps
// using your global login, and one that has keeps its own identity.
func tokenCachePath() string { return statePath("oidc-token.json") }

// A login writes into the nearest .fpcloud/, whether or not a token is already
// there — that is what `fpcloud init` then `fpcloud login` buys, and it is the
// one place the read and the write deliberately differ.
func saveToken(t *cachedToken) error {
	dir := stateDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(t, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "oidc-token.json"), data, 0o600)
}

func loadToken() (*cachedToken, error) {
	data, err := os.ReadFile(tokenCachePath())
	if err != nil {
		return nil, err
	}
	t := &cachedToken{}
	if err := json.Unmarshal(data, t); err != nil {
		return nil, err
	}
	return t, nil
}

var loginCmd = &cobra.Command{
	Use:   "login",
	Short: "Log in in the browser, or --api-key for a static key",
	Long: "Log in to fpcloud.\n\n" +
		"With no flags this signs you in through the browser; that identity authenticates\n" +
		"the API and the registry, so no separate key is needed. Pass --api-key to store\n" +
		"a static key instead (CI, service accounts).",
	Example: "  fpcloud login\n  fpcloud login --api-key fp-...",
	RunE: func(cmd *cobra.Command, args []string) error {
		// --api-key is the global flag, whose default is the key already stored
		// in config.yaml — so only a key given on THIS command line means "store
		// this one"; the stored default would otherwise make every plain
		// `fpcloud login` re-verify the old key instead of opening the browser.
		if flag := cmd.Flag("api-key"); flag.Changed {
			return storeAPIKey(context.Background(), flag.Value.String())
		}
		port, err := cmd.Flags().GetInt("port")
		if err != nil {
			return err
		}
		account, _ := cmd.Flags().GetString("account")
		ctx := context.Background()
		if err := runLogin(ctx, os.Stdout, port, account, false); err != nil {
			return err
		}
		seedContext(ctx)
		return nil
	},
}

// storeAPIKey verifies a static key against the API and, only then, saves it.
//
// Verify BEFORE writing. Saving first meant a rejected key had already replaced
// a working one by the time it was checked, and the failure was reported as
// "saved (server may be unreachable)" with exit 0 — so the user was told their
// credentials were fine, had lost the ones that were, and was pointed at the
// network instead of the key (#568).
func storeAPIKey(ctx context.Context, apiKey string) error {
	if apiKey == "" {
		return fmt.Errorf("--api-key is empty")
	}
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	apiURL := resolveAPIURL()
	me, err := newClient(apiURL, apiKey).GetMe(ctx)
	if err != nil {
		// A rejected key and an unreachable server are different answers and
		// need different next steps; the old code folded them into one.
		var apiErr *client.APIError
		if errors.As(err, &apiErr) {
			return fmt.Errorf("the API rejected this key (%s) — nothing was changed, your existing credentials are untouched", apiErr.Error())
		}
		return fmt.Errorf("could not reach %s to verify the key (%w) — nothing was changed; retry when the API is reachable", apiURL, err)
	}
	cfg.APIKey = apiKey
	if err := clearStorageCreds(); err != nil {
		return fmt.Errorf("clear the cached object-store credential: %w", err)
	}
	if err := saveConfig(cfg); err != nil {
		return err
	}
	fmt.Println(successBox.Render(
		lipgloss.NewStyle().Bold(true).Foreground(colorSuccess).Render("✓") +
			fmt.Sprintf(" Logged in as %s (%s)", me.DisplayName(), me.Email()),
	))
	return nil
}

var logoutCmd = &cobra.Command{
	Use:   "logout",
	Short: "Remove saved credentials (API key and browser session)",
	RunE: func(cmd *cobra.Command, args []string) error {
		// Both credentials, because there are two. Clearing only the API key left
		// the cached refresh token in place, and getClient falls through to
		// it — so the session kept working with full access after the user was told
		// their credentials were removed (#568). On a shared machine that is the
		// difference between logging out and believing you have.
		//
		// Each credential names the file it came out of, because there can be
		// more than one state directory in play — a login below a .fpcloud/ is
		// that directory's — and the two need not resolve to the same one.
		// "Removed" that does not say from where is not checkable.
		configFile, tokenPath := configPath(), tokenCachePath()
		var cleared []string

		cfg, err := loadConfig()
		if err != nil {
			return err
		}
		if cfg.APIKey != "" {
			cfg.APIKey = ""
			if err := saveConfig(cfg); err != nil {
				return err
			}
			cleared = append(cleared, "API key ("+configFile+")")
		}

		if err := os.Remove(tokenPath); err == nil {
			cleared = append(cleared, "browser session ("+tokenPath+")")
		} else if !os.IsNotExist(err) {
			return fmt.Errorf("remove cached login token: %w", err)
		}

		// The object-store credential is read for the identity and cached
		// beside its login; it goes with the login.
		if credsDir := storageCredsWriteDir(); dirExists(credsDir) {
			if err := clearStorageCreds(); err != nil {
				return fmt.Errorf("remove cached object-store credential: %w", err)
			}
			cleared = append(cleared, "object-store credential ("+credsDir+")")
		}

		if len(cleared) == 0 {
			fmt.Println(mutedStyle.Render("Nothing to remove — no credentials were stored."))
			return nil
		}
		fmt.Println(successBox.Render(
			lipgloss.NewStyle().Bold(true).Foreground(colorSuccess).Render("✓") +
				fmt.Sprintf(" Removed: %s.", strings.Join(cleared, " and ")),
		))
		return nil
	},
}

func runLogin(ctx context.Context, out io.Writer, port int, account string, fresh bool) error {
	ln, redirectURL, err := listenLoopback(port)
	if err != nil {
		return err
	}
	defer ln.Close()

	idp, err := resolveIdP(ctx)
	if err != nil {
		return err
	}
	conf := oauthConfig(idp, redirectURL)
	verifier := oauth2.GenerateVerifier()
	state, err := randomString()
	if err != nil {
		return err
	}

	codeCh := make(chan string, 1)
	errCh := make(chan error, 1)
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if e := q.Get("error"); e != "" {
			fmt.Fprint(w, "Login failed. You can close this tab.")
			errCh <- fmt.Errorf("authorization failed: %s", e)
			return
		}
		if q.Get("state") != state {
			fmt.Fprint(w, "Login failed (state mismatch). You can close this tab.")
			errCh <- fmt.Errorf("state mismatch in callback")
			return
		}
		fmt.Fprint(w, "Login successful — you can close this tab and return to your terminal.")
		codeCh <- q.Get("code")
	})}
	go srv.Serve(ln)
	defer srv.Close()

	authURL := conf.AuthCodeURL(state, append(authOptions(idp, account, fresh), oauth2.S256ChallengeOption(verifier))...)
	fmt.Fprintln(out, "Opening your browser to sign in…")
	fmt.Fprintln(out, mutedStyle.Render("  If it doesn't open, visit:\n  "+authURL))
	_ = openBrowser(authURL)

	var code string
	select {
	case code = <-codeCh:
	case err = <-errCh:
		return err
	case <-time.After(3 * time.Minute):
		return fmt.Errorf("timed out waiting for browser login")
	}

	tok, err := conf.Exchange(ctx, code, oauth2.VerifierOption(verifier))
	if err != nil {
		return fmt.Errorf("token exchange failed: %w", err)
	}
	idToken, _ := tok.Extra("id_token").(string)
	if idToken == "" {
		return fmt.Errorf("no id_token returned by %s", idp.Issuer)
	}
	// A context belongs to the identity that chose it. Signing in as someone
	// else starts from no context at all, rather than inheriting an org and
	// project another person picked — which reads as theirs and fails as
	// theirs on every command (fogpipe/cloud-workspace#103).
	if previous, err := loadToken(); err == nil && emailFromIDToken(previous.IDToken) != emailFromIDToken(idToken) {
		if cfg, err := loadConfig(); err == nil && (cfg.CurrentOrg != "" || cfg.CurrentProject != "") {
			cfg.CurrentOrg, cfg.CurrentProject = "", ""
			if err := saveConfig(cfg); err != nil {
				return fmt.Errorf("clear the previous identity's context: %w", err)
			}
			fmt.Fprintln(out, mutedStyle.Render("  Signed in as a different identity; the previous context was cleared."))
		}
	}
	if err := saveToken(&cachedToken{
		Issuer:       idp.Issuer,
		AccessToken:  tok.AccessToken,
		RefreshToken: tok.RefreshToken,
		IDToken:      idToken,
		Expiry:       tok.Expiry,
	}); err != nil {
		return err
	}
	// The object-store credential is the identity's: whoever signs
	// in next reads their own, never the last person's.
	if err := clearStorageCreds(); err != nil {
		return fmt.Errorf("clear the cached object-store credential: %w", err)
	}
	fmt.Fprintln(out)
	fmt.Fprintln(out, successBox.Render(fmt.Sprintf("✓ Logged in as %s", emailFromIDToken(idToken))))
	return nil
}

// currentIDToken returns a valid OIDC ID token, transparently refreshing it
// from the cached refresh token when it's near expiry. It is the bearer
// credential for the control plane and, through the registry broker, the
// registry (see registry.go).
func currentIDToken() (string, error) {
	return idTokenValidFor(60 * time.Second)
}

// idTokenValidFor is currentIDToken with a stated horizon: the token is
// refreshed unless it stays valid for at least that long. A request needs a
// minute; docker needs the whole push, because it fetches the credential once
// and re-mints registry tokens with it until the last manifest lands
// (fogpipe/cloud-workspace#285).
func idTokenValidFor(horizon time.Duration) (string, error) {
	token, err := refreshedIDToken(horizon)
	var dead *deadSessionError
	if !errors.As(err, &dead) {
		return token, err
	}
	return signInAgain(horizon, dead)
}

type deadSessionError struct {
	reason error
	email  string
}

func (e *deadSessionError) Error() string {
	return e.reason.Error() + " — run `fpcloud login`"
}

func (e *deadSessionError) Unwrap() error { return e.reason }

func refreshedIDToken(horizon time.Duration) (string, error) {
	t, err := loadToken()
	if err != nil {
		return "", fmt.Errorf("not logged in — run `fpcloud login`: %w", err)
	}
	idToken := t.IDToken
	exp := idTokenExpiry(idToken)
	if idToken == "" || tokenNeedsRefresh(exp, time.Now(), horizon) {
		ctx := context.Background()
		idp, err := resolveIdP(ctx)
		if err != nil {
			return "", err
		}
		email, _ := parseJWTClaims(t.IDToken)["email"].(string)
		if t.Issuer != idp.Issuer {
			return "", &deadSessionError{fmt.Errorf("your session is from %s, not from %s", firstNonEmpty(t.Issuer, "an earlier identity provider"), idp.Issuer), email}
		}
		// A refresh grant carries no redirect_uri — there is no callback to come back to.
		src := oauthConfig(idp, "").TokenSource(ctx, &oauth2.Token{
			RefreshToken: t.RefreshToken,
			Expiry:       time.Now().Add(-time.Hour),
		})
		newTok, err := src.Token()
		var refused *oauth2.RetrieveError
		if errors.As(err, &refused) {
			return "", &deadSessionError{fmt.Errorf("token refresh failed: %w", err), email}
		}
		if err != nil {
			return "", fmt.Errorf("token refresh failed: %w", err)
		}
		if nid, _ := newTok.Extra("id_token").(string); nid != "" {
			idToken = nid
		}
		// An issuer that rotates refresh tokens invalidates the old one on use,
		// so a save that fails is the next command failing to refresh.
		if err := saveToken(&cachedToken{
			Issuer:       t.Issuer,
			AccessToken:  newTok.AccessToken,
			RefreshToken: firstNonEmpty(newTok.RefreshToken, t.RefreshToken),
			IDToken:      idToken,
			Expiry:       newTok.Expiry,
		}); err != nil {
			return "", fmt.Errorf("save refreshed session: %w", err)
		}
	}
	return idToken, nil
}

func signInAgain(horizon time.Duration, dead *deadSessionError) (string, error) {
	if browserCommand("").Err != nil {
		return "", dead
	}
	unlock, err := lockLogin()
	if err != nil {
		return "", err
	}
	defer unlock()
	token, err := refreshedIDToken(horizon)
	if !errors.As(err, &dead) {
		return token, err
	}
	fmt.Fprintf(os.Stderr, "%s — signing in again.\n", dead.reason)
	if err := runLogin(context.Background(), os.Stderr, 0, dead.email, false); err != nil {
		return "", fmt.Errorf("sign in again: %w", err)
	}
	return refreshedIDToken(horizon)
}

func lockLogin() (func(), error) {
	dir := stateDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, "login.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := lockFile(f); err != nil {
		f.Close()
		return nil, fmt.Errorf("wait for another login: %w", err)
	}
	return func() { f.Close() }, nil
}

var getTokenCmd = &cobra.Command{
	Use:    "get-token",
	Short:  "Print the login's OIDC ID token as ExecCredential JSON (read by the OpenTofu provider; not for direct use)",
	Hidden: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		idToken, err := currentIDToken()
		if err != nil {
			return err
		}
		out := map[string]any{
			"apiVersion": "client.authentication.k8s.io/v1",
			"kind":       "ExecCredential",
			"status": map[string]any{
				"token":               idToken,
				"expirationTimestamp": idTokenExpiry(idToken).UTC().Format(time.RFC3339),
			},
		}
		return json.NewEncoder(os.Stdout).Encode(out)
	},
}

func openBrowser(url string) error {
	return browserCommand(url).Start()
}

var browserCommand = func(url string) *exec.Cmd {
	switch runtime.GOOS {
	case "darwin":
		return exec.Command("open", url)
	case "windows":
		return exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	default:
		return exec.Command("xdg-open", url)
	}
}

func randomString() (string, error) {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func idTokenExpiry(idToken string) time.Time {
	if exp, ok := parseJWTClaims(idToken)["exp"].(float64); ok {
		return time.Unix(int64(exp), 0)
	}
	return time.Now().Add(55 * time.Minute)
}

func emailFromIDToken(idToken string) string {
	if e, ok := parseJWTClaims(idToken)["email"].(string); ok {
		return e
	}
	return "you"
}

func parseJWTClaims(jwt string) map[string]any {
	parts := strings.Split(jwt, ".")
	if len(parts) < 2 {
		return nil
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil
	}
	m := map[string]any{}
	_ = json.Unmarshal(payload, &m)
	return m
}

func init() {
	loginCmd.Flags().Int("port", 0, "Port for the local OAuth callback (0 picks a free one)")
	loginCmd.Flags().String("account", "", "Sign in as this login name without the account picker")
	rootCmd.AddCommand(loginCmd, logoutCmd, getTokenCmd)
}

// tokenNeedsRefresh reports whether a token expiring at exp fails to cover the
// horizon from now.
func tokenNeedsRefresh(exp, now time.Time, horizon time.Duration) bool {
	return now.After(exp.Add(-horizon))
}

func dirExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}
