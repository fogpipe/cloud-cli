package client

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"time"

	"github.com/gorilla/websocket"
)

// ClientVersionHeader carries the caller's client-library version on every
// request. A deployment states the oldest client it serves and refuses anything
// below it with 426, so a stale binary is diagnosed by name instead of failing
// somewhere downstream as a request the API cannot parse.
const ClientVersionHeader = "X-Fpcloud-Client-Version"

// Client is the Fogpipe API client.
type Client struct {
	BaseURL string
	APIKey  string
	// TokenSource supplies the bearer credential when APIKey is empty: a
	// process in an app's pod exchanges its projected identity token through
	// one (ADR-285). With neither, requests go out unauthenticated.
	TokenSource TokenSource
	HTTPClient  *http.Client
	// Version is what this caller reports as its client-library version. It
	// defaults to the version of this module recorded in the caller's build
	// info, which is right for anything importing pkg/client as a dependency.
	// The CLI ships as this module's own main package, where build info carries
	// no tag, and sets its ldflags-injected version instead.
	Version string
	// Product names the surface making the request, as the first token of its
	// User-Agent: `fpcloud/v0.312.0` for the CLI,
	// `terraform-provider-fpcloud/v0.312.0` for the provider. A product with no
	// version of its own is stated at Version; the default, `fpcloud-go`, is
	// anything else built on this module.
	Product string
}

// Bounds on getting to a first byte. Each one names a phase that can be waited
// on without knowing anything about the response, so each can fail with a real
// error the caller can read.
//
// There is deliberately no bound on the whole exchange. `http.Client.Timeout`
// is a total deadline that covers reading the body, so it cannot tell a
// response that is long from a server that is stuck: it cut `app logs --follow`
// at 30 seconds, where ADR-086 promises thirty minutes, and it would do the
// same to any future streamed or slow answer. That is the client-side shape of
// what ADR-099 removed from the server, and it is removed here for the same
// reason — a bound that cannot answer is not a bound.
//
// What remains: ResponseHeaderTimeout bounds the case the total deadline was
// really guarding, a server that never answers at all, and the caller's context
// ends anything longer. A response that has begun is bounded at the edge, which
// answers 504.
const (
	dialTimeout           = 10 * time.Second
	tlsHandshakeTimeout   = 10 * time.Second
	responseHeaderTimeout = 30 * time.Second
)

// New creates a new API client.
func New(baseURL, apiKey string) *Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DialContext = (&net.Dialer{Timeout: dialTimeout}).DialContext
	transport.TLSHandshakeTimeout = tlsHandshakeTimeout
	transport.ResponseHeaderTimeout = responseHeaderTimeout
	return &Client{
		BaseURL: baseURL,
		APIKey:  apiKey,
		HTTPClient: &http.Client{
			Transport: transport,
		},
		Version: moduleVersion(),
		Product: "fpcloud-go",
	}
}

// identify states who is asking on a request's headers: the client-library
// version a deployment judges (ClientVersionHeader), and the User-Agent the API
// counts its callers by, the product with the platform it runs on and whether
// it runs under CI.
func (c *Client) identify(header http.Header) {
	if c.Version != "" {
		header.Set(ClientVersionHeader, c.Version)
	}
	header.Set("User-Agent", c.userAgent())
}

func (c *Client) userAgent() string {
	product := c.Product
	if !strings.Contains(product, "/") && c.Version != "" {
		product += "/" + c.Version
	}
	mode := "interactive"
	if os.Getenv("CI") != "" {
		mode = "ci"
	}
	return product + " (" + runtime.GOOS + "/" + runtime.GOARCH + "; " + mode + ")"
}

// modulePath is this module — the import path the version is read back out of.
const modulePath = "github.com/fogpipe/cloud-cli"

// moduleVersion reports the version of this module the caller was built
// against, or "" when the build carries no version (a `go run`, a workspace
// build, or this module's own binaries). An empty version sends no header,
// which a deployment treats as an unidentified caller rather than as an old
// one: claiming a version we cannot substantiate is worse than claiming none.
func moduleVersion() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return ""
	}
	for _, dep := range info.Deps {
		if dep.Path == modulePath {
			if dep.Replace != nil {
				return ""
			}
			return dep.Version
		}
	}
	return ""
}

func (c *Client) newRequest(ctx context.Context, method, path string, body any) (*http.Request, error) {
	var bodyReader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("marshaling request body: %w", err)
		}
		bodyReader = bytes.NewReader(data)
	}

	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, bodyReader)
	if err != nil {
		return nil, err
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	switch {
	case c.APIKey != "":
		req.Header.Set("Authorization", "Bearer "+c.APIKey)
	case c.TokenSource != nil:
		token, err := c.TokenSource.Token(ctx)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+token)
	}
	c.identify(req.Header)

	return req, nil
}

// maxRetries bounds how many times a request is repeated, whichever of the two
// reasons repeats it. The platform refuses a rate-limited request BEFORE it
// reaches the handler, so no work happened and nothing was half-created — the
// request is repeatable whatever its method, which is what makes retrying a POST
// sound here rather than a hack. What it is not is unbounded: a caller that
// keeps retrying into a budget it has genuinely exhausted is the load it is
// being refused for.
const maxRetries = 4

// transportRetryAfter is how long a request whose connection failed waits
// before it is sent again, before jitter. A dropped connection says nothing
// about when the path is back, so this is short and the attempt count bounds
// it.
const transportRetryAfter = time.Second

// maxRetryAfter caps how long a single refusal may park the caller, however
// long the server asks for. The caller's own context still ends anything
// longer, and is the real bound (ADR-107).
const maxRetryAfter = 60 * time.Second

func (c *Client) do(req *http.Request, out any) error {
	for attempt := 0; ; attempt++ {
		retryIn, err := c.attempt(req, out)
		if retryIn <= 0 || attempt >= maxRetries {
			return err
		}
		replay, replayErr := replayRequest(req)
		if replayErr != nil {
			return err
		}
		if waitErr := wait(req.Context(), retryIn); waitErr != nil {
			return waitErr
		}
		req = replay
	}
}

// attempt performs one exchange. A non-zero duration means the request may be
// sent again after it: the platform refused it as rate limited and said when to
// come back, or its connection failed and its method is safe to repeat. The
// error is returned alongside it, so a caller that stops retrying still reports
// what happened.
func (c *Client) attempt(req *http.Request, out any) (time.Duration, error) {
	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		err = fmt.Errorf("executing request: %w", err)
		// A reset or an EOF from the edge may land after the server acted, so
		// only a method whose repeat changes nothing more is sent again; a POST
		// is not. A context that ended is the
		// caller stopping, never the path failing.
		if req.Context().Err() != nil || !idempotent(req.Method) {
			return 0, err
		}
		return jittered(transportRetryAfter), err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusTooManyRequests {
		return retryAfter(resp.Header.Get("Retry-After")), responseError(resp)
	}
	if resp.StatusCode >= 400 {
		return 0, responseError(resp)
	}

	if out != nil {
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			return 0, fmt.Errorf("decoding response: %w", err)
		}
	}

	return 0, nil
}

// retryAfter reads how long the platform asked us to wait, and spreads the
// answer. Every client of one organization shares one budget, so they are
// refused together and told the same second to return — retrying at exactly
// that moment recreates the burst that was refused. The jitter is added, never
// subtracted: coming back early is another refusal.
func retryAfter(header string) time.Duration {
	seconds, err := strconv.Atoi(strings.TrimSpace(header))
	if err != nil || seconds < 0 {
		// No usable header. Wait a second rather than not retrying at all: a
		// refusal we cannot read is still a refusal, and the attempt count is
		// what bounds us.
		seconds = 1
	}
	base := time.Duration(seconds) * time.Second
	if base > maxRetryAfter {
		base = maxRetryAfter
	}
	if base <= 0 {
		base = time.Second
	}
	return jittered(base)
}

// jittered adds up to half of base to it, never subtracting: clients that
// failed together come back spread out, and none sooner than asked.
func jittered(base time.Duration) time.Duration {
	return base + time.Duration(rand.Int63n(int64(base/2)+1))
}

// idempotent reports whether sending a request twice leaves the platform as
// sending it once would.
func idempotent(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodPut, http.MethodDelete:
		return true
	}
	return false
}

// wait sleeps, unless the caller's context ends first — a retry must never
// outlive the deadline the caller set (ADR-107).
func wait(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// replayRequest rebuilds a request for a second attempt. A body built by
// newRequest is a *bytes.Reader, so net/http records a GetBody that hands back a
// fresh copy of it; a request whose body cannot be rebuilt is not replayed.
func replayRequest(req *http.Request) (*http.Request, error) {
	replay := req.Clone(req.Context())
	if req.GetBody == nil {
		return replay, nil
	}
	body, err := req.GetBody()
	if err != nil {
		return nil, err
	}
	replay.Body = body
	return replay, nil
}

// responseError turns an error response into an APIError, falling back to the
// bare status when the body is not the API's error shape.
func responseError(resp *http.Response) error {
	apiErr := &APIError{StatusCode: resp.StatusCode}
	if err := json.NewDecoder(resp.Body).Decode(apiErr); err != nil {
		return &APIError{StatusCode: resp.StatusCode, Message: fmt.Sprintf("HTTP %d", resp.StatusCode)}
	}
	return apiErr
}

// AuthConfig reports where humans sign in (ADR-132): the identity provider, its
// endpoints, the client ids the platform registered for the CLI and the
// console, and whether the CLI's token exchange goes through the platform.
// Unauthenticated; asked before a credential exists.
func (c *Client) AuthConfig(ctx context.Context) (*AuthConfigResponse, error) {
	httpReq, err := c.newRequest(ctx, http.MethodGet, "/api/v1/auth/config", nil)
	if err != nil {
		return nil, err
	}
	var resp AuthConfigResponse
	if err := c.do(httpReq, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// AuthSecurity reports how the signed-in person signs in: their methods at
// the identity provider, and where to add more.
func (c *Client) AuthSecurity(ctx context.Context) (*AuthSecurityResponse, error) {
	httpReq, err := c.newRequest(ctx, http.MethodGet, "/api/v1/auth/security", nil)
	if err != nil {
		return nil, err
	}
	var resp AuthSecurityResponse
	if err := c.do(httpReq, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// RemoveSignInMethod removes one of the signed-in person's sign-in methods. id
// names the passkey or security key and is empty for any other kind. The API
// refuses it with REAUTHENTICATION_REQUIRED unless the person signed in within
// the last few minutes.
func (c *Client) RemoveSignInMethod(ctx context.Context, kind, id string) error {
	path := "/api/v1/auth/security/methods/" + url.PathEscape(kind)
	if id != "" {
		path += "?" + url.Values{"id": {id}}.Encode()
	}
	httpReq, err := c.newRequest(ctx, http.MethodDelete, path, nil)
	if err != nil {
		return err
	}
	return c.do(httpReq, nil)
}

// GetMe retrieves the current user's info.
func (c *Client) GetMe(ctx context.Context) (*MeResponse, error) {
	httpReq, err := c.newRequest(ctx, http.MethodGet, "/api/v1/auth/me", nil)
	if err != nil {
		return nil, err
	}
	var resp MeResponse
	if err := c.do(httpReq, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// RegistryRepository is one image repository visible to a project, with the
// <org_short_id>/<project>/ prefix stripped for display.
//
// Bytes is the repository's deduplicated stored size as the registry reports
// it right now — the same reading metering sums into the project's registry
// usage and the org ceiling refuses a push against (ADR-128), so what a tenant
// sees is what they are bounded and billed by (fogpipe/cloud-workspace#284).
// Nil when the registry could not size this repository; Error says why. An
// unsized repository is not a zero-sized one.
type RegistryRepository struct {
	Name string `json:"name"`
	// ProjectID is the project the repository belongs to.
	ProjectID string `json:"project_id"`
	Bytes     *int64 `json:"bytes"`
	Error     string `json:"error,omitempty"`
}

// RegistryTagList is the set of image tags for one repository.
type RegistryTagList struct {
	Repository string   `json:"repository"`
	Tags       []string `json:"tags"`
}

// Scan states for one image (fogpipe/cloud-workspace#902).
//
// "Nothing has scanned this image", "the platform declined to scan it", "its
// scan failed" and "it was scanned and nothing was found" are different
// answers, and only the last means an image is clean. Collapsing any of the
// others into it reports an unexamined image as safe, in the surface whose
// entire job is reporting risk.
const (
	// ScanStateScanned: the scanner ran. Zero findings HERE, and only here, is
	// what clean means.
	ScanStateScanned = "scanned"
	// ScanStateRefused: the platform declined to scan it. Reason says why.
	ScanStateRefused = "refused"
	// ScanStateFailed: the scan ran and did not produce a usable result.
	ScanStateFailed = "failed"
	// ScanStatePending: nothing has scanned this image yet, and a scan will run
	// without anyone asking: the platform keeps this image's scan current, or
	// a scan of it is already in flight.
	ScanStatePending = "pending"
	// ScanStateUnscanned: nothing has scanned this image, and nothing will
	// until someone asks (ScanImage). The platform keeps current only the
	// images its workloads run and each repository's newest three; an older
	// image keeps whatever scan it last had, and this one never had one.
	ScanStateUnscanned = "unscanned"
	// ScanStateExternal: the image lives outside the Fogpipe registry, so no
	// scan of ours can ever exist for it. Distinct from ScanStatePending, which
	// resolves once the sweep reaches the image; this one never does (#934).
	ScanStateExternal = "external"
	// ScanStateUnresolved: the running revision recorded no image digest, so
	// there is nothing to look a scan up by. The question is unanswerable
	// rather than pending, and must read as neither pending nor clean (#934).
	ScanStateUnresolved = "unresolved"
)

// Outcomes of asking for one image's scan (ADR-214).
//
// Three, and the difference between the first two is the one that matters: a
// caller who asked twice wants to know that the second ask started nothing, not
// to be told "started" about a Job somebody else's request created.
const (
	// ScanDispatchStarted: this call created the Job.
	ScanDispatchStarted = "started"
	// ScanDispatchInFlight: a scan of this digest was already dispatched and has
	// not reported yet, so nothing new was started. One digest has one Job and
	// one ServiceAccount admitted to submit for it (ADR-076); a second would be
	// two writers for one row.
	ScanDispatchInFlight = "in_flight"
	// ScanDispatchRefused: the platform declined to scan it — the same refusals
	// the sweep records, reached synchronously. Reason says which.
	ScanDispatchRefused = "refused"
)

// ScanDispatch is what asking for one image's scan produced (ADR-214). It says
// what happened to the ASK, not what the scan found: the findings arrive when
// the Job reports, and are read with `registry cves` afterwards.
type ScanDispatch struct {
	Repository string `json:"repository"`
	// Ref is the tag or digest the caller named, as written.
	Ref string `json:"ref"`
	// Digest is what Ref resolved to, and what the scan is recorded against.
	Digest string `json:"digest"`
	// Outcome is one of the ScanDispatch* constants and is ALWAYS sent.
	Outcome string `json:"outcome"`
	// Reason carries the detail behind a refusal. Empty otherwise.
	Reason string `json:"reason,omitempty"`
	// DispatchedAt is when the scan now owed was dispatched — by this call for
	// ScanDispatchStarted, by whatever asked first for ScanDispatchInFlight.
	// Nil for a refusal, which dispatched nothing.
	DispatchedAt *time.Time `json:"dispatched_at,omitempty"`
}

// RegistryVulnerabilities is a CVE severity roll-up for one image, from the
// platform's scanner. Nil/absent when the image has not been scanned — read
// ScanState beside it rather than treating nil as "no vulnerabilities".
type RegistryVulnerabilities struct {
	MaxSeverity string `json:"max_severity"`
	Total       int    `json:"total"`
	Critical    int    `json:"critical"`
	High        int    `json:"high"`
	Medium      int    `json:"medium"`
	Low         int    `json:"low"`
	Unknown     int    `json:"unknown"`
}

// RegistryImage is one tagged image with metadata from the zot search extension.
// Size/Digest are zero when the search extension is unavailable.
//
// FirstSeenAt is when the registry was first seen holding this manifest, which
// fpcloud records itself. It is not the image's build date: the only timestamp
// an OCI image carries is the one its builder wrote, and reproducible builds pin
// that to a fixed epoch. Nil means no record yet, not old.
type RegistryImage struct {
	Tag             string                   `json:"tag"`
	Digest          string                   `json:"digest,omitempty"`
	Size            int64                    `json:"size,omitempty"`
	FirstSeenAt     *time.Time               `json:"first_seen_at,omitempty"`
	Vulnerabilities *RegistryVulnerabilities `json:"vulnerabilities,omitempty"`

	// ScanState is one of the ScanState* constants and is ALWAYS sent. No
	// omitempty: a client deriving "clean" from an absent key cannot tell an old
	// server, a dropped field and an unscanned image apart — the reasoning the
	// platform already applies to instance health, where healthy/archiving/
	// problems are all required for the same reason.
	ScanState string `json:"scan_state"`
	// ScannedAt is when the scan that produced Vulnerabilities ran. Nil unless
	// ScanState is scanned. A severity count with no date is a claim about an
	// image as of an unstated moment, and the vulnerability database moves.
	ScannedAt *time.Time `json:"scanned_at,omitempty"`
}

// RegistryImageList is the enriched set of images for one repository.
type RegistryImageList struct {
	Repository string          `json:"repository"`
	Images     []RegistryImage `json:"images"`
}

// RegistryCVEPackage is one package an image carries that a CVE affects.
// FixedVersion is empty when no upstream fix exists — the column that separates
// "bump and move on" from "assess reachability".
type RegistryCVEPackage struct {
	Name             string `json:"name"`
	Path             string `json:"path,omitempty"`
	InstalledVersion string `json:"installed_version,omitempty"`
	FixedVersion     string `json:"fixed_version,omitempty"`
}

// RegistryCVE is one vulnerability the scanner found in an image, with the
// packages it reaches the image through. It carries the vulnerability's title
// and no longer text: Reference links to its full description.
type RegistryCVE struct {
	ID        string               `json:"id"`
	Severity  string               `json:"severity"`
	Title     string               `json:"title,omitempty"`
	Reference string               `json:"reference,omitempty"`
	Packages  []RegistryCVEPackage `json:"packages"`
}

// RegistryCVEList is every CVE the scanner found in one image, most severe
// first — the list behind the count RegistryImage.Vulnerabilities reports.
type RegistryCVEList struct {
	Repository string        `json:"repository"`
	Tag        string        `json:"tag"`
	CVEs       []RegistryCVE `json:"cves"`

	// State is one of the ScanState* constants and is ALWAYS sent. An empty CVE
	// list means "nothing found" only when State is scanned; under any other
	// state it means nothing was looked for.
	State string `json:"state"`
	// ScannedAt is when the scan ran. Nil unless State is scanned.
	ScannedAt *time.Time `json:"scanned_at,omitempty"`
	// Reason says why, when State is refused or failed. Empty otherwise.
	Reason string `json:"reason,omitempty"`
}

// RegistryRetentionPolicy is an auto-delete rule for a project's registry repos.
// An empty Repo is the project-wide default. KeepLast keeps the newest N tags;
// MaxAgeDays deletes tags older than N days (newest KeepLast always protected).
type RegistryRetentionPolicy struct {
	ID         string    `json:"id"`
	ProjectID  string    `json:"project_id"`
	Repo       string    `json:"repo"`
	KeepLast   int       `json:"keep_last"`
	MaxAgeDays int       `json:"max_age_days"`
	Enabled    bool      `json:"enabled"`
	CreatedAt  time.Time `json:"created_at"`
	UpdatedAt  time.Time `json:"updated_at"`
}

// SetRetentionPolicyRequest upserts a retention policy for (project, repo).
type SetRetentionPolicyRequest struct {
	Repo       string `json:"repo"`
	KeepLast   int    `json:"keep_last"`
	MaxAgeDays int    `json:"max_age_days"`
	Enabled    bool   `json:"enabled"`
}

// RegistryRepoVisibility is a per-repository public/private setting (ADR-013 S4).
// A repo with Public = true is anonymously pullable; absence of a record means
// private. Repo is the project-relative name.
type RegistryRepoVisibility struct {
	ProjectID string    `json:"project_id"`
	Repo      string    `json:"repo"`
	Public    bool      `json:"public"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// SetRegistryVisibilityRequest upserts a repository's visibility for (project, repo).
type SetRegistryVisibilityRequest struct {
	Repo   string `json:"repo"`
	Public bool   `json:"public"`
}

// RetentionPreviewItem is one tag a retention policy would delete.
type RetentionPreviewItem struct {
	Repo        string     `json:"repo"`
	Tag         string     `json:"tag"`
	Digest      string     `json:"digest,omitempty"`
	Reason      string     `json:"reason"`
	FirstSeenAt *time.Time `json:"first_seen_at,omitempty"`
}

// RetentionPreview is the dry-run (or applied) set of retention deletions.
type RetentionPreview struct {
	Items []RetentionPreviewItem `json:"items"`
	// Tied are the tags beyond keep_last a policy keeps only because their
	// first-seen time ties with the Nth — a plan that cannot order a group
	// keeps it whole rather than choosing (ADR-063). Reported so an empty
	// Items never reads as a policy with nothing to do
	// (fogpipe/cloud-workspace#283).
	Tied []RetentionPreviewItem `json:"tied"`
	// Skipped is how many repositories could not be read; each is absent from
	// Items rather than represented as having nothing to delete.
	Skipped int `json:"skipped"`
}

// ListRegistryRepositories lists a project's registry repositories.
func (c *Client) ListRegistryRepositories(ctx context.Context, projectID string) ([]RegistryRepository, error) {
	httpReq, err := c.newRequest(ctx, http.MethodGet, "/api/v1/projects/"+projectID+"/repositories", nil)
	if err != nil {
		return nil, err
	}
	var repos []RegistryRepository
	if err := c.do(httpReq, &repos); err != nil {
		return nil, err
	}
	return repos, nil
}

// ListRegistryTags lists the tags of one repository (project-relative name).
func (c *Client) ListRegistryTags(ctx context.Context, projectID, repo string) (*RegistryTagList, error) {
	httpReq, err := c.newRequest(ctx, http.MethodGet,
		"/api/v1/projects/"+projectID+"/repositories/tags"+encodeQuery(RepositoryQuery{Repo: repo}), nil)
	if err != nil {
		return nil, err
	}
	var tags RegistryTagList
	if err := c.do(httpReq, &tags); err != nil {
		return nil, err
	}
	return &tags, nil
}

// ListRegistryImages lists one repository's images (project-relative name),
// newest first by when the registry first held each, with every image's scan
// state and the time of its scan.
func (c *Client) ListRegistryImages(ctx context.Context, projectID, repo string) (*RegistryImageList, error) {
	path := "/api/v1/projects/" + projectID + "/repositories/images" + encodeQuery(RepositoryQuery{Repo: repo})
	httpReq, err := c.newRequest(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}
	var out RegistryImageList
	if err := c.do(httpReq, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ListRegistryCVEs lists the CVEs the registry's scanner found in one image
// (project-relative repository name and tag).
func (c *Client) ListRegistryCVEs(ctx context.Context, projectID, repo, tag string) (*RegistryCVEList, error) {
	httpReq, err := c.newRequest(ctx, http.MethodGet,
		"/api/v1/projects/"+projectID+"/repositories/cves"+encodeQuery(RepositoryTagQuery{Repo: repo, Tag: tag}), nil)
	if err != nil {
		return nil, err
	}
	var out RegistryCVEList
	if err := c.do(httpReq, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ScanImage asks the platform to scan one image now rather than waiting for the
// sweep to reach it (ADR-214). Ref is a tag or a digest.
//
// It returns when the scan has been DISPATCHED, not when it has finished: the
// findings land on the image's scan record when the Job reports, and are read
// with ListRegistryCVEs afterwards.
func (c *Client) ScanImage(ctx context.Context, projectID, repo, ref string) (*ScanDispatch, error) {
	httpReq, err := c.newRequest(ctx, http.MethodPost,
		"/api/v1/projects/"+projectID+"/repositories/scan"+encodeQuery(RepositoryScanQuery{Repo: repo, Ref: ref}), nil)
	if err != nil {
		return nil, err
	}
	var out ScanDispatch
	if err := c.do(httpReq, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// DeleteRegistryTag deletes one tag from a repository (project-relative name).
func (c *Client) DeleteRegistryTag(ctx context.Context, projectID, repo, tag string) error {
	httpReq, err := c.newRequest(ctx, http.MethodDelete,
		"/api/v1/projects/"+projectID+"/repositories/tags"+encodeQuery(RepositoryTagQuery{Repo: repo, Tag: tag}), nil)
	if err != nil {
		return err
	}
	return c.do(httpReq, nil)
}

// ListRetentionPolicies lists a project's registry retention policies.
func (c *Client) ListRetentionPolicies(ctx context.Context, projectID string) ([]*RegistryRetentionPolicy, error) {
	httpReq, err := c.newRequest(ctx, http.MethodGet, "/api/v1/projects/"+projectID+"/repositories/retention", nil)
	if err != nil {
		return nil, err
	}
	var policies []*RegistryRetentionPolicy
	if err := c.do(httpReq, &policies); err != nil {
		return nil, err
	}
	return policies, nil
}

// SetRetentionPolicy upserts a retention policy (empty Repo = project default).
func (c *Client) SetRetentionPolicy(ctx context.Context, projectID string, req SetRetentionPolicyRequest) (*RegistryRetentionPolicy, error) {
	httpReq, err := c.newRequest(ctx, http.MethodPut, "/api/v1/projects/"+projectID+"/repositories/retention", req)
	if err != nil {
		return nil, err
	}
	var policy RegistryRetentionPolicy
	if err := c.do(httpReq, &policy); err != nil {
		return nil, err
	}
	return &policy, nil
}

// DeleteRetentionPolicy removes a retention policy (empty repo = project default).
func (c *Client) DeleteRetentionPolicy(ctx context.Context, projectID, repo string) error {
	httpReq, err := c.newRequest(ctx, http.MethodDelete,
		"/api/v1/projects/"+projectID+"/repositories/retention"+encodeQuery(RepositoryQuery{Repo: repo}), nil)
	if err != nil {
		return err
	}
	return c.do(httpReq, nil)
}

// PreviewRetention dry-runs the project's retention policies, returning the
// tags they would delete right now.
func (c *Client) PreviewRetention(ctx context.Context, projectID string) (*RetentionPreview, error) {
	httpReq, err := c.newRequest(ctx, http.MethodPost, "/api/v1/projects/"+projectID+"/repositories/retention/preview", nil)
	if err != nil {
		return nil, err
	}
	var preview RetentionPreview
	if err := c.do(httpReq, &preview); err != nil {
		return nil, err
	}
	return &preview, nil
}

// ApplyRetention enforces the project's retention policies now, deleting the
// selected tags and returning them.
func (c *Client) ApplyRetention(ctx context.Context, projectID string) (*RetentionPreview, error) {
	httpReq, err := c.newRequest(ctx, http.MethodPost, "/api/v1/projects/"+projectID+"/repositories/retention/apply", nil)
	if err != nil {
		return nil, err
	}
	var preview RetentionPreview
	if err := c.do(httpReq, &preview); err != nil {
		return nil, err
	}
	return &preview, nil
}

// ListRegistryVisibility lists a project's per-repo visibility records. A repo
// with no record is private (the default).
func (c *Client) ListRegistryVisibility(ctx context.Context, projectID string) ([]*RegistryRepoVisibility, error) {
	httpReq, err := c.newRequest(ctx, http.MethodGet, "/api/v1/projects/"+projectID+"/repositories/visibility", nil)
	if err != nil {
		return nil, err
	}
	var records []*RegistryRepoVisibility
	if err := c.do(httpReq, &records); err != nil {
		return nil, err
	}
	return records, nil
}

// SetRegistryVisibility sets one repository's public/private visibility.
func (c *Client) SetRegistryVisibility(ctx context.Context, projectID string, req SetRegistryVisibilityRequest) (*RegistryRepoVisibility, error) {
	httpReq, err := c.newRequest(ctx, http.MethodPut, "/api/v1/projects/"+projectID+"/repositories/visibility", req)
	if err != nil {
		return nil, err
	}
	var record RegistryRepoVisibility
	if err := c.do(httpReq, &record); err != nil {
		return nil, err
	}
	return &record, nil
}

// CreateProject creates a new project.
func (c *Client) CreateProject(ctx context.Context, req CreateProjectRequest) (*Project, error) {
	httpReq, err := c.newRequest(ctx, http.MethodPost, "/api/v1/projects", req)
	if err != nil {
		return nil, err
	}
	var project Project
	if err := c.do(httpReq, &project); err != nil {
		return nil, err
	}
	return &project, nil
}

// CreateProjectInOrg creates a new project under a specific organization.
func (c *Client) CreateProjectInOrg(ctx context.Context, orgID string, req CreateProjectRequest) (*Project, error) {
	httpReq, err := c.newRequest(ctx, http.MethodPost, "/api/v1/orgs/"+orgID+"/projects", req)
	if err != nil {
		return nil, err
	}
	var project Project
	if err := c.do(httpReq, &project); err != nil {
		return nil, err
	}
	return &project, nil
}

// GetProject retrieves a project by ID.
func (c *Client) GetProject(ctx context.Context, id string) (*Project, error) {
	httpReq, err := c.newRequest(ctx, http.MethodGet, "/api/v1/projects/"+id, nil)
	if err != nil {
		return nil, err
	}
	var project Project
	if err := c.do(httpReq, &project); err != nil {
		return nil, err
	}
	return &project, nil
}

// GetProjectInOrg reads a project by its organization and its name, which is
// unique only within the organization. The organization is its id, short id
// or name, and ref may also be the project's id, answered only when that
// project is in the organization. This is how a caller holding `<org>/<project>`
// finds the id every other project route takes.
func (c *Client) GetProjectInOrg(ctx context.Context, org, ref string) (*Project, error) {
	path := "/api/v1/orgs/" + url.PathEscape(org) + "/projects/" + url.PathEscape(ref)
	httpReq, err := c.newRequest(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}
	var project Project
	if err := c.do(httpReq, &project); err != nil {
		return nil, err
	}
	return &project, nil
}

// ListProjects lists all projects the caller can access across every org (IAM-driven).
func (c *Client) ListProjects(ctx context.Context) ([]*Project, error) {
	httpReq, err := c.newRequest(ctx, http.MethodGet, "/api/v1/projects", nil)
	if err != nil {
		return nil, err
	}
	var projects []*Project
	if err := c.do(httpReq, &projects); err != nil {
		return nil, err
	}
	return projects, nil
}

// ListProjectsInOrg lists the projects the caller can access within a single org
// (org id or name). Scoped, unlike ListProjects.
func (c *Client) ListProjectsInOrg(ctx context.Context, orgID string) ([]*Project, error) {
	httpReq, err := c.newRequest(ctx, http.MethodGet, "/api/v1/orgs/"+orgID+"/projects", nil)
	if err != nil {
		return nil, err
	}
	var projects []*Project
	if err := c.do(httpReq, &projects); err != nil {
		return nil, err
	}
	return projects, nil
}

// UpdateProjectEgress sets a project's egress mode (restricted, https, all),
// which takes the owner's permission on the project, not the editor's.
func (c *Client) UpdateProjectEgress(ctx context.Context, id, egress string) (*Project, error) {
	httpReq, err := c.newRequest(ctx, http.MethodPut, "/api/v1/projects/"+id+"/egress", SetProjectEgressRequest{Egress: egress})
	if err != nil {
		return nil, err
	}
	var project Project
	if err := c.do(httpReq, &project); err != nil {
		return nil, err
	}
	return &project, nil
}

// OrgAudit reads an organization's audit trail: every entry recorded in the
// organization's own scope and in any of its projects, deleted ones included.
// query takes resource_type, resource_id, actor, limit and offset.
func (c *Client) OrgAudit(ctx context.Context, orgID string, query AuditQuery) ([]*AuditEntry, error) {
	path := "/api/v1/orgs/" + orgID + "/audit"
	path += encodeQuery(query)
	httpReq, err := c.newRequest(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}
	var entries []*AuditEntry
	if err := c.do(httpReq, &entries); err != nil {
		return nil, err
	}
	return entries, nil
}

// ProjectAudit reads one project's audit trail. query as for OrgAudit.
func (c *Client) ProjectAudit(ctx context.Context, projectID string, query AuditQuery) ([]*AuditEntry, error) {
	path := "/api/v1/projects/" + projectID + "/audit"
	path += encodeQuery(query)
	httpReq, err := c.newRequest(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}
	var entries []*AuditEntry
	if err := c.do(httpReq, &entries); err != nil {
		return nil, err
	}
	return entries, nil
}

// MyAudit reads the caller's own entries, in every scope they were recorded
// in. query takes resource_type, resource_id, limit and offset; actor is the
// caller and is not a filter here.
func (c *Client) MyAudit(ctx context.Context, query AuditQuery) ([]*AuditEntry, error) {
	path := "/api/v1/auth/me/audit"
	path += encodeQuery(query)
	httpReq, err := c.newRequest(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}
	var entries []*AuditEntry
	if err := c.do(httpReq, &entries); err != nil {
		return nil, err
	}
	return entries, nil
}

// OrgCost reads what an org cost over a window (ADR-273). query takes from/to
// (RFC3339) and group_by (comma-separated: up to one of project, resource,
// resource_type and one of hour, day, month); empty means the month in
// progress, by resource type.
//
// Gated on the billing axis: a caller who can read the org's usage may still be
// refused here.
func (c *Client) OrgCost(ctx context.Context, orgID string, query CostQuery) (*CostReport, error) {
	path := "/api/v1/orgs/" + orgID + "/cost"
	path += encodeQuery(query)
	httpReq, err := c.newRequest(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}
	var report CostReport
	if err := c.do(httpReq, &report); err != nil {
		return nil, err
	}
	return &report, nil
}

// ProjectCost reads what one project cost over a window, at its org's real
// rates (ADR-273). query is OrgCost's. Needs read on the project, or a billing
// role on its org.
func (c *Client) ProjectCost(ctx context.Context, projectID string, query CostQuery) (*CostReport, error) {
	path := "/api/v1/projects/" + projectID + "/cost"
	path += encodeQuery(query)
	httpReq, err := c.newRequest(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}
	var report CostReport
	if err := c.do(httpReq, &report); err != nil {
		return nil, err
	}
	return &report, nil
}

// OrgCapacity reads what an org holds against what it may hold, per axis
// (ADR-279). query takes from/to (RFC3339) and step (hour or day); empty means
// the last 30 days, by day. Needs read on the org.
func (c *Client) OrgCapacity(ctx context.Context, orgID string, query CapacityQuery) (*CapacityReport, error) {
	path := "/api/v1/orgs/" + orgID + "/capacity"
	path += encodeQuery(query)
	httpReq, err := c.newRequest(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}
	var report CapacityReport
	if err := c.do(httpReq, &report); err != nil {
		return nil, err
	}
	return &report, nil
}

// ProjectCapacity reads what one project holds, with only whether its
// org is near its bound on each axis. query is OrgCapacity's. Needs read on
// the project.
func (c *Client) ProjectCapacity(ctx context.Context, projectID string, query CapacityQuery) (*CapacityReport, error) {
	path := "/api/v1/projects/" + projectID + "/capacity"
	path += encodeQuery(query)
	httpReq, err := c.newRequest(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}
	var report CapacityReport
	if err := c.do(httpReq, &report); err != nil {
		return nil, err
	}
	return &report, nil
}

// RequestQuota asks the operators to raise one of an org's bounds.
// An org holds one open request per axis: asking again while one is open
// answers with it and sends nothing new. Needs owner on the org.
func (c *Client) RequestQuota(ctx context.Context, orgID string, req RequestQuotaRequest) (*QuotaRequest, error) {
	path := "/api/v1/orgs/" + orgID + "/quota-requests"
	httpReq, err := c.newRequest(ctx, http.MethodPost, path, req)
	if err != nil {
		return nil, err
	}
	var out QuotaRequest
	if err := c.do(httpReq, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ListQuotaRequests returns an org's open requests to raise a bound, oldest
// first. Needs read on the org.
func (c *Client) ListQuotaRequests(ctx context.Context, orgID string) ([]QuotaRequest, error) {
	path := "/api/v1/orgs/" + orgID + "/quota-requests"
	httpReq, err := c.newRequest(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}
	out := []QuotaRequest{}
	if err := c.do(httpReq, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// RequestCredit asks the operators to let an org on a pool credit keep
// running past it. An org holds one open request: asking again while one is
// open answers with it and sends nothing new. Needs billing admin on the org.
func (c *Client) RequestCredit(ctx context.Context, orgID string, req RequestCreditRequest) (*CreditRequest, error) {
	path := "/api/v1/orgs/" + orgID + "/billing/credit-requests"
	httpReq, err := c.newRequest(ctx, http.MethodPost, path, req)
	if err != nil {
		return nil, err
	}
	var out CreditRequest
	if err := c.do(httpReq, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Signup redeems a signup code into an organization. It needs no credential:
// it is how someone without an account gets one.
func (c *Client) Signup(ctx context.Context, req SignupRequest) error {
	httpReq, err := c.newRequest(ctx, http.MethodPost, "/api/v1/signup", req)
	if err != nil {
		return err
	}
	return c.do(httpReq, nil)
}

// ListCreditRequests returns an org's open request to keep running past its
// credit, as a list of none or one. Needs a billing role on the org.
func (c *Client) ListCreditRequests(ctx context.Context, orgID string) ([]CreditRequest, error) {
	path := "/api/v1/orgs/" + orgID + "/billing/credit-requests"
	httpReq, err := c.newRequest(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}
	out := []CreditRequest{}
	if err := c.do(httpReq, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// ListPrices returns the platform's current price list.
//
// Unauthenticated — a rate is a published fact, not tenant data. Callable
// before you have an account, which is the point: the only other way to see
// what a resource costs is to have already been billed for it.
func (c *Client) ListPrices(ctx context.Context) ([]*Price, error) {
	httpReq, err := c.newRequest(ctx, http.MethodGet, "/api/v1/prices", nil)
	if err != nil {
		return nil, err
	}
	var prices []*Price
	if err := c.do(httpReq, &prices); err != nil {
		return nil, err
	}
	return prices, nil
}

// Changelog returns what changed in each release, newest first. A limit of 0
// takes the platform's own default.
//
// before names the last release a previous page showed, and reads the ones
// older than it — the changelog only grows, so no limit is a lasting answer to
// "show me the rest" (fogpipe/cloud-workspace#1054). The answer says whether
// more remain.
//
// Unauthenticated, like the price list: what shipped in a public release is a
// published fact, and the caller deciding whether to install the product has no
// account yet (fogpipe/cloud-workspace#1045).
func (c *Client) Changelog(ctx context.Context, limit int, before string) (*Changelog, error) {
	path := "/api/v1/changelog" + encodeQuery(ChangelogQuery{Limit: limit, Before: before})
	httpReq, err := c.newRequest(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}
	var out Changelog
	if err := c.do(httpReq, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// OrgPrices returns the rates one org's own invoices will use, and the book
// they come from.
//
// Different from ListPrices, which always answers the published list. An org
// granted another book is billed at rates the public list does not show, and
// quoting the public one at it is how a console and an invoice come to disagree.
func (c *Client) OrgPrices(ctx context.Context, orgID string) (*OrgPriceList, error) {
	httpReq, err := c.newRequest(ctx, http.MethodGet, "/api/v1/orgs/"+orgID+"/billing/prices", nil)
	if err != nil {
		return nil, err
	}
	var out OrgPriceList
	if err := c.do(httpReq, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Quote prices a spec before it exists, or a resize before it is made:
// what the organization would be billed for it an hour and a month,
// at its own rates, as a range from the spec's floor to its ceiling. Exactly
// one kind is set on the request. Needs project.cost, what reading the
// project's cost needs.
func (c *Client) Quote(ctx context.Context, projectID string, req QuoteRequest) (*Quote, error) {
	httpReq, err := c.newRequest(ctx, http.MethodPost, "/api/v1/projects/"+projectID+"/quote", req)
	if err != nil {
		return nil, err
	}
	var out Quote
	if err := c.do(httpReq, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ListInvoices returns an org's invoices, newest period first.
func (c *Client) ListInvoices(ctx context.Context, orgID string) ([]*Invoice, error) {
	httpReq, err := c.newRequest(ctx, http.MethodGet, "/api/v1/orgs/"+orgID+"/billing/invoices", nil)
	if err != nil {
		return nil, err
	}
	var invoices []*Invoice
	if err := c.do(httpReq, &invoices); err != nil {
		return nil, err
	}
	return invoices, nil
}

// GetInvoice returns one invoice with its line items.
func (c *Client) GetInvoice(ctx context.Context, orgID, invoiceID string) (*Invoice, error) {
	httpReq, err := c.newRequest(ctx, http.MethodGet,
		"/api/v1/orgs/"+orgID+"/billing/invoices/"+invoiceID, nil)
	if err != nil {
		return nil, err
	}
	var inv Invoice
	if err := c.do(httpReq, &inv); err != nil {
		return nil, err
	}
	return &inv, nil
}

// InvoiceUsage reads the usage one invoice billed, grouped as OrgCost groups
// a window: query takes group_by (up to one of project, resource,
// resource_type and one of hour, day, month; empty means resource_type).
// The invoice's lines are per project and meter and stay the bill; this is
// the same rows at the ledger's grain, usage from an earlier month the
// invoice billed late included. Gated as the invoice is.
func (c *Client) InvoiceUsage(ctx context.Context, orgID, invoiceID string, query InvoiceUsageQuery) (*CostReport, error) {
	path := "/api/v1/orgs/" + orgID + "/billing/invoices/" + invoiceID + "/usage"
	path += encodeQuery(query)
	httpReq, err := c.newRequest(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}
	var report CostReport
	if err := c.do(httpReq, &report); err != nil {
		return nil, err
	}
	return &report, nil
}

// CreditNoteDocument reads one credit note of an invoice as the PDF it was
// issued as. The caller reads and closes the body. Gated as the invoice is.
func (c *Client) CreditNoteDocument(ctx context.Context, orgID, invoiceID, creditNoteID string) (io.ReadCloser, error) {
	path := "/api/v1/orgs/" + orgID + "/billing/invoices/" + invoiceID + "/credit-notes/" + creditNoteID + "/document.pdf"
	httpReq, err := c.newRequest(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Accept", "application/pdf")
	resp, err := c.HTTPClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("executing request: %w", err)
	}
	if resp.StatusCode >= 400 {
		defer resp.Body.Close()
		apiErr := &APIError{StatusCode: resp.StatusCode}
		if err := json.NewDecoder(resp.Body).Decode(apiErr); err != nil {
			return nil, &APIError{StatusCode: resp.StatusCode, Message: fmt.Sprintf("HTTP %d", resp.StatusCode)}
		}
		return nil, apiErr
	}
	return resp.Body, nil
}

// InvoiceStatement reads one invoice as a PDF statement: the month's totals
// and its lines as billed, the document a tenant forwards to their
// bookkeeping. The caller reads and closes the body. Gated as the invoice is.
func (c *Client) InvoiceStatement(ctx context.Context, orgID, invoiceID string) (io.ReadCloser, error) {
	httpReq, err := c.newRequest(ctx, http.MethodGet, "/api/v1/orgs/"+orgID+"/billing/invoices/"+invoiceID+"/statement.pdf", nil)
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Accept", "application/pdf")
	resp, err := c.HTTPClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("executing request: %w", err)
	}
	if resp.StatusCode >= 400 {
		defer resp.Body.Close()
		apiErr := &APIError{StatusCode: resp.StatusCode}
		if err := json.NewDecoder(resp.Body).Decode(apiErr); err != nil {
			return nil, &APIError{StatusCode: resp.StatusCode, Message: fmt.Sprintf("HTTP %d", resp.StatusCode)}
		}
		return nil, apiErr
	}
	return resp.Body, nil
}

// GetOrgCredit returns the credit an org holds for the month in progress
// Requires a billing role; a 404 means the month is not covered.
func (c *Client) GetOrgCredit(ctx context.Context, orgID string) (*OrgCredit, error) {
	httpReq, err := c.newRequest(ctx, http.MethodGet, "/api/v1/orgs/"+orgID+"/billing/credit", nil)
	if err != nil {
		return nil, err
	}
	var credit OrgCredit
	if err := c.do(httpReq, &credit); err != nil {
		return nil, err
	}
	return &credit, nil
}

// GetBudget returns an org's budget and the threshold crossings recorded against
// it. Requires a billing role; a nil Budget means none is set.
func (c *Client) GetBudget(ctx context.Context, orgID string) (*BudgetView, error) {
	httpReq, err := c.newRequest(ctx, http.MethodGet, "/api/v1/orgs/"+orgID+"/billing/budget", nil)
	if err != nil {
		return nil, err
	}
	var view BudgetView
	if err := c.do(httpReq, &view); err != nil {
		return nil, err
	}
	return &view, nil
}

// SetBudget creates or replaces an org's budget. Requires billing.admin.
func (c *Client) SetBudget(ctx context.Context, orgID string, req SetBudgetRequest) (*BillingBudget, error) {
	httpReq, err := c.newRequest(ctx, http.MethodPut, "/api/v1/orgs/"+orgID+"/billing/budget", req)
	if err != nil {
		return nil, err
	}
	var b BillingBudget
	if err := c.do(httpReq, &b); err != nil {
		return nil, err
	}
	return &b, nil
}

// DeleteBudget removes an org's budget, stopping further alerts. Crossings
// already recorded are kept. Requires billing.admin.
func (c *Client) DeleteBudget(ctx context.Context, orgID string) error {
	httpReq, err := c.newRequest(ctx, http.MethodDelete, "/api/v1/orgs/"+orgID+"/billing/budget", nil)
	if err != nil {
		return err
	}
	return c.do(httpReq, nil)
}

// GetPaymentMethod returns how an org pays by card. Requires a billing role.
func (c *Client) GetPaymentMethod(ctx context.Context, orgID string) (*PaymentMethod, error) {
	httpReq, err := c.newRequest(ctx, http.MethodGet, "/api/v1/orgs/"+orgID+"/billing/payment-method", nil)
	if err != nil {
		return nil, err
	}
	var pm PaymentMethod
	if err := c.do(httpReq, &pm); err != nil {
		return nil, err
	}
	return &pm, nil
}

// SetPaymentMethod records the caller's consent to the mandate and starts
// adding a card: the answer's Setup.CheckoutURL is where the card is entered.
// The card replaces the one on file once the checkout completes. Requires
// billing.admin, and a person rather than a service account.
func (c *Client) SetPaymentMethod(ctx context.Context, orgID string, req SetPaymentMethodRequest) (*PaymentMethod, error) {
	httpReq, err := c.newRequest(ctx, http.MethodPut, "/api/v1/orgs/"+orgID+"/billing/payment-method", req)
	if err != nil {
		return nil, err
	}
	var pm PaymentMethod
	if err := c.do(httpReq, &pm); err != nil {
		return nil, err
	}
	return &pm, nil
}

// PayInvoice starts a card payment of an issued invoice, in the way req
// names: with req.Consent on the payment provider's checkout, or it continues
// the one already open for it, where the answer's CheckoutURL is where it is
// completed and the card paid with is kept as the card on file; or with
// req.CardOnFile, for an invoice whose charge on its day failed or that had
// no card when issued, a charge of the card on file now. The answer's
// PaymentID is the payment,
// whose own read says how it ended. Requires billing.admin, and a person
// rather than a service account.
func (c *Client) PayInvoice(ctx context.Context, orgID, invoiceID string, req PayInvoiceRequest) (*InvoicePayment, error) {
	httpReq, err := c.newRequest(ctx, http.MethodPost, "/api/v1/orgs/"+orgID+"/billing/invoices/"+invoiceID+"/payments", req)
	if err != nil {
		return nil, err
	}
	var p InvoicePayment
	if err := c.do(httpReq, &p); err != nil {
		return nil, err
	}
	return &p, nil
}

// GetBillingPayment returns one payment of the organization, read again from
// the payment provider while it is in flight. Requires a billing role.
func (c *Client) GetBillingPayment(ctx context.Context, orgID, paymentID string) (*BillingPayment, error) {
	httpReq, err := c.newRequest(ctx, http.MethodGet, "/api/v1/orgs/"+orgID+"/billing/payments/"+paymentID, nil)
	if err != nil {
		return nil, err
	}
	var p BillingPayment
	if err := c.do(httpReq, &p); err != nil {
		return nil, err
	}
	return &p, nil
}

// DeletePaymentMethod removes the card on file. Requires billing.admin.
func (c *Client) DeletePaymentMethod(ctx context.Context, orgID string) error {
	httpReq, err := c.newRequest(ctx, http.MethodDelete, "/api/v1/orgs/"+orgID+"/billing/payment-method", nil)
	if err != nil {
		return err
	}
	return c.do(httpReq, nil)
}

// GetOnboarding returns where an org stands with its onboarding. Requires
// read access to the org.
func (c *Client) GetOnboarding(ctx context.Context, orgID string) (*Onboarding, error) {
	httpReq, err := c.newRequest(ctx, http.MethodGet, "/api/v1/orgs/"+orgID+"/onboarding", nil)
	if err != nil {
		return nil, err
	}
	var o Onboarding
	if err := c.do(httpReq, &o); err != nil {
		return nil, err
	}
	return &o, nil
}

// GetBillingDetails returns who an org's invoices are made out to, empty
// until set. Requires a billing role.
func (c *Client) GetBillingDetails(ctx context.Context, orgID string) (*BillingDetails, error) {
	httpReq, err := c.newRequest(ctx, http.MethodGet, "/api/v1/orgs/"+orgID+"/billing/details", nil)
	if err != nil {
		return nil, err
	}
	var d BillingDetails
	if err := c.do(httpReq, &d); err != nil {
		return nil, err
	}
	return &d, nil
}

// SetBillingDetails sets who an org's invoices are made out to, replacing
// what was there. An invoice already issued keeps the details it was issued
// with. Requires billing.admin.
func (c *Client) SetBillingDetails(ctx context.Context, orgID string, req SetBillingDetailsRequest) (*BillingDetails, error) {
	httpReq, err := c.newRequest(ctx, http.MethodPut, "/api/v1/orgs/"+orgID+"/billing/details", req)
	if err != nil {
		return nil, err
	}
	var d BillingDetails
	if err := c.do(httpReq, &d); err != nil {
		return nil, err
	}
	return &d, nil
}

// DeleteProject accepts a project's deletion and returns it in `deleting`.
//
// The teardown continues server-side after this returns: emptying a project's
// backup storage is bounded by how much of it there is, not by any timeout this
// client could set. The project is already gone from every list and refuses
// writes; GetProject answers until the teardown has finished. Until then a
// create under the same name is refused with a 409 whose code is
// PROJECT_TEARING_DOWN.
func (c *Client) DeleteProject(ctx context.Context, id string) (*Project, error) {
	httpReq, err := c.newRequest(ctx, http.MethodDelete, "/api/v1/projects/"+id, nil)
	if err != nil {
		return nil, err
	}
	var project Project
	if err := c.do(httpReq, &project); err != nil {
		return nil, err
	}
	return &project, nil
}

// MoveProjectResult is the response from re-homing a project to its org-prefixed
// namespace: the updated project plus any per-app redeploy warnings.
type MoveProjectResult struct {
	Project  *Project `json:"project"`
	Warnings []string `json:"warnings,omitempty"`
}

// MoveProject re-homes a project into its canonical org-prefixed namespace
// (<org short id>-<name>). force proceeds past the stateful-resource guard;
// instance/PVC data is not migrated and must be handled separately.
func (c *Client) MoveProject(ctx context.Context, id string, force bool) (*MoveProjectResult, error) {
	httpReq, err := c.newRequest(ctx, http.MethodPost, "/api/v1/projects/"+id+"/move", map[string]bool{"force": force})
	if err != nil {
		return nil, err
	}
	var res MoveProjectResult
	if err := c.do(httpReq, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// UpdateProjectDisplayName changes a project's mutable, cosmetic display name
// (ADR-036). The frozen name — which anchors the k8s namespace and registry path —
// is untouched, so this is a plain label change with no cluster impact.
func (c *Client) UpdateProjectDisplayName(ctx context.Context, id, displayName string) (*Project, error) {
	httpReq, err := c.newRequest(ctx, http.MethodPatch, "/api/v1/projects/"+id, UpdateProjectRequest{DisplayName: displayName})
	if err != nil {
		return nil, err
	}
	var proj Project
	if err := c.do(httpReq, &proj); err != nil {
		return nil, err
	}
	return &proj, nil
}

// CreateApp creates a new app in a project.
func (c *Client) CreateApp(ctx context.Context, projectID string, req CreateAppRequest) (*App, error) {
	httpReq, err := c.newRequest(ctx, http.MethodPost, "/api/v1/projects/"+projectID+"/apps", req)
	if err != nil {
		return nil, err
	}
	var app App
	if err := c.do(httpReq, &app); err != nil {
		return nil, err
	}
	return &app, nil
}

// GetApp retrieves an app by ID.
func (c *Client) GetApp(ctx context.Context, id string) (*App, error) {
	httpReq, err := c.newRequest(ctx, http.MethodGet, "/api/v1/apps/"+id, nil)
	if err != nil {
		return nil, err
	}
	var app App
	if err := c.do(httpReq, &app); err != nil {
		return nil, err
	}
	return &app, nil
}

// ListAppEvents lists the warnings recorded against an app — admission
// refusals (quota), image pull failures, container crashes — the explanation
// when a deploy produced no pods and no logs.
func (c *Client) ListAppEvents(ctx context.Context, appID string) ([]AppEvent, error) {
	httpReq, err := c.newRequest(ctx, http.MethodGet, "/api/v1/apps/"+appID+"/events", nil)
	if err != nil {
		return nil, err
	}
	var events []AppEvent
	if err := c.do(httpReq, &events); err != nil {
		return nil, err
	}
	return events, nil
}

// ListApps lists all apps in a project.
func (c *Client) ListApps(ctx context.Context, projectID string) ([]*App, error) {
	httpReq, err := c.newRequest(ctx, http.MethodGet, "/api/v1/projects/"+projectID+"/apps", nil)
	if err != nil {
		return nil, err
	}
	var apps []*App
	if err := c.do(httpReq, &apps); err != nil {
		return nil, err
	}
	return apps, nil
}

// DeployApp deploys a new revision of an app.
func (c *Client) DeployApp(ctx context.Context, id string, req DeployRequest) (*App, error) {
	httpReq, err := c.newRequest(ctx, http.MethodPost, "/api/v1/apps/"+id+"/deploy", req)
	if err != nil {
		return nil, err
	}
	var app App
	if err := c.do(httpReq, &app); err != nil {
		return nil, err
	}
	return &app, nil
}

// ReconcileApp re-applies an app's runtime from control-plane state, repairing
// drifted cluster objects. Unlike DeployApp it changes no image, writes no
// deployment record, and does not run the release command.
func (c *Client) ReconcileApp(ctx context.Context, id string) (*App, error) {
	httpReq, err := c.newRequest(ctx, http.MethodPost, "/api/v1/apps/"+id+"/reconcile", nil)
	if err != nil {
		return nil, err
	}
	var app App
	if err := c.do(httpReq, &app); err != nil {
		return nil, err
	}
	return &app, nil
}

// RestartApp rolls an always-on app's pods under the spec they already run.
// Not a deploy and not a reconcile: nothing is re-rendered, the image is
// unchanged and the release command does not run.
func (c *Client) RestartApp(ctx context.Context, id string) (*App, error) {
	httpReq, err := c.newRequest(ctx, http.MethodPost, "/api/v1/apps/"+id+"/restart", nil)
	if err != nil {
		return nil, err
	}
	var app App
	if err := c.do(httpReq, &app); err != nil {
		return nil, err
	}
	return &app, nil
}

// UpgradeApp deploys the catalog's current version of the template an app was
// deployed from, as a named release (ADR-235). Refused on an app with no
// template.
func (c *Client) UpgradeApp(ctx context.Context, id string) (*App, error) {
	httpReq, err := c.newRequest(ctx, http.MethodPost, "/api/v1/apps/"+id+"/upgrade", nil)
	if err != nil {
		return nil, err
	}
	var app App
	if err := c.do(httpReq, &app); err != nil {
		return nil, err
	}
	return &app, nil
}

// ListTemplates lists the curated app catalog (ADR-235).
func (c *Client) ListTemplates(ctx context.Context) ([]Template, error) {
	httpReq, err := c.newRequest(ctx, http.MethodGet, "/api/v1/templates", nil)
	if err != nil {
		return nil, err
	}
	var out []Template
	if err := c.do(httpReq, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// GetTemplate reads one catalog entry by name.
func (c *Client) GetTemplate(ctx context.Context, name string) (*Template, error) {
	httpReq, err := c.newRequest(ctx, http.MethodGet, "/api/v1/templates/"+name, nil)
	if err != nil {
		return nil, err
	}
	var out Template
	if err := c.do(httpReq, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// InstantiateTemplate deploys a catalog entry into a project as an app, a
// managed instance and a bucket the project then owns outright.
// It returns the app and names what was made beside it.
func (c *Client) InstantiateTemplate(ctx context.Context, projectID, name string, req InstantiateTemplateRequest) (*TemplateDeployment, error) {
	httpReq, err := c.newRequest(ctx, http.MethodPost, "/api/v1/projects/"+projectID+"/templates/"+name, req)
	if err != nil {
		return nil, err
	}
	var dep TemplateDeployment
	if err := c.do(httpReq, &dep); err != nil {
		return nil, err
	}
	return &dep, nil
}

// ScaleApp updates the scaling configuration for an app.
func (c *Client) ScaleApp(ctx context.Context, id string, req ScaleRequest) (*App, error) {
	httpReq, err := c.newRequest(ctx, http.MethodPut, "/api/v1/apps/"+id+"/scale", req)
	if err != nil {
		return nil, err
	}
	var app App
	if err := c.do(httpReq, &app); err != nil {
		return nil, err
	}
	return &app, nil
}

// UpdateAppDisplayName changes an app's mutable, cosmetic display name (ADR-036).
// The frozen name — which names the k8s resources and the URL — is untouched, so
// this is a plain label change with no downtime or redeploy.
func (c *Client) UpdateAppDisplayName(ctx context.Context, id, displayName string) (*App, error) {
	httpReq, err := c.newRequest(ctx, http.MethodPatch, "/api/v1/apps/"+id, UpdateAppRequest{DisplayName: displayName})
	if err != nil {
		return nil, err
	}
	var app App
	if err := c.do(httpReq, &app); err != nil {
		return nil, err
	}
	return &app, nil
}

// SetAppSecurityContext replaces an app's security context, or clears it when sc
// is nil so the app returns to the platform default. Clearing is how a non-root
// opt-out is revoked once the image no longer needs it.
func (c *Client) SetAppSecurityContext(ctx context.Context, id string, sc *SecurityContext) (*App, error) {
	httpReq, err := c.newRequest(ctx, http.MethodPut, "/api/v1/apps/"+id+"/security-context",
		SetSecurityContextRequest{SecurityContext: sc})
	if err != nil {
		return nil, err
	}
	var app App
	if err := c.do(httpReq, &app); err != nil {
		return nil, err
	}
	return &app, nil
}

// UpdateAppURLSlug sets or clears an app's optional vanity host override (ADR-040).
// An empty slug clears it, reverting the host to the derived label; a non-empty slug
// makes the app reachable at <slug>.<tenant domain>. Always-on mode only.
func (c *Client) UpdateAppURLSlug(ctx context.Context, id, slug string) (*App, error) {
	httpReq, err := c.newRequest(ctx, http.MethodPatch, "/api/v1/apps/"+id, UpdateAppRequest{URLSlug: &slug})
	if err != nil {
		return nil, err
	}
	var app App
	if err := c.do(httpReq, &app); err != nil {
		return nil, err
	}
	return &app, nil
}

// CreateProjectSecret creates a named secret in the project (#1069). The value
// never comes back from any read.
func (c *Client) CreateProjectSecret(ctx context.Context, projectID, name, value string) (*Secret, error) {
	httpReq, err := c.newRequest(ctx, http.MethodPost, "/api/v1/projects/"+projectID+"/secrets", CreateSecretRequest{Name: name, Value: value})
	if err != nil {
		return nil, err
	}
	var sec Secret
	if err := c.do(httpReq, &sec); err != nil {
		return nil, err
	}
	return &sec, nil
}

// CreateOrgSecret creates a named secret in the organization (ADR-287),
// referenced by an app in any of its projects as "org/<name>".
func (c *Client) CreateOrgSecret(ctx context.Context, orgID, name, value string) (*Secret, error) {
	httpReq, err := c.newRequest(ctx, http.MethodPost, "/api/v1/orgs/"+orgID+"/secrets", CreateSecretRequest{Name: name, Value: value})
	if err != nil {
		return nil, err
	}
	var sec Secret
	if err := c.do(httpReq, &sec); err != nil {
		return nil, err
	}
	return &sec, nil
}

// ListProjectSecrets lists the project's secrets: names and who references
// them, never values.
func (c *Client) ListProjectSecrets(ctx context.Context, projectID string) ([]*Secret, error) {
	httpReq, err := c.newRequest(ctx, http.MethodGet, "/api/v1/projects/"+projectID+"/secrets", nil)
	if err != nil {
		return nil, err
	}
	var out []*Secret
	if err := c.do(httpReq, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// The lists below are a project's own list, joined over every project of the
// organization the caller reaches: each row is what that project's list
// answers and carries the project's id, and a project whose list the caller
// may not read adds none.

// ListAppsInOrg lists the apps of every project in an organization.
func (c *Client) ListAppsInOrg(ctx context.Context, orgID string) ([]*App, error) {
	httpReq, err := c.newRequest(ctx, http.MethodGet, "/api/v1/orgs/"+orgID+"/apps", nil)
	if err != nil {
		return nil, err
	}
	var out []*App
	if err := c.do(httpReq, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// ListPostgresInOrg lists the Postgres instances of every project in an organization.
func (c *Client) ListPostgresInOrg(ctx context.Context, orgID string) ([]*Postgres, error) {
	httpReq, err := c.newRequest(ctx, http.MethodGet, "/api/v1/orgs/"+orgID+"/postgres", nil)
	if err != nil {
		return nil, err
	}
	var out []*Postgres
	if err := c.do(httpReq, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// ListBucketsInOrg lists the buckets, websites among them of every project in an organization.
func (c *Client) ListBucketsInOrg(ctx context.Context, orgID string) ([]*Bucket, error) {
	httpReq, err := c.newRequest(ctx, http.MethodGet, "/api/v1/orgs/"+orgID+"/buckets", nil)
	if err != nil {
		return nil, err
	}
	var out []*Bucket
	if err := c.do(httpReq, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// ListJobsInOrg lists the scheduled jobs of every project in an organization.
func (c *Client) ListJobsInOrg(ctx context.Context, orgID string) ([]*Job, error) {
	httpReq, err := c.newRequest(ctx, http.MethodGet, "/api/v1/orgs/"+orgID+"/jobs", nil)
	if err != nil {
		return nil, err
	}
	var out []*Job
	if err := c.do(httpReq, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// ListRunnersInOrg lists the CI runners of every project in an organization.
func (c *Client) ListRunnersInOrg(ctx context.Context, orgID string) ([]*Runner, error) {
	httpReq, err := c.newRequest(ctx, http.MethodGet, "/api/v1/orgs/"+orgID+"/runners", nil)
	if err != nil {
		return nil, err
	}
	var out []*Runner
	if err := c.do(httpReq, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// ListDomainsInOrg lists the hostnames of every project in an organization.
func (c *Client) ListDomainsInOrg(ctx context.Context, orgID string) ([]DomainStatus, error) {
	httpReq, err := c.newRequest(ctx, http.MethodGet, "/api/v1/orgs/"+orgID+"/domains", nil)
	if err != nil {
		return nil, err
	}
	var out []DomainStatus
	if err := c.do(httpReq, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// ListFirewallsInOrg lists the firewalls of every project in an organization.
func (c *Client) ListFirewallsInOrg(ctx context.Context, orgID string) ([]*Firewall, error) {
	httpReq, err := c.newRequest(ctx, http.MethodGet, "/api/v1/orgs/"+orgID+"/firewalls", nil)
	if err != nil {
		return nil, err
	}
	var out []*Firewall
	if err := c.do(httpReq, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// ListRepositoriesInOrg lists the image repositories of every project in an organization.
func (c *Client) ListRepositoriesInOrg(ctx context.Context, orgID string) ([]RegistryRepository, error) {
	httpReq, err := c.newRequest(ctx, http.MethodGet, "/api/v1/orgs/"+orgID+"/repositories", nil)
	if err != nil {
		return nil, err
	}
	var out []RegistryRepository
	if err := c.do(httpReq, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// ListTrustBindingsInOrg lists the OIDC federation trust bindings of every project in an organization.
func (c *Client) ListTrustBindingsInOrg(ctx context.Context, orgID string) ([]*TrustBinding, error) {
	httpReq, err := c.newRequest(ctx, http.MethodGet, "/api/v1/orgs/"+orgID+"/federation", nil)
	if err != nil {
		return nil, err
	}
	var out []*TrustBinding
	if err := c.do(httpReq, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// ListSecretsInOrg lists the organization's own secrets and those of every
// project in it. ListOrgSecrets is the organization's own alone.
func (c *Client) ListSecretsInOrg(ctx context.Context, orgID string) ([]*Secret, error) {
	httpReq, err := c.newRequest(ctx, http.MethodGet, "/api/v1/orgs/"+orgID+"/secrets"+encodeQuery(OrgScopeQuery{Include: IncludeProjects}), nil)
	if err != nil {
		return nil, err
	}
	var out []*Secret
	if err := c.do(httpReq, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// ListServiceAccountsInOrg lists the organization's own service accounts and
// those of every project in it. ListOrgServiceAccounts is the organization's
// own alone.
func (c *Client) ListServiceAccountsInOrg(ctx context.Context, orgID string) ([]*ServiceAccount, error) {
	httpReq, err := c.newRequest(ctx, http.MethodGet, "/api/v1/orgs/"+orgID+"/service-accounts"+encodeQuery(OrgScopeQuery{Include: IncludeProjects}), nil)
	if err != nil {
		return nil, err
	}
	var out []*ServiceAccount
	if err := c.do(httpReq, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// ListOrgSecrets lists the organization's secrets: names and the
// "<project>/<app>" references across its projects, never values.
func (c *Client) ListOrgSecrets(ctx context.Context, orgID string) ([]*Secret, error) {
	httpReq, err := c.newRequest(ctx, http.MethodGet, "/api/v1/orgs/"+orgID+"/secrets", nil)
	if err != nil {
		return nil, err
	}
	var out []*Secret
	if err := c.do(httpReq, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// GetSecret reads one secret's metadata by id, whichever scope it is in.
func (c *Client) GetSecret(ctx context.Context, id string) (*Secret, error) {
	httpReq, err := c.newRequest(ctx, http.MethodGet, "/api/v1/secrets/"+id, nil)
	if err != nil {
		return nil, err
	}
	var sec Secret
	if err := c.do(httpReq, &sec); err != nil {
		return nil, err
	}
	return &sec, nil
}

// AccessSecret reads a secret's value: the one read that returns it, audited,
// and allowed to whoever may hand the secret to an app or holds it (ADR-289).
func (c *Client) AccessSecret(ctx context.Context, id string) (*SecretValue, error) {
	httpReq, err := c.newRequest(ctx, http.MethodGet, "/api/v1/secrets/"+id+"/value", nil)
	if err != nil {
		return nil, err
	}
	var v SecretValue
	if err := c.do(httpReq, &v); err != nil {
		return nil, err
	}
	return &v, nil
}

// UpdateSecret replaces a secret's value and rolls every app referencing it
// onto the new one. An instance's owner secret refuses this; rotate the
// instance instead.
func (c *Client) UpdateSecret(ctx context.Context, id, value string) (*Secret, error) {
	httpReq, err := c.newRequest(ctx, http.MethodPut, "/api/v1/secrets/"+id, UpdateSecretRequest{Value: value})
	if err != nil {
		return nil, err
	}
	var sec Secret
	if err := c.do(httpReq, &sec); err != nil {
		return nil, err
	}
	return &sec, nil
}

// DeleteSecret removes a secret nothing references.
func (c *Client) DeleteSecret(ctx context.Context, id string) error {
	httpReq, err := c.newRequest(ctx, http.MethodDelete, "/api/v1/secrets/"+id, nil)
	if err != nil {
		return err
	}
	return c.do(httpReq, nil)
}

// CreateFirewall creates a firewall in the project.
func (c *Client) CreateFirewall(ctx context.Context, projectID string, req CreateFirewallRequest) (*Firewall, error) {
	if req.Rules == nil {
		req.Rules = []FirewallRuleRequest{}
	}
	httpReq, err := c.newRequest(ctx, http.MethodPost, "/api/v1/projects/"+projectID+"/firewalls", req)
	if err != nil {
		return nil, err
	}
	var fw Firewall
	if err := c.do(httpReq, &fw); err != nil {
		return nil, err
	}
	return &fw, nil
}

// ListFirewalls lists the project's firewalls, each with its rules and the
// targets it is attached to.
func (c *Client) ListFirewalls(ctx context.Context, projectID string) ([]*Firewall, error) {
	httpReq, err := c.newRequest(ctx, http.MethodGet, "/api/v1/projects/"+projectID+"/firewalls", nil)
	if err != nil {
		return nil, err
	}
	var out []*Firewall
	if err := c.do(httpReq, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// GetFirewall reads one firewall by id, with its findings.
func (c *Client) GetFirewall(ctx context.Context, id string) (*Firewall, error) {
	httpReq, err := c.newRequest(ctx, http.MethodGet, "/api/v1/firewalls/"+id, nil)
	if err != nil {
		return nil, err
	}
	var fw Firewall
	if err := c.do(httpReq, &fw); err != nil {
		return nil, err
	}
	return &fw, nil
}

// UpdateFirewall replaces a firewall's description, default action and rules.
// A change to the content stores a new revision and returns at once; the edge
// follows, and each target reports the revision it enforces. With
// req.IfRevision set, a firewall that has moved past that revision fails with
// a 409 APIError (code FIREWALL_REVISION_CONFLICT) and nothing is written.
func (c *Client) UpdateFirewall(ctx context.Context, id string, req UpdateFirewallRequest) (*Firewall, error) {
	if req.Rules == nil {
		req.Rules = []FirewallRuleRequest{}
	}
	httpReq, err := c.newRequest(ctx, http.MethodPut, "/api/v1/firewalls/"+id, req)
	if err != nil {
		return nil, err
	}
	var fw Firewall
	if err := c.do(httpReq, &fw); err != nil {
		return nil, err
	}
	return &fw, nil
}

// DeleteFirewall deletes a firewall nothing is attached to. One still
// attached fails with a 409 APIError (code FIREWALL_ATTACHED) naming the
// targets.
func (c *Client) DeleteFirewall(ctx context.Context, id string) error {
	httpReq, err := c.newRequest(ctx, http.MethodDelete, "/api/v1/firewalls/"+id, nil)
	if err != nil {
		return err
	}
	return c.do(httpReq, nil)
}

// CreateFirewallRule adds one rule at req.Priority and leaves every other
// rule as it is, so nothing is read first and two rules created at once both
// land. A priority a rule already holds fails with an *APIError whose Code is
// "FIREWALL_RULE_EXISTS": that rule is changed with UpdateFirewallRule. It
// answers the firewall as the write left it, with its findings.
func (c *Client) CreateFirewallRule(ctx context.Context, id string, req CreateFirewallRuleRequest) (*Firewall, error) {
	httpReq, err := c.newRequest(ctx, http.MethodPost, "/api/v1/firewalls/"+id+"/rules", req)
	if err != nil {
		return nil, err
	}
	var fw Firewall
	if err := c.do(httpReq, &fw); err != nil {
		return nil, err
	}
	return &fw, nil
}

// UpdateFirewallRule changes the fields req sets on the rule at priority, as
// the firewall holds that rule when the write is made, and leaves every other
// field and every other rule as it is. req.Priority moves the rule, in the
// same revision. A firewall with no rule at priority answers 404, and a move
// onto a priority another rule holds fails with an *APIError whose Code is
// "FIREWALL_RULE_EXISTS". It answers the firewall as the write left it, with
// its findings.
func (c *Client) UpdateFirewallRule(ctx context.Context, id string, priority int, req UpdateFirewallRuleRequest) (*Firewall, error) {
	httpReq, err := c.newRequest(ctx, http.MethodPatch, "/api/v1/firewalls/"+id+"/rules/"+strconv.Itoa(priority), req)
	if err != nil {
		return nil, err
	}
	var fw Firewall
	if err := c.do(httpReq, &fw); err != nil {
		return nil, err
	}
	return &fw, nil
}

// DeleteFirewallRule removes the rule at priority and leaves every other rule
// as it is. A firewall with no rule there answers 404. It answers the
// firewall as the removal left it, with its findings.
func (c *Client) DeleteFirewallRule(ctx context.Context, id string, priority int) (*Firewall, error) {
	httpReq, err := c.newRequest(ctx, http.MethodDelete, "/api/v1/firewalls/"+id+"/rules/"+strconv.Itoa(priority), nil)
	if err != nil {
		return nil, err
	}
	var fw Firewall
	if err := c.do(httpReq, &fw); err != nil {
		return nil, err
	}
	return &fw, nil
}

// GetFirewallRevision reads one stored revision of a firewall, with its
// rules. One that was never stored, or is older than those kept, answers 404.
func (c *Client) GetFirewallRevision(ctx context.Context, id string, revision int) (*FirewallRevision, error) {
	httpReq, err := c.newRequest(ctx, http.MethodGet, "/api/v1/firewalls/"+id+"/revisions/"+strconv.Itoa(revision), nil)
	if err != nil {
		return nil, err
	}
	var rev FirewallRevision
	if err := c.do(httpReq, &rev); err != nil {
		return nil, err
	}
	return &rev, nil
}

// ListFirewallRevisions lists a summary of each of a firewall's stored
// revisions, newest first. GetFirewallRevision reads the rules of one.
func (c *Client) ListFirewallRevisions(ctx context.Context, id string) ([]*FirewallRevisionSummary, error) {
	httpReq, err := c.newRequest(ctx, http.MethodGet, "/api/v1/firewalls/"+id+"/revisions", nil)
	if err != nil {
		return nil, err
	}
	var out []*FirewallRevisionSummary
	if err := c.do(httpReq, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// RollbackFirewall re-applies an earlier revision's content as a new
// revision, under the rules UpdateFirewall follows.
func (c *Client) RollbackFirewall(ctx context.Context, id string, req RollbackFirewallRequest) (*Firewall, error) {
	httpReq, err := c.newRequest(ctx, http.MethodPost, "/api/v1/firewalls/"+id+"/rollback", req)
	if err != nil {
		return nil, err
	}
	var fw Firewall
	if err := c.do(httpReq, &fw); err != nil {
		return nil, err
	}
	return &fw, nil
}

// TestFirewall says what happens to a request from address on a target the
// firewall's current revision is applied to: the action, and the rule that
// matched if one did, or that the platform's own deny list decided
// (FirewallDecision.Operator).
func (c *Client) TestFirewall(ctx context.Context, id string, req TestFirewallRequest) (*FirewallDecision, error) {
	httpReq, err := c.newRequest(ctx, http.MethodPost, "/api/v1/firewalls/"+id+"/test", req)
	if err != nil {
		return nil, err
	}
	var d FirewallDecision
	if err := c.do(httpReq, &d); err != nil {
		return nil, err
	}
	return &d, nil
}

// AttachAppFirewall attaches a firewall to an app, replacing any it had. It
// returns at once; the app's Firewall reports the revision the edge enforces.
// The returned Findings warn when the firewall denies the caller's own address.
func (c *Client) AttachAppFirewall(ctx context.Context, appID string, req AttachFirewallRequest) (*FirewallRef, error) {
	httpReq, err := c.newRequest(ctx, http.MethodPut, "/api/v1/apps/"+appID+"/firewall", req)
	if err != nil {
		return nil, err
	}
	var ref FirewallRef
	if err := c.do(httpReq, &ref); err != nil {
		return nil, err
	}
	return &ref, nil
}

// DetachAppFirewall takes the app's firewall off it. The edge follows; the
// app's Firewall is nil once it has.
func (c *Client) DetachAppFirewall(ctx context.Context, appID string) error {
	httpReq, err := c.newRequest(ctx, http.MethodDelete, "/api/v1/apps/"+appID+"/firewall", nil)
	if err != nil {
		return err
	}
	return c.do(httpReq, nil)
}

// AttachWebsiteFirewall attaches a firewall to a bucket's website, replacing
// any it had.
func (c *Client) AttachWebsiteFirewall(ctx context.Context, bucketID string, req AttachFirewallRequest) (*FirewallRef, error) {
	httpReq, err := c.newRequest(ctx, http.MethodPut, "/api/v1/buckets/"+bucketID+"/website/firewall", req)
	if err != nil {
		return nil, err
	}
	var ref FirewallRef
	if err := c.do(httpReq, &ref); err != nil {
		return nil, err
	}
	return &ref, nil
}

// DetachWebsiteFirewall takes the website's firewall off it.
func (c *Client) DetachWebsiteFirewall(ctx context.Context, bucketID string) error {
	httpReq, err := c.newRequest(ctx, http.MethodDelete, "/api/v1/buckets/"+bucketID+"/website/firewall", nil)
	if err != nil {
		return err
	}
	return c.do(httpReq, nil)
}

// UpdateAppCommand changes an app's container entrypoint override (command),
// arguments (args), and/or release command. Each is optional: a nil pointer
// leaves the value untouched, a non-nil pointer (including an empty slice)
// replaces it — an empty slice clears the override back to the image defaults
// (or drops the release phase).
func (c *Client) UpdateAppCommand(ctx context.Context, id string, command, args, releaseCommand *[]string) (*App, error) {
	httpReq, err := c.newRequest(ctx, http.MethodPut, "/api/v1/apps/"+id+"/command", UpdateCommandRequest{Command: command, Args: args, ReleaseCommand: releaseCommand})
	if err != nil {
		return nil, err
	}
	var app App
	if err := c.do(httpReq, &app); err != nil {
		return nil, err
	}
	return &app, nil
}

func (c *Client) UpdateAppIdentityAudiences(ctx context.Context, id string, audiences []string) (*App, error) {
	if audiences == nil {
		audiences = []string{}
	}
	httpReq, err := c.newRequest(ctx, http.MethodPut, "/api/v1/apps/"+id+"/identity-audiences", UpdateIdentityAudiencesRequest{Audiences: audiences})
	if err != nil {
		return nil, err
	}
	var app App
	if err := c.do(httpReq, &app); err != nil {
		return nil, err
	}
	return &app, nil
}

// UpdateAppRoutes replaces an app's per-route visibility carve-outs (#501). The
// list is replace-in-full: an empty one clears every carve-out and puts all
// paths back under the app-wide ingress.
func (c *Client) UpdateAppRoutes(ctx context.Context, id string, routes []Route) (*App, error) {
	httpReq, err := c.newRequest(ctx, http.MethodPut, "/api/v1/apps/"+id+"/routes", UpdateRoutesRequest{Routes: routes})
	if err != nil {
		return nil, err
	}
	var app App
	if err := c.do(httpReq, &app); err != nil {
		return nil, err
	}
	return &app, nil
}

// SetAppVolumeMounts replaces an app's mounts with the given set, and the app
// rolls onto it. An empty set removes every mount.
func (c *Client) SetAppVolumeMounts(ctx context.Context, id string, mounts []VolumeMount) (*App, error) {
	if mounts == nil {
		mounts = []VolumeMount{}
	}
	httpReq, err := c.newRequest(ctx, http.MethodPut, "/api/v1/apps/"+id+"/volume-mounts", SetVolumeMountsRequest{VolumeMounts: mounts})
	if err != nil {
		return nil, err
	}
	var app App
	if err := c.do(httpReq, &app); err != nil {
		return nil, err
	}
	return &app, nil
}

// UpdateAppProbes replaces an app's per-probe liveness/readiness/startup
// overrides (#453). nil clears them, reverting every probe to the shared
// HealthCheck* shorthand.
func (c *Client) UpdateAppProbes(ctx context.Context, id string, probes *ProbeOverrides) (*App, error) {
	httpReq, err := c.newRequest(ctx, http.MethodPut, "/api/v1/apps/"+id+"/probes", UpdateProbesRequest{Probes: probes})
	if err != nil {
		return nil, err
	}
	var app App
	if err := c.do(httpReq, &app); err != nil {
		return nil, err
	}
	return &app, nil
}

// RollbackApp returns an app to a previous release. A rollback that would cross
// a release command fails with a 409 APIError (code
// MIGRATION_CONFIRMATION_REQUIRED) until req.ConfirmMigrations is set.
func (c *Client) RollbackApp(ctx context.Context, id string, req RollbackRequest) (*App, error) {
	httpReq, err := c.newRequest(ctx, http.MethodPost, "/api/v1/apps/"+id+"/rollback", req)
	if err != nil {
		return nil, err
	}
	var app App
	if err := c.do(httpReq, &app); err != nil {
		return nil, err
	}
	return &app, nil
}

// GetAppVersion reports what an app is currently running.
func (c *Client) GetAppVersion(ctx context.Context, id string) (*AppVersion, error) {
	httpReq, err := c.newRequest(ctx, http.MethodGet, "/api/v1/apps/"+id+"/version", nil)
	if err != nil {
		return nil, err
	}
	var v AppVersion
	if err := c.do(httpReq, &v); err != nil {
		return nil, err
	}
	return &v, nil
}

// ListAppCVEs reports the vulnerabilities in the image an app is running right
// now. The API resolves the app's live digest and answers against that, so the
// reply carries a State saying whether the list is an authoritative answer:
// an image outside our registry, or one whose digest was never recorded, is
// reported as such rather than as an empty list (#934).
func (c *Client) ListAppCVEs(ctx context.Context, id string) (*AppCVEList, error) {
	httpReq, err := c.newRequest(ctx, http.MethodGet, "/api/v1/apps/"+id+"/cves", nil)
	if err != nil {
		return nil, err
	}
	var out AppCVEList
	if err := c.do(httpReq, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// DeleteApp deletes an app by ID.
func (c *Client) DeleteApp(ctx context.Context, id string) error {
	httpReq, err := c.newRequest(ctx, http.MethodDelete, "/api/v1/apps/"+id, nil)
	if err != nil {
		return err
	}
	return c.do(httpReq, nil)
}

// GetAppLogs retrieves logs for an app: its own lines and its request lines
// merged by time. If req.Follow is true, the returned ReadCloser streams logs
// until closed.
func (c *Client) GetAppLogs(ctx context.Context, id string, req LogsQuery) (io.ReadCloser, error) {
	return c.readLogs(ctx, "/api/v1/apps/"+id+"/logs", req)
}

// GetReleaseLogs reads what a deploy's release command printed, from the log
// store, over the window since the deploy started.
func (c *Client) GetReleaseLogs(ctx context.Context, dep *Deployment) (string, error) {
	body, err := c.GetAppLogs(ctx, dep.AppID, LogsQuery{Source: "release", Deployment: dep.ID, Since: dep.StartedAt, Tail: 5000})
	if err != nil {
		return "", err
	}
	defer body.Close()
	out, err := io.ReadAll(body)
	return string(out), err
}

// GetWebsiteLogs retrieves a website's request lines, under the bucket's
// read (ADR-300 §7). req.Source, Prefix and Pod do not apply and are refused
// by the API.
func (c *Client) GetWebsiteLogs(ctx context.Context, bucketID string, req LogsQuery) (io.ReadCloser, error) {
	return c.readLogs(ctx, "/api/v1/buckets/"+bucketID+"/website/logs", req)
}

// readLogs is one log read, history or follow, as a stream of lines.
func (c *Client) readLogs(ctx context.Context, path string, req LogsQuery) (io.ReadCloser, error) {
	path += encodeQuery(req)

	httpReq, err := c.newRequest(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}

	resp, err := c.HTTPClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("executing request: %w", err)
	}

	if resp.StatusCode >= 400 {
		defer resp.Body.Close()
		apiErr := &APIError{StatusCode: resp.StatusCode}
		if err := json.NewDecoder(resp.Body).Decode(apiErr); err != nil {
			return nil, &APIError{StatusCode: resp.StatusCode, Message: fmt.Sprintf("HTTP %d", resp.StatusCode)}
		}
		return nil, apiErr
	}

	return resp.Body, nil
}

// CreatePostgres creates a new instance in a project.
func (c *Client) CreatePostgres(ctx context.Context, projectID string, req CreatePostgresRequest) (*Postgres, error) {
	httpReq, err := c.newRequest(ctx, http.MethodPost, "/api/v1/projects/"+projectID+"/postgres", req)
	if err != nil {
		return nil, err
	}
	var db Postgres
	if err := c.do(httpReq, &db); err != nil {
		return nil, err
	}
	return &db, nil
}

// GetPostgres retrieves an instance by ID.
func (c *Client) GetPostgres(ctx context.Context, id string) (*Postgres, error) {
	httpReq, err := c.newRequest(ctx, http.MethodGet, "/api/v1/postgres/"+id, nil)
	if err != nil {
		return nil, err
	}
	var db Postgres
	if err := c.do(httpReq, &db); err != nil {
		return nil, err
	}
	return &db, nil
}

// GetPostgresConnection retrieves an instance's live connection info (incl. the
// real CNPG password) for the `instance connect` tunnel path.
func (c *Client) GetPostgresConnection(ctx context.Context, id string) (*PostgresConnection, error) {
	return c.databaseConnection(ctx, id, PostgresConnectionQuery{})
}

func (c *Client) GetPostgresDatabaseConnection(ctx context.Context, id string, q PostgresConnectionQuery) (*PostgresConnection, error) {
	return c.databaseConnection(ctx, id, q)
}

// GetReadOnlyPostgresConnection asks for a credential that cannot write.
// Refused rather than downgraded on an instance
// that cannot mint one, so a caller never gets a writable credential it did not
// ask for.
func (c *Client) GetReadOnlyPostgresConnection(ctx context.Context, id string) (*PostgresConnection, error) {
	return c.databaseConnection(ctx, id, PostgresConnectionQuery{ReadOnly: true})
}

func (c *Client) databaseConnection(ctx context.Context, id string, q PostgresConnectionQuery) (*PostgresConnection, error) {
	path := "/api/v1/postgres/" + id + "/connection" + encodeQuery(q)
	httpReq, err := c.newRequest(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}
	var conn PostgresConnection
	if err := c.do(httpReq, &conn); err != nil {
		return nil, err
	}
	return &conn, nil
}

func (c *Client) ListPostgresDatabases(ctx context.Context, instanceID string) ([]PostgresDatabase, error) {
	httpReq, err := c.newRequest(ctx, http.MethodGet, "/api/v1/postgres/"+instanceID+"/databases", nil)
	if err != nil {
		return nil, err
	}
	var out []PostgresDatabase
	if err := c.do(httpReq, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (c *Client) GetPostgresDatabase(ctx context.Context, instanceID, name string) (*PostgresDatabase, error) {
	httpReq, err := c.newRequest(ctx, http.MethodGet, "/api/v1/postgres/"+instanceID+"/databases/"+url.PathEscape(name), nil)
	if err != nil {
		return nil, err
	}
	var out PostgresDatabase
	if err := c.do(httpReq, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) CreatePostgresDatabase(ctx context.Context, instanceID string, req CreatePostgresDatabaseRequest) (*PostgresDatabase, error) {
	httpReq, err := c.newRequest(ctx, http.MethodPost, "/api/v1/postgres/"+instanceID+"/databases", req)
	if err != nil {
		return nil, err
	}
	var out PostgresDatabase
	if err := c.do(httpReq, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) DeletePostgresDatabase(ctx context.Context, instanceID, name string) (*PostgresDatabase, error) {
	httpReq, err := c.newRequest(ctx, http.MethodDelete, "/api/v1/postgres/"+instanceID+"/databases/"+url.PathEscape(name), nil)
	if err != nil {
		return nil, err
	}
	var out PostgresDatabase
	if err := c.do(httpReq, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// PostgresAuditLog reads what people ran through an instance's tunnels, newest
// first. `since` and `until` take a duration ago ("24h") or an RFC3339
// timestamp; both may be empty for the last day.
//
// Reads only as far back as the platform's log store keeps, which is where the
// instance writes these records — the control plane records that a session
// happened, never what was said inside it.
func (c *Client) PostgresAuditLog(ctx context.Context, id, since, until string, limit int) ([]PostgresAuditEntry, error) {
	path := "/api/v1/postgres/" + id + "/audit" + encodeQuery(PostgresAuditQuery{Since: since, Until: until, Limit: limit})
	httpReq, err := c.newRequest(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}
	var out []PostgresAuditEntry
	if err := c.do(httpReq, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// RotatePostgresPassword issues the instance a new password
// (fogpipe/cloud-workspace#297). The platform writes it where Postgres reads
// it, waits for the role to carry it, rewrites the owner secret and
// re-renders every app in the project onto it before answering, so by the time
// this returns the old password authenticates no new connection. The answer is
// the instance, not the credential: nothing hands a password out but an
// explicit read, GetPostgresConnection.
func (c *Client) RotatePostgresPassword(ctx context.Context, id string) (*Postgres, error) {
	httpReq, err := c.newRequest(ctx, http.MethodPost, "/api/v1/postgres/"+id+"/rotate-password", nil)
	if err != nil {
		return nil, err
	}
	var db Postgres
	if err := c.do(httpReq, &db); err != nil {
		return nil, err
	}
	return &db, nil
}

// DialTunnel opens the server-side db-connect tunnel (ADR-045): a WebSocket
// carrying raw Postgres wire-protocol bytes, relayed by the API to the
// instance's primary. No Kubernetes credential is involved — this rides
// the same Authorization header as every other API call. Call once per local
// TCP connection to relay (so e.g. `pg_dump -j N` gets N independent tunnels).
func (c *Client) DialTunnel(ctx context.Context, databaseID string) (*websocket.Conn, error) {
	return c.dialTunnel(ctx, databaseID, false)
}

// DialReplicaTunnel is DialTunnel against the instance's REPLICA instead of
// the primary.
//
// Writes are refused there by Postgres itself, and READS CAN BE STALE:
// replication is asynchronous, so a row committed on the primary a moment ago
// may not have arrived, and a read-your-own-write can miss. It is for a session
// that looks at production without adding load to the instance serving writes.
//
// Orthogonal to a read-only CREDENTIAL (GetReadOnlyPostgresConnection), which
// bounds what a session may DO and still answers from the primary, so it is
// strongly consistent. The two compose: a read-only credential on the replica
// is the cheapest safe way to look (fogpipe/cloud-workspace#300).
func (c *Client) DialReplicaTunnel(ctx context.Context, databaseID string) (*websocket.Conn, error) {
	return c.dialTunnel(ctx, databaseID, true)
}

func (c *Client) dialTunnel(ctx context.Context, databaseID string, replica bool) (*websocket.Conn, error) {
	wsURL := strings.Replace(strings.Replace(c.BaseURL, "https://", "wss://", 1), "http://", "ws://", 1)
	wsURL += "/api/v1/postgres/" + databaseID + "/tunnel" + encodeQuery(PostgresTunnelQuery{Replica: replica})

	header := http.Header{}
	if c.APIKey != "" {
		header.Set("Authorization", "Bearer "+c.APIKey)
	}
	c.identify(header)
	ws, resp, err := websocket.DefaultDialer.DialContext(ctx, wsURL, header)
	if err != nil {
		if resp != nil {
			defer resp.Body.Close()
			apiErr := &APIError{StatusCode: resp.StatusCode}
			if jerr := json.NewDecoder(resp.Body).Decode(apiErr); jerr != nil {
				return nil, &APIError{StatusCode: resp.StatusCode, Message: fmt.Sprintf("HTTP %d", resp.StatusCode)}
			}
			return nil, apiErr
		}
		return nil, fmt.Errorf("dial tunnel: %w", err)
	}
	return ws, nil
}

// DialAppExec opens a session that runs command in one of an app's running
// containers, streamed over the API (fogpipe/cloud-workspace#317). A WebSocket
// for the reason the db tunnel is one: it rides the same Authorization header
// as every other call, with no kubeconfig anywhere — a tenant has no access to
// the cluster, so inspecting your own app goes through the API.
//
// Each argv element travels as its own `cmd` parameter, so nothing is split or
// quoted on the way and an argument containing a space or a `$(…)` reaches the
// container as bytes. An empty container takes the pod's first, as kubectl
// does.
func (c *Client) DialAppExec(ctx context.Context, appID string, command []string, container string, tty bool) (*websocket.Conn, error) {
	wsURL := strings.Replace(strings.Replace(c.BaseURL, "https://", "wss://", 1), "http://", "ws://", 1)
	wsURL += "/api/v1/apps/" + appID + "/exec" + encodeQuery(ExecQuery{Cmd: command, Container: container, TTY: tty})

	header := http.Header{}
	if c.APIKey != "" {
		header.Set("Authorization", "Bearer "+c.APIKey)
	}
	c.identify(header)
	ws, resp, err := websocket.DefaultDialer.DialContext(ctx, wsURL, header)
	if err != nil {
		if resp != nil {
			defer resp.Body.Close()
			apiErr := &APIError{StatusCode: resp.StatusCode}
			if jerr := json.NewDecoder(resp.Body).Decode(apiErr); jerr != nil {
				return nil, &APIError{StatusCode: resp.StatusCode, Message: fmt.Sprintf("HTTP %d", resp.StatusCode)}
			}
			return nil, apiErr
		}
		return nil, fmt.Errorf("dial app exec: %w", err)
	}
	return ws, nil
}

// UpdatePostgres reconciles an instance's spec (cpu/memory/storage/version/pooler).
// The instance count is the platform's (ADR-136), reported and never set.
func (c *Client) UpdatePostgres(ctx context.Context, id string, req UpdatePostgresRequest) (*Postgres, error) {
	httpReq, err := c.newRequest(ctx, http.MethodPatch, "/api/v1/postgres/"+id, req)
	if err != nil {
		return nil, err
	}
	var db Postgres
	if err := c.do(httpReq, &db); err != nil {
		return nil, err
	}
	return &db, nil
}

// ListPostgres lists all instances in a project.
func (c *Client) ListPostgres(ctx context.Context, projectID string) ([]*Postgres, error) {
	httpReq, err := c.newRequest(ctx, http.MethodGet, "/api/v1/projects/"+projectID+"/postgres", nil)
	if err != nil {
		return nil, err
	}
	var dbs []*Postgres
	if err := c.do(httpReq, &dbs); err != nil {
		return nil, err
	}
	return dbs, nil
}

// DeletePostgres accepts an instance's deletion and returns it in `deleting`.
//
// The teardown continues server-side after this returns: every instance is
// given its time to stop before the instance's backup archive is reclaimed,
// which is bounded by the instance and not by any timeout this client could
// set. The instance is already gone from every list and refuses writes;
// GetPostgres answers until the teardown has finished. Until then a create
// under the same name is refused with a 409 whose code is
// INSTANCE_TEARING_DOWN.
func (c *Client) DeletePostgres(ctx context.Context, id string) (*Postgres, error) {
	httpReq, err := c.newRequest(ctx, http.MethodDelete, "/api/v1/postgres/"+id, nil)
	if err != nil {
		return nil, err
	}
	var db Postgres
	if err := c.do(httpReq, &db); err != nil {
		return nil, err
	}
	return &db, nil
}

// CreateBucket provisions a managed object-storage bucket in a project (ADR-039).
// The response carries the one-time secret access key.
func (c *Client) CreateBucket(ctx context.Context, projectID string, req CreateBucketRequest) (*Bucket, error) {
	httpReq, err := c.newRequest(ctx, http.MethodPost, "/api/v1/projects/"+projectID+"/buckets", req)
	if err != nil {
		return nil, err
	}
	var b Bucket
	if err := c.do(httpReq, &b); err != nil {
		return nil, err
	}
	return &b, nil
}

// ListBuckets lists all buckets in a project.
func (c *Client) ListBuckets(ctx context.Context, projectID string) ([]*Bucket, error) {
	httpReq, err := c.newRequest(ctx, http.MethodGet, "/api/v1/projects/"+projectID+"/buckets", nil)
	if err != nil {
		return nil, err
	}
	var buckets []*Bucket
	if err := c.do(httpReq, &buckets); err != nil {
		return nil, err
	}
	return buckets, nil
}

// GetBucket retrieves a bucket by ID.
func (c *Client) GetBucket(ctx context.Context, id string) (*Bucket, error) {
	httpReq, err := c.newRequest(ctx, http.MethodGet, "/api/v1/buckets/"+id, nil)
	if err != nil {
		return nil, err
	}
	var b Bucket
	if err := c.do(httpReq, &b); err != nil {
		return nil, err
	}
	return &b, nil
}

// DeleteBucket deletes a bucket by ID. A non-empty bucket returns a 409 APIError.
func (c *Client) DeleteBucket(ctx context.Context, id string) error {
	httpReq, err := c.newRequest(ctx, http.MethodDelete, "/api/v1/buckets/"+id, nil)
	if err != nil {
		return err
	}
	return c.do(httpReq, nil)
}

// GetBucketCredentials returns a bucket's S3 connection details. The secret is
// only present when a fresh key was minted.
func (c *Client) GetBucketCredentials(ctx context.Context, id string) (*BucketCredentials, error) {
	httpReq, err := c.newRequest(ctx, http.MethodGet, "/api/v1/buckets/"+id+"/credentials", nil)
	if err != nil {
		return nil, err
	}
	var creds BucketCredentials
	if err := c.do(httpReq, &creds); err != nil {
		return nil, err
	}
	return &creds, nil
}

// GetS3Credentials reads the caller's own object-store credential: the one key
// the store holds for the identity, carrying per bucket what its bindings
// grant. This — not CreateBucketKey — is how a client
// reaches the S3 plane: a scoped key is a durable credential handed to someone
// else, and creating one is bucket administration.
func (c *Client) GetS3Credentials(ctx context.Context) (*S3Credentials, error) {
	httpReq, err := c.newRequest(ctx, http.MethodGet, "/api/v1/auth/credentials/s3", nil)
	if err != nil {
		return nil, err
	}
	var creds S3Credentials
	if err := c.do(httpReq, &creds); err != nil {
		return nil, err
	}
	return &creds, nil
}

// ListBucketLifecycleRules lists a bucket's object-expiry rules (#498).
func (c *Client) ListBucketLifecycleRules(ctx context.Context, id string) ([]*BucketLifecycleRule, error) {
	httpReq, err := c.newRequest(ctx, http.MethodGet, "/api/v1/buckets/"+id+"/lifecycle", nil)
	if err != nil {
		return nil, err
	}
	var rules []*BucketLifecycleRule
	if err := c.do(httpReq, &rules); err != nil {
		return nil, err
	}
	return rules, nil
}

// SetBucketLifecycleRule upserts the expiry rule for one prefix, leaving every
// other prefix's rule alone.
func (c *Client) SetBucketLifecycleRule(ctx context.Context, id string, req SetBucketLifecycleRuleRequest) (*BucketLifecycleRule, error) {
	httpReq, err := c.newRequest(ctx, http.MethodPut, "/api/v1/buckets/"+id+"/lifecycle", req)
	if err != nil {
		return nil, err
	}
	var rule BucketLifecycleRule
	if err := c.do(httpReq, &rule); err != nil {
		return nil, err
	}
	return &rule, nil
}

// DeleteBucketLifecycleRule removes the rule for one prefix (the empty prefix is
// the whole-bucket rule). Dropping every rule is ClearBucketLifecycleRules.
func (c *Client) DeleteBucketLifecycleRule(ctx context.Context, id, prefix string) error {
	httpReq, err := c.newRequest(ctx, http.MethodDelete, "/api/v1/buckets/"+id+"/lifecycle"+encodeQuery(BucketLifecycleRuleQuery{Prefix: &prefix}), nil)
	if err != nil {
		return err
	}
	return c.do(httpReq, nil)
}

// ClearBucketLifecycleRules removes every expiry rule on a bucket; nothing on it
// expires afterwards.
func (c *Client) ClearBucketLifecycleRules(ctx context.Context, id string) error {
	httpReq, err := c.newRequest(ctx, http.MethodDelete, "/api/v1/buckets/"+id+"/lifecycle?all=true", nil)
	if err != nil {
		return err
	}
	return c.do(httpReq, nil)
}

// ListBucketCORSRules lists a bucket's cross-origin rules (#887). The platform's
// own console rule is not among them — it is applied to every bucket and is not
// the tenant's to see or remove.
func (c *Client) ListBucketCORSRules(ctx context.Context, id string) ([]*BucketCORSRule, error) {
	httpReq, err := c.newRequest(ctx, http.MethodGet, "/api/v1/buckets/"+id+"/cors", nil)
	if err != nil {
		return nil, err
	}
	var rules []*BucketCORSRule
	if err := c.do(httpReq, &rules); err != nil {
		return nil, err
	}
	return rules, nil
}

// SetBucketCORSRules replaces a bucket's whole CORS configuration and returns
// what was written.
func (c *Client) SetBucketCORSRules(ctx context.Context, id string, req SetBucketCORSRequest) ([]*BucketCORSRule, error) {
	httpReq, err := c.newRequest(ctx, http.MethodPut, "/api/v1/buckets/"+id+"/cors", req)
	if err != nil {
		return nil, err
	}
	var rules []*BucketCORSRule
	if err := c.do(httpReq, &rules); err != nil {
		return nil, err
	}
	return rules, nil
}

// ClearBucketCORSRules removes every rule; no browser origin reaches the bucket
// afterwards.
func (c *Client) ClearBucketCORSRules(ctx context.Context, id string) error {
	httpReq, err := c.newRequest(ctx, http.MethodDelete, "/api/v1/buckets/"+id+"/cors", nil)
	if err != nil {
		return err
	}
	return c.do(httpReq, nil)
}

// SetBucketPublicRead decides whether a bucket's objects can be read without a
// signature (ADR-161). Clearing it clears the website conventions with it.
func (c *Client) SetBucketPublicRead(ctx context.Context, id string, public bool) (*Bucket, error) {
	httpReq, err := c.newRequest(ctx, http.MethodPut, "/api/v1/buckets/"+id+"/public-read",
		SetBucketPublicReadRequest{PublicRead: public})
	if err != nil {
		return nil, err
	}
	var b Bucket
	if err := c.do(httpReq, &b); err != nil {
		return nil, err
	}
	return &b, nil
}

// SetBucketWebsite toggles a bucket's static-website conventions (#342).
// Enabling makes the bucket publicly readable if it is not already, and it is
// then served at the returned URL.
func (c *Client) SetBucketWebsite(ctx context.Context, id string, req SetBucketWebsiteRequest) (*Bucket, error) {
	httpReq, err := c.newRequest(ctx, http.MethodPut, "/api/v1/buckets/"+id+"/website", req)
	if err != nil {
		return nil, err
	}
	var b Bucket
	if err := c.do(httpReq, &b); err != nil {
		return nil, err
	}
	return &b, nil
}

// PublishWebsiteVersion atomically flips a website bucket to serve an
// already-uploaded version v<version>/ (#439). The same call with a retained
// prior version is a rollback. Upload the build to the version prefix first.
func (c *Client) PublishWebsiteVersion(ctx context.Context, id string, version int) (*Bucket, error) {
	httpReq, err := c.newRequest(ctx, http.MethodPost, "/api/v1/buckets/"+id+"/website/publish", PublishBucketWebsiteRequest{Version: version})
	if err != nil {
		return nil, err
	}
	var b Bucket
	if err := c.do(httpReq, &b); err != nil {
		return nil, err
	}
	return &b, nil
}

// ListWebsiteVersions returns the versions of a site that were published,
// newest first (#476) — what it can be rolled back to. This is not the set of
// v<N>/ prefixes in the bucket: a deploy whose publish failed leaves one behind
// that was never served, and promoting it would put a never-live build into
// production.
func (c *Client) ListWebsiteVersions(ctx context.Context, id string) ([]*WebsiteVersion, error) {
	httpReq, err := c.newRequest(ctx, http.MethodGet, "/api/v1/buckets/"+id+"/website/versions", nil)
	if err != nil {
		return nil, err
	}
	var versions []*WebsiteVersion
	if err := c.do(httpReq, &versions); err != nil {
		return nil, err
	}
	return versions, nil
}

// SetBucketURLSlug sets (or clears, with "") a bucket website's vanity host
// label; the site moves to <slug>.web.<platform domain>.
func (c *Client) SetBucketURLSlug(ctx context.Context, id, slug string) (*Bucket, error) {
	httpReq, err := c.newRequest(ctx, http.MethodPut, "/api/v1/buckets/"+id+"/url-slug", SetBucketURLSlugRequest{URLSlug: slug})
	if err != nil {
		return nil, err
	}
	var b Bucket
	if err := c.do(httpReq, &b); err != nil {
		return nil, err
	}
	return &b, nil
}

// CreateBucketKey mints a scoped S3 access key for a bucket. The response carries
// the one-time secret access key.
func (c *Client) CreateBucketKey(ctx context.Context, bucketID string, req CreateBucketKeyRequest) (*BucketKey, error) {
	httpReq, err := c.newRequest(ctx, http.MethodPost, "/api/v1/buckets/"+bucketID+"/keys", req)
	if err != nil {
		return nil, err
	}
	var k BucketKey
	if err := c.do(httpReq, &k); err != nil {
		return nil, err
	}
	return &k, nil
}

// ListBucketKeys lists a bucket's scoped keys (never the secret).
func (c *Client) ListBucketKeys(ctx context.Context, bucketID string) ([]*BucketKey, error) {
	httpReq, err := c.newRequest(ctx, http.MethodGet, "/api/v1/buckets/"+bucketID+"/keys", nil)
	if err != nil {
		return nil, err
	}
	var keys []*BucketKey
	if err := c.do(httpReq, &keys); err != nil {
		return nil, err
	}
	return keys, nil
}

// DeleteBucketKey revokes a scoped access key.
func (c *Client) DeleteBucketKey(ctx context.Context, bucketID, accessKeyID string) error {
	httpReq, err := c.newRequest(ctx, http.MethodDelete, "/api/v1/buckets/"+bucketID+"/keys/"+accessKeyID, nil)
	if err != nil {
		return err
	}
	return c.do(httpReq, nil)
}

// UpdateBucketKeyPermissions changes a scoped key's read/write/owner grants.
func (c *Client) UpdateBucketKeyPermissions(ctx context.Context, bucketID, accessKeyID string, req UpdateBucketKeyPermissionsRequest) (*BucketKey, error) {
	httpReq, err := c.newRequest(ctx, http.MethodPatch, "/api/v1/buckets/"+bucketID+"/keys/"+accessKeyID, req)
	if err != nil {
		return nil, err
	}
	var k BucketKey
	if err := c.do(httpReq, &k); err != nil {
		return nil, err
	}
	return &k, nil
}

// ListBucketObjects lists a bucket's objects under prefix, grouping folders at
// "/" (in-browser object browser, #268). An empty prefix lists the root.
func (c *Client) ListBucketObjects(ctx context.Context, bucketID, prefix string) (*ObjectListing, error) {
	path := "/api/v1/buckets/" + bucketID + "/objects" + encodeQuery(BucketObjectsQuery{Prefix: prefix, Delimiter: "/"})
	httpReq, err := c.newRequest(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}
	var listing ObjectListing
	if err := c.do(httpReq, &listing); err != nil {
		return nil, err
	}
	return &listing, nil
}

// PresignBucketObject mints a presigned S3 URL for a GET (download) or PUT
// (upload) so the browser transfers bytes straight to the object store (#268).
func (c *Client) PresignBucketObject(ctx context.Context, bucketID string, req PresignObjectRequest) (*PresignResponse, error) {
	httpReq, err := c.newRequest(ctx, http.MethodPost, "/api/v1/buckets/"+bucketID+"/objects/presign", req)
	if err != nil {
		return nil, err
	}
	var res PresignResponse
	if err := c.do(httpReq, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// DeleteBucketObject deletes a single object from a bucket (#268).
func (c *Client) DeleteBucketObject(ctx context.Context, bucketID, key string) error {
	httpReq, err := c.newRequest(ctx, http.MethodDelete, "/api/v1/buckets/"+bucketID+"/objects"+encodeQuery(BucketObjectQuery{Key: key}), nil)
	if err != nil {
		return err
	}
	return c.do(httpReq, nil)
}

// ListBackups lists all backups for an instance.
func (c *Client) ListBackups(ctx context.Context, dbID string) ([]PostgresBackup, error) {
	httpReq, err := c.newRequest(ctx, http.MethodGet, "/api/v1/postgres/"+dbID+"/backups", nil)
	if err != nil {
		return nil, err
	}
	var backups []PostgresBackup
	if err := c.do(httpReq, &backups); err != nil {
		return nil, err
	}
	return backups, nil
}

// CreateBackup triggers a manual backup for an instance.
func (c *Client) CreateBackup(ctx context.Context, dbID string) (*PostgresBackup, error) {
	httpReq, err := c.newRequest(ctx, http.MethodPost, "/api/v1/postgres/"+dbID+"/backups", nil)
	if err != nil {
		return nil, err
	}
	var backup PostgresBackup
	if err := c.do(httpReq, &backup); err != nil {
		return nil, err
	}
	return &backup, nil
}

// DeleteBackup removes a single managed backup (its Backup CR + object-store
// artifact). The API refuses to delete the backup anchoring the recovery window.
func (c *Client) DeleteBackup(ctx context.Context, dbID, name string) error {
	httpReq, err := c.newRequest(ctx, http.MethodDelete, "/api/v1/postgres/"+dbID+"/backups/"+name, nil)
	if err != nil {
		return err
	}
	return c.do(httpReq, nil)
}

// GetBackupConfig retrieves the backup configuration for an instance.
func (c *Client) GetBackupConfig(ctx context.Context, dbID string) (*BackupConfig, error) {
	httpReq, err := c.newRequest(ctx, http.MethodGet, "/api/v1/postgres/"+dbID+"/backup-config", nil)
	if err != nil {
		return nil, err
	}
	var config BackupConfig
	if err := c.do(httpReq, &config); err != nil {
		return nil, err
	}
	return &config, nil
}

// UpdateBackupConfig changes the backup configuration of an instance; a field
// left nil in req keeps its value.
func (c *Client) UpdateBackupConfig(ctx context.Context, dbID string, req UpdateBackupConfigRequest) error {
	httpReq, err := c.newRequest(ctx, http.MethodPatch, "/api/v1/postgres/"+dbID+"/backup-config", req)
	if err != nil {
		return err
	}
	return c.do(httpReq, nil)
}

// GetBackupDestination retrieves an instance's external (BYOB) backup destination.
func (c *Client) GetBackupDestination(ctx context.Context, dbID string) (*BackupDestination, error) {
	httpReq, err := c.newRequest(ctx, http.MethodGet, "/api/v1/postgres/"+dbID+"/backup-destination", nil)
	if err != nil {
		return nil, err
	}
	var dest BackupDestination
	if err := c.do(httpReq, &dest); err != nil {
		return nil, err
	}
	return &dest, nil
}

// SetBackupDestination configures (or replaces) an instance's external backup
// destination — the customer's own bucket, keyless.
func (c *Client) SetBackupDestination(ctx context.Context, dbID string, req SetBackupDestinationRequest) (*BackupDestination, error) {
	httpReq, err := c.newRequest(ctx, http.MethodPut, "/api/v1/postgres/"+dbID+"/backup-destination", req)
	if err != nil {
		return nil, err
	}
	var out BackupDestination
	if err := c.do(httpReq, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// DeleteBackupDestination removes an instance's external backup destination.
func (c *Client) DeleteBackupDestination(ctx context.Context, dbID string) error {
	httpReq, err := c.newRequest(ctx, http.MethodDelete, "/api/v1/postgres/"+dbID+"/backup-destination", nil)
	if err != nil {
		return err
	}
	return c.do(httpReq, nil)
}

// RunBackupDestination starts an on-demand external backup (pg_dump → the
// customer bucket). The backup runs asynchronously as a k8s Job.
func (c *Client) RunBackupDestination(ctx context.Context, dbID string) (*BackupDestinationRun, error) {
	httpReq, err := c.newRequest(ctx, http.MethodPost, "/api/v1/postgres/"+dbID+"/backup-destination/sync", nil)
	if err != nil {
		return nil, err
	}
	var run BackupDestinationRun
	if err := c.do(httpReq, &run); err != nil {
		return nil, err
	}
	return &run, nil
}

// RestoreBackupDestination restores one database of an instance from a dump in
// the customer bucket (pg_restore). database names it, empty meaning the
// instance's only one; object names the dump, empty restoring that database's
// latest.
func (c *Client) RestoreBackupDestination(ctx context.Context, dbID, database, object string) (*BackupDestinationRun, error) {
	httpReq, err := c.newRequest(ctx, http.MethodPost, "/api/v1/postgres/"+dbID+"/backup-destination/restore", map[string]string{"database": database, "object": object})
	if err != nil {
		return nil, err
	}
	var run BackupDestinationRun
	if err := c.do(httpReq, &run); err != nil {
		return nil, err
	}
	return &run, nil
}

// ListPostgresSubscriptions lists a managed instance's subscriptions to
// external sources, each carrying the health its own catalog reports (ADR-172).
func (c *Client) ListDatabaseSubscriptions(ctx context.Context, dbID string) ([]DatabaseSubscription, error) {
	httpReq, err := c.newRequest(ctx, http.MethodGet, "/api/v1/postgres/"+dbID+"/subscriptions", nil)
	if err != nil {
		return nil, err
	}
	var subs []DatabaseSubscription
	if err := c.do(httpReq, &subs); err != nil {
		return nil, err
	}
	return subs, nil
}

// GetPostgresSubscription reads one subscription and its health.
func (c *Client) GetDatabaseSubscription(ctx context.Context, dbID, name string) (*DatabaseSubscription, error) {
	httpReq, err := c.newRequest(ctx, http.MethodGet, "/api/v1/postgres/"+dbID+"/subscriptions/"+name, nil)
	if err != nil {
		return nil, err
	}
	var sub DatabaseSubscription
	if err := c.do(httpReq, &sub); err != nil {
		return nil, err
	}
	return &sub, nil
}

// CreatePostgresSubscription declares a subscription. The source password
// travels on this request and nowhere else; no read returns it.
func (c *Client) CreateDatabaseSubscription(ctx context.Context, dbID string, req CreateDatabaseSubscriptionRequest) (*DatabaseSubscription, error) {
	httpReq, err := c.newRequest(ctx, http.MethodPost, "/api/v1/postgres/"+dbID+"/subscriptions", req)
	if err != nil {
		return nil, err
	}
	var sub DatabaseSubscription
	if err := c.do(httpReq, &sub); err != nil {
		return nil, err
	}
	return &sub, nil
}

// DeletePostgresSubscription drops a subscription in Postgres and removes what
// the platform emitted for it. The replication slot on the SOURCE is the
// tenant's to account for: dropping a subscription the source cannot be reached
// from leaves the slot behind, retaining WAL there forever.
func (c *Client) DeleteDatabaseSubscription(ctx context.Context, dbID, name string) error {
	httpReq, err := c.newRequest(ctx, http.MethodDelete, "/api/v1/postgres/"+dbID+"/subscriptions/"+name, nil)
	if err != nil {
		return err
	}
	return c.do(httpReq, nil)
}

// RestorePostgres restores an instance from a backup.
func (c *Client) RestorePostgres(ctx context.Context, dbID string, req RestoreRequest) (*Postgres, error) {
	httpReq, err := c.newRequest(ctx, http.MethodPost, "/api/v1/postgres/"+dbID+"/restore", req)
	if err != nil {
		return nil, err
	}
	var db Postgres
	if err := c.do(httpReq, &db); err != nil {
		return nil, err
	}
	return &db, nil
}

// AddDomain adds a custom domain to an app. mode selects the attachment behavior
// (ADR-044); an empty mode defaults to "verified".
func (c *Client) AddDomain(ctx context.Context, appID, domain, mode string) (*Domain, error) {
	httpReq, err := c.newRequest(ctx, http.MethodPost, "/api/v1/apps/"+appID+"/domains", DomainRequest{Domain: domain, Mode: mode})
	if err != nil {
		return nil, err
	}
	var d Domain
	if err := c.do(httpReq, &d); err != nil {
		return nil, err
	}
	return &d, nil
}

// ListDomains lists all custom domains for an app.
func (c *Client) ListDomains(ctx context.Context, appID string) ([]*Domain, error) {
	httpReq, err := c.newRequest(ctx, http.MethodGet, "/api/v1/apps/"+appID+"/domains", nil)
	if err != nil {
		return nil, err
	}
	var domains []*Domain
	if err := c.do(httpReq, &domains); err != nil {
		return nil, err
	}
	return domains, nil
}

// VerifyDomain re-checks TXT ownership + DNS pointing for a custom domain and
// returns the full verification breakdown plus the records still needed.
func (c *Client) VerifyDomain(ctx context.Context, appID string, domain string) (*DomainVerification, error) {
	httpReq, err := c.newRequest(ctx, http.MethodPost, "/api/v1/apps/"+appID+"/domains/"+domain+"/verify", nil)
	if err != nil {
		return nil, err
	}
	var v DomainVerification
	if err := c.do(httpReq, &v); err != nil {
		return nil, err
	}
	return &v, nil
}

// SetDomainRoutes replaces a domain's path->app route table (#581, ADR-060),
// fanning one hostname out to several apps by path prefix. Replace-in-full: an
// empty list clears the fan-out.
func (c *Client) SetDomainRoutes(ctx context.Context, appID, domain string, routes []DomainRoute) (*Domain, error) {
	if routes == nil {
		routes = []DomainRoute{}
	}
	httpReq, err := c.newRequest(ctx, http.MethodPut, "/api/v1/apps/"+appID+"/domains/"+domain+"/routes", SetDomainRoutesRequest{Routes: routes})
	if err != nil {
		return nil, err
	}
	var d Domain
	if err := c.do(httpReq, &d); err != nil {
		return nil, err
	}
	return &d, nil
}

// RemoveDomain removes a custom domain from an app.
// AddBucketDomain claims a custom domain for a website bucket (#342).
func (c *Client) AddBucketDomain(ctx context.Context, bucketID, domain string) (*Domain, error) {
	httpReq, err := c.newRequest(ctx, http.MethodPost, "/api/v1/buckets/"+bucketID+"/domains", DomainRequest{Domain: domain})
	if err != nil {
		return nil, err
	}
	var d Domain
	if err := c.do(httpReq, &d); err != nil {
		return nil, err
	}
	return &d, nil
}

// ListBucketDomains lists a website bucket's custom domains.
func (c *Client) ListBucketDomains(ctx context.Context, bucketID string) ([]*Domain, error) {
	httpReq, err := c.newRequest(ctx, http.MethodGet, "/api/v1/buckets/"+bucketID+"/domains", nil)
	if err != nil {
		return nil, err
	}
	var domains []*Domain
	if err := c.do(httpReq, &domains); err != nil {
		return nil, err
	}
	return domains, nil
}

// VerifyBucketDomain re-checks a website bucket domain's ownership/pointing/cert.
func (c *Client) VerifyBucketDomain(ctx context.Context, bucketID, domain string) (*DomainVerification, error) {
	httpReq, err := c.newRequest(ctx, http.MethodPost, "/api/v1/buckets/"+bucketID+"/domains/"+domain+"/verify", nil)
	if err != nil {
		return nil, err
	}
	var vr DomainVerification
	if err := c.do(httpReq, &vr); err != nil {
		return nil, err
	}
	return &vr, nil
}

// RemoveBucketDomain removes a custom domain from a website bucket.
func (c *Client) RemoveBucketDomain(ctx context.Context, bucketID, domain string) error {
	httpReq, err := c.newRequest(ctx, http.MethodDelete, "/api/v1/buckets/"+bucketID+"/domains/"+domain, nil)
	if err != nil {
		return err
	}
	return c.do(httpReq, nil)
}

func (c *Client) RemoveDomain(ctx context.Context, appID string, domain string) error {
	httpReq, err := c.newRequest(ctx, http.MethodDelete, "/api/v1/apps/"+appID+"/domains/"+domain, nil)
	if err != nil {
		return err
	}
	return c.do(httpReq, nil)
}

// UpdateConfig applies one change to an app's env: every entry it sets and
// every key it removes are written together and the app rolls onto them once,
// so a pod never starts on part of the change. A reference hands the app's
// identity the resource behind its secret; the platform writes that grant when
// the caller may make it and refuses the whole change naming the grant when the
// caller may not. The answer is the app's env as the change left it.
func (c *Client) UpdateConfig(ctx context.Context, appID string, req UpdateConfigRequest) (*UpdateConfigResponse, error) {
	httpReq, err := c.newRequest(ctx, http.MethodPatch, "/api/v1/apps/"+appID+"/config", req)
	if err != nil {
		return nil, err
	}
	var out UpdateConfigResponse
	if err := c.do(httpReq, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ListConfig lists all config values for an app.
func (c *Client) ListConfig(ctx context.Context, appID string) ([]*AppConfig, error) {
	httpReq, err := c.newRequest(ctx, http.MethodGet, "/api/v1/apps/"+appID+"/config", nil)
	if err != nil {
		return nil, err
	}
	var configs []*AppConfig
	if err := c.do(httpReq, &configs); err != nil {
		return nil, err
	}
	return configs, nil
}

// SetupWebhook configures a GitHub webhook for auto-deploy on an app.
func (c *Client) SetupWebhook(ctx context.Context, appID string, req SetupWebhookRequest) (*AppWebhook, error) {
	httpReq, err := c.newRequest(ctx, http.MethodPost, "/api/v1/apps/"+appID+"/webhook", req)
	if err != nil {
		return nil, err
	}
	var wh AppWebhook
	if err := c.do(httpReq, &wh); err != nil {
		return nil, err
	}
	return &wh, nil
}

// GetWebhook retrieves the webhook configuration for an app.
func (c *Client) GetWebhook(ctx context.Context, appID string) (*AppWebhook, error) {
	httpReq, err := c.newRequest(ctx, http.MethodGet, "/api/v1/apps/"+appID+"/webhook", nil)
	if err != nil {
		return nil, err
	}
	var wh AppWebhook
	if err := c.do(httpReq, &wh); err != nil {
		return nil, err
	}
	return &wh, nil
}

// RemoveWebhook removes the webhook configuration for an app.
func (c *Client) RemoveWebhook(ctx context.Context, appID string) error {
	httpReq, err := c.newRequest(ctx, http.MethodDelete, "/api/v1/apps/"+appID+"/webhook", nil)
	if err != nil {
		return err
	}
	return c.do(httpReq, nil)
}

// --- Deployment methods ---

// ListDeployments lists deployment history for an app.
func (c *Client) ListDeployments(ctx context.Context, appID string) ([]*Deployment, error) {
	httpReq, err := c.newRequest(ctx, http.MethodGet, "/api/v1/apps/"+appID+"/deployments", nil)
	if err != nil {
		return nil, err
	}
	var deployments []*Deployment
	if err := c.do(httpReq, &deployments); err != nil {
		return nil, err
	}
	return deployments, nil
}

// --- Organization methods ---

func (c *Client) ListOrgs(ctx context.Context) ([]*Organization, error) {
	httpReq, err := c.newRequest(ctx, http.MethodGet, "/api/v1/orgs", nil)
	if err != nil {
		return nil, err
	}
	var orgs []*Organization
	if err := c.do(httpReq, &orgs); err != nil {
		return nil, err
	}
	return orgs, nil
}

// GetOrg retrieves an organization by any reference it answers to: its uuid, its
// frozen short id or its display name (ADR-094). Resolving a spelling before
// calling this is never necessary — the API exchanges the reference for the org
// at its route boundary (ADR-121).
func (c *Client) GetOrg(ctx context.Context, id string) (*Organization, error) {
	httpReq, err := c.newRequest(ctx, http.MethodGet, "/api/v1/orgs/"+id, nil)
	if err != nil {
		return nil, err
	}
	var org Organization
	if err := c.do(httpReq, &org); err != nil {
		return nil, err
	}
	return &org, nil
}

// UpdateOrgDisplayName changes an organization's mutable, cosmetic display name.
// The frozen name and short_id are untouched. Gated on org-admin server-side.
func (c *Client) UpdateOrgDisplayName(ctx context.Context, id, displayName string) (*Organization, error) {
	httpReq, err := c.newRequest(ctx, http.MethodPatch, "/api/v1/orgs/"+id, UpdateOrgRequest{DisplayName: displayName})
	if err != nil {
		return nil, err
	}
	var org Organization
	if err := c.do(httpReq, &org); err != nil {
		return nil, err
	}
	return &org, nil
}

// ListOrgMembers lists everyone who can reach an organization, with every
// role each holds in it.
func (c *Client) ListOrgMembers(ctx context.Context, orgID string) ([]*OrgMember, error) {
	httpReq, err := c.newRequest(ctx, http.MethodGet, "/api/v1/orgs/"+orgID+"/members", nil)
	if err != nil {
		return nil, err
	}
	var members []*OrgMember
	if err := c.do(httpReq, &members); err != nil {
		return nil, err
	}
	return members, nil
}

// RemoveOrgMember removes a person from an organization: every role they hold
// on it, on its projects and on the resources in them. member is their email
// or, once they have signed in, their user id.
func (c *Client) RemoveOrgMember(ctx context.Context, orgID, member string) error {
	httpReq, err := c.newRequest(ctx, http.MethodDelete, "/api/v1/orgs/"+orgID+"/members/"+url.PathEscape(member), nil)
	if err != nil {
		return err
	}
	return c.do(httpReq, nil)
}

// --- Service Account methods ---

// CreateServiceAccount creates a new service account in a project.
// CreateTrustBinding creates a per-project OIDC federation trust binding: a repo
// (matched by subject_pattern) on an issuer may assume the given service account.
func (c *Client) CreateTrustBinding(ctx context.Context, projectID string, req CreateTrustBindingRequest) (*TrustBinding, error) {
	httpReq, err := c.newRequest(ctx, http.MethodPost, "/api/v1/projects/"+projectID+"/federation", req)
	if err != nil {
		return nil, err
	}
	var binding TrustBinding
	if err := c.do(httpReq, &binding); err != nil {
		return nil, err
	}
	return &binding, nil
}

// ListTrustBindings lists the OIDC federation trust bindings in a project.
func (c *Client) ListTrustBindings(ctx context.Context, projectID string) ([]*TrustBinding, error) {
	httpReq, err := c.newRequest(ctx, http.MethodGet, "/api/v1/projects/"+projectID+"/federation", nil)
	if err != nil {
		return nil, err
	}
	var bindings []*TrustBinding
	if err := c.do(httpReq, &bindings); err != nil {
		return nil, err
	}
	return bindings, nil
}

// DeleteTrustBinding deletes an OIDC federation trust binding in a project.
func (c *Client) DeleteTrustBinding(ctx context.Context, projectID, bindingID string) error {
	httpReq, err := c.newRequest(ctx, http.MethodDelete, "/api/v1/projects/"+projectID+"/federation/"+bindingID, nil)
	if err != nil {
		return err
	}
	return c.do(httpReq, nil)
}

func (c *Client) CreateServiceAccount(ctx context.Context, projectID string, req CreateServiceAccountRequest) (*ServiceAccount, error) {
	httpReq, err := c.newRequest(ctx, http.MethodPost, "/api/v1/projects/"+projectID+"/service-accounts", req)
	if err != nil {
		return nil, err
	}
	var sa ServiceAccount
	if err := c.do(httpReq, &sa); err != nil {
		return nil, err
	}
	return &sa, nil
}

// CreateOrgServiceAccount mints a machine identity the ORGANIZATION holds
// rather than one of its projects (fogpipe/cloud-workspace#778): for a
// credential that outlives every project, such as a CI suite that creates and
// destroys its own. Requires org administrate, the same bar as granting an org
// binding.
func (c *Client) CreateOrgServiceAccount(ctx context.Context, orgID string, req CreateServiceAccountRequest) (*ServiceAccount, error) {
	httpReq, err := c.newRequest(ctx, http.MethodPost, "/api/v1/orgs/"+orgID+"/service-accounts", req)
	if err != nil {
		return nil, err
	}
	var sa ServiceAccount
	if err := c.do(httpReq, &sa); err != nil {
		return nil, err
	}
	return &sa, nil
}

// ListOrgServiceAccounts lists an organization's own machine identities — not
// the ones its projects hold, which each project lists.
func (c *Client) ListOrgServiceAccounts(ctx context.Context, orgID string) ([]*ServiceAccount, error) {
	httpReq, err := c.newRequest(ctx, http.MethodGet, "/api/v1/orgs/"+orgID+"/service-accounts", nil)
	if err != nil {
		return nil, err
	}
	var accounts []*ServiceAccount
	if err := c.do(httpReq, &accounts); err != nil {
		return nil, err
	}
	return accounts, nil
}

// UpdateServiceAccountDisplayName changes a service account's mutable, cosmetic
// display name. The frozen name and email are untouched.
func (c *Client) UpdateServiceAccountDisplayName(ctx context.Context, id, displayName string) (*ServiceAccount, error) {
	httpReq, err := c.newRequest(ctx, http.MethodPatch, "/api/v1/service-accounts/"+id, UpdateServiceAccountRequest{DisplayName: displayName})
	if err != nil {
		return nil, err
	}
	var sa ServiceAccount
	if err := c.do(httpReq, &sa); err != nil {
		return nil, err
	}
	return &sa, nil
}

// ListServiceAccounts lists all service accounts in a project.
func (c *Client) ListServiceAccounts(ctx context.Context, projectID string) ([]*ServiceAccount, error) {
	httpReq, err := c.newRequest(ctx, http.MethodGet, "/api/v1/projects/"+projectID+"/service-accounts", nil)
	if err != nil {
		return nil, err
	}
	var accounts []*ServiceAccount
	if err := c.do(httpReq, &accounts); err != nil {
		return nil, err
	}
	return accounts, nil
}

// DeleteServiceAccount deletes a service account by ID.
func (c *Client) DeleteServiceAccount(ctx context.Context, id string) error {
	httpReq, err := c.newRequest(ctx, http.MethodDelete, "/api/v1/service-accounts/"+id, nil)
	if err != nil {
		return err
	}
	return c.do(httpReq, nil)
}

// CreateServiceAccountKey creates a new key for a service account.
func (c *Client) CreateServiceAccountKey(ctx context.Context, saID string) (*ServiceAccountKey, error) {
	httpReq, err := c.newRequest(ctx, http.MethodPost, "/api/v1/service-accounts/"+saID+"/keys", nil)
	if err != nil {
		return nil, err
	}
	var key ServiceAccountKey
	if err := c.do(httpReq, &key); err != nil {
		return nil, err
	}
	return &key, nil
}

// ListServiceAccountKeys lists all keys for a service account.
func (c *Client) ListServiceAccountKeys(ctx context.Context, saID string) ([]*ServiceAccountKey, error) {
	httpReq, err := c.newRequest(ctx, http.MethodGet, "/api/v1/service-accounts/"+saID+"/keys", nil)
	if err != nil {
		return nil, err
	}
	var keys []*ServiceAccountKey
	if err := c.do(httpReq, &keys); err != nil {
		return nil, err
	}
	return keys, nil
}

// DeleteServiceAccountKey deletes a service account key.
func (c *Client) DeleteServiceAccountKey(ctx context.Context, saID, keyID string) error {
	httpReq, err := c.newRequest(ctx, http.MethodDelete, "/api/v1/service-accounts/"+saID+"/keys/"+keyID, nil)
	if err != nil {
		return err
	}
	return c.do(httpReq, nil)
}

// --- IAM Binding methods ---

// ListRoles reads the role catalogue: every role a binding may name, with its
// permissions and the kinds it is holdable on. The same for every caller.
func (c *Client) ListRoles(ctx context.Context) (*RoleCatalog, error) {
	httpReq, err := c.newRequest(ctx, http.MethodGet, "/api/v1/iam/roles", nil)
	if err != nil {
		return nil, err
	}
	var catalog RoleCatalog
	if err := c.do(httpReq, &catalog); err != nil {
		return nil, err
	}
	return &catalog, nil
}

// SetIAMBinding grants a role on a project, or with Resource hands an instance,
// bucket or secret of the project to the member.
func (c *Client) SetIAMBinding(ctx context.Context, projectID string, req SetIAMBindingRequest) (*IAMBinding, error) {
	httpReq, err := c.newRequest(ctx, http.MethodPost, "/api/v1/projects/"+projectID+"/iam", req)
	if err != nil {
		return nil, err
	}
	var binding IAMBinding
	if err := c.do(httpReq, &binding); err != nil {
		return nil, err
	}
	return &binding, nil
}

// ListIAMBindings lists every binding that reaches a project: its own rows,
// those on resources in it (carrying Resource), and the organization's,
// marked Inherited.
func (c *Client) ListIAMBindings(ctx context.Context, projectID string) ([]*IAMBinding, error) {
	httpReq, err := c.newRequest(ctx, http.MethodGet, "/api/v1/projects/"+projectID+"/iam", nil)
	if err != nil {
		return nil, err
	}
	var bindings []*IAMBinding
	if err := c.do(httpReq, &bindings); err != nil {
		return nil, err
	}
	return bindings, nil
}

// SetOrgIAMBinding grants a role on an organization, or with Resource hands
// one of the organization's own secrets to the member.
func (c *Client) SetOrgIAMBinding(ctx context.Context, orgID string, req SetIAMBindingRequest) (*IAMBinding, error) {
	httpReq, err := c.newRequest(ctx, http.MethodPost, "/api/v1/orgs/"+orgID+"/iam", req)
	if err != nil {
		return nil, err
	}
	var binding IAMBinding
	if err := c.do(httpReq, &binding); err != nil {
		return nil, err
	}
	return &binding, nil
}

// ListOrgIAMBindings lists every binding held on an organization and on its
// own secrets, each of the latter carrying Resource.
func (c *Client) ListOrgIAMBindings(ctx context.Context, orgID string) ([]*IAMBinding, error) {
	httpReq, err := c.newRequest(ctx, http.MethodGet, "/api/v1/orgs/"+orgID+"/iam", nil)
	if err != nil {
		return nil, err
	}
	var bindings []*IAMBinding
	if err := c.do(httpReq, &bindings); err != nil {
		return nil, err
	}
	return bindings, nil
}

// RemoveOrgIAMBinding removes a binding listed by ListOrgIAMBindings.
func (c *Client) RemoveOrgIAMBinding(ctx context.Context, orgID, bindingID string) error {
	httpReq, err := c.newRequest(ctx, http.MethodDelete, "/api/v1/orgs/"+orgID+"/iam/"+bindingID, nil)
	if err != nil {
		return err
	}
	return c.do(httpReq, nil)
}

// RemoveIAMBinding removes a binding listed by ListIAMBindings that is not
// inherited: one on the project or on a resource in it.
func (c *Client) RemoveIAMBinding(ctx context.Context, projectID, bindingID string) error {
	httpReq, err := c.newRequest(ctx, http.MethodDelete, "/api/v1/projects/"+projectID+"/iam/"+bindingID, nil)
	if err != nil {
		return err
	}
	return c.do(httpReq, nil)
}

// GetServiceAccount reads one service account with everything it holds.
func (c *Client) GetServiceAccount(ctx context.Context, id string) (*ServiceAccount, error) {
	httpReq, err := c.newRequest(ctx, http.MethodGet, "/api/v1/service-accounts/"+id, nil)
	if err != nil {
		return nil, err
	}
	var sa ServiceAccount
	if err := c.do(httpReq, &sa); err != nil {
		return nil, err
	}
	return &sa, nil
}

// --- Scheduled jobs (#166) ---

// CreateJob registers a scheduled job in a project.
func (c *Client) CreateJob(ctx context.Context, projectID string, req CreateJobRequest) (*Job, error) {
	httpReq, err := c.newRequest(ctx, http.MethodPost, "/api/v1/projects/"+projectID+"/jobs", req)
	if err != nil {
		return nil, err
	}
	var job Job
	if err := c.do(httpReq, &job); err != nil {
		return nil, err
	}
	return &job, nil
}

// ListJobs lists a project's scheduled jobs, each with its most recent run.
func (c *Client) ListJobs(ctx context.Context, projectID string) ([]*Job, error) {
	httpReq, err := c.newRequest(ctx, http.MethodGet, "/api/v1/projects/"+projectID+"/jobs", nil)
	if err != nil {
		return nil, err
	}
	var jobs []*Job
	if err := c.do(httpReq, &jobs); err != nil {
		return nil, err
	}
	return jobs, nil
}

// GetJob retrieves a scheduled job by ID.
func (c *Client) GetJob(ctx context.Context, id string) (*Job, error) {
	httpReq, err := c.newRequest(ctx, http.MethodGet, "/api/v1/jobs/"+id, nil)
	if err != nil {
		return nil, err
	}
	var job Job
	if err := c.do(httpReq, &job); err != nil {
		return nil, err
	}
	return &job, nil
}

// UpdateJob patches a scheduled job.
func (c *Client) UpdateJob(ctx context.Context, id string, req UpdateJobRequest) (*Job, error) {
	httpReq, err := c.newRequest(ctx, http.MethodPatch, "/api/v1/jobs/"+id, req)
	if err != nil {
		return nil, err
	}
	var job Job
	if err := c.do(httpReq, &job); err != nil {
		return nil, err
	}
	return &job, nil
}

// DeleteJob removes a scheduled job and its run history.
func (c *Client) DeleteJob(ctx context.Context, id string) error {
	httpReq, err := c.newRequest(ctx, http.MethodDelete, "/api/v1/jobs/"+id, nil)
	if err != nil {
		return err
	}
	return c.do(httpReq, nil)
}

// RunJob fires a job now, outside its schedule, and returns the run record.
func (c *Client) RunJob(ctx context.Context, id string) (*JobRun, error) {
	httpReq, err := c.newRequest(ctx, http.MethodPost, "/api/v1/jobs/"+id+"/run", nil)
	if err != nil {
		return nil, err
	}
	var run JobRun
	if err := c.do(httpReq, &run); err != nil {
		return nil, err
	}
	return &run, nil
}

// ListJobRuns returns a job's run history, newest first.
func (c *Client) ListJobRuns(ctx context.Context, id string) ([]*JobRun, error) {
	httpReq, err := c.newRequest(ctx, http.MethodGet, "/api/v1/jobs/"+id+"/runs", nil)
	if err != nil {
		return nil, err
	}
	var runs []*JobRun
	if err := c.do(httpReq, &runs); err != nil {
		return nil, err
	}
	return runs, nil
}

// GetJobLogs returns the output of one run, defaulting to the most recent when
// runName is empty.
func (c *Client) GetJobLogs(ctx context.Context, id, runName string) (string, error) {
	path := "/api/v1/jobs/" + id + "/logs" + encodeQuery(JobLogsQuery{Run: runName})
	httpReq, err := c.newRequest(ctx, http.MethodGet, path, nil)
	if err != nil {
		return "", err
	}
	var out struct {
		Logs string `json:"logs"`
	}
	if err := c.do(httpReq, &out); err != nil {
		return "", err
	}
	return out.Logs, nil
}

// --- Managed GitHub Actions runners (#418, ADR-064) ---

// CreateRunner declares a project's runner. A project has one
// (fogpipe/cloud-workspace#929); a second is refused.
func (c *Client) CreateRunner(ctx context.Context, projectID string, req CreateRunnerRequest) (*Runner, error) {
	httpReq, err := c.newRequest(ctx, http.MethodPost, "/api/v1/projects/"+projectID+"/runner", req)
	if err != nil {
		return nil, err
	}
	var runner Runner
	if err := c.do(httpReq, &runner); err != nil {
		return nil, err
	}
	return &runner, nil
}

// CheckRunnerWorkflows asks which jobs in the given workflows can run on the
// project's runner. The workflow text travels in the request: nothing here
// reads a repository (fogpipe/cloud-workspace#774).
func (c *Client) CheckRunnerWorkflows(ctx context.Context, projectID string, req CheckRunnerWorkflowsRequest) (*RunnerWorkflowCheck, error) {
	httpReq, err := c.newRequest(ctx, http.MethodPost, "/api/v1/projects/"+projectID+"/runner/check", req)
	if err != nil {
		return nil, err
	}
	var out RunnerWorkflowCheck
	if err := c.do(httpReq, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// GetRunner retrieves a project's runner; not found when it has none.
func (c *Client) GetRunner(ctx context.Context, projectID string) (*Runner, error) {
	httpReq, err := c.newRequest(ctx, http.MethodGet, "/api/v1/projects/"+projectID+"/runner", nil)
	if err != nil {
		return nil, err
	}
	var runner Runner
	if err := c.do(httpReq, &runner); err != nil {
		return nil, err
	}
	return &runner, nil
}

// UpdateRunner patches a project's runner.
func (c *Client) UpdateRunner(ctx context.Context, projectID string, req UpdateRunnerRequest) (*Runner, error) {
	httpReq, err := c.newRequest(ctx, http.MethodPatch, "/api/v1/projects/"+projectID+"/runner", req)
	if err != nil {
		return nil, err
	}
	var runner Runner
	if err := c.do(httpReq, &runner); err != nil {
		return nil, err
	}
	return &runner, nil
}

// RestartRunner asks for a recycle and returns the runner with the accepted
// request on it; the platform carries it out (ADR-079), and WaitRunnerRestarted
// reads it until it is done (fogpipe/cloud-workspace#145).
func (c *Client) RestartRunner(ctx context.Context, projectID string, req RestartRunnerRequest) (*Runner, error) {
	httpReq, err := c.newRequest(ctx, http.MethodPost, "/api/v1/projects/"+projectID+"/runner/restart", req)
	if err != nil {
		return nil, err
	}
	var runner Runner
	if err := c.do(httpReq, &runner); err != nil {
		return nil, err
	}
	return &runner, nil
}

// WaitRunnerRestarted reads the runner until no restart is in progress on it,
// calling progress with each reading so a caller can say what the drain is
// waiting for — a drain waiting on a twelve-minute job is otherwise
// indistinguishable from a hang. Bounded by ctx only: the drain is bounded by
// the longest running job, which the caller cannot know.
func (c *Client) WaitRunnerRestarted(ctx context.Context, projectID string, poll time.Duration, progress func(*Runner)) (*Runner, error) {
	for {
		runner, err := c.GetRunner(ctx, projectID)
		if err != nil {
			return nil, err
		}
		if runner.Restart == nil {
			return runner, nil
		}
		if progress != nil {
			progress(runner)
		}
		select {
		case <-ctx.Done():
			return runner, ctx.Err()
		case <-time.After(poll):
		}
	}
}

// DeleteRunner removes a project's runner and deregisters it from GitHub.
func (c *Client) DeleteRunner(ctx context.Context, projectID string) error {
	httpReq, err := c.newRequest(ctx, http.MethodDelete, "/api/v1/projects/"+projectID+"/runner", nil)
	if err != nil {
		return err
	}
	return c.do(httpReq, nil)
}

// --- GitHub connection (#790) ---

// StartGitHubConnect returns the URL to open in a browser to install the
// Fogpipe GitHub App and bind the account to a project. Ownership is proved
// there, by GitHub, not here.
// account is optional and only disambiguates when the caller administers
// several accounts with the app installed; it selects within what GitHub
// confirms and can never widen it.
func (c *Client) StartGitHubConnect(ctx context.Context, projectID, account string) (*GitHubConnectStart, error) {
	path := "/api/v1/projects/" + projectID + "/github/connect" + encodeQuery(GitHubConnectQuery{Account: account})
	httpReq, err := c.newRequest(ctx, http.MethodPost, path, nil)
	if err != nil {
		return nil, err
	}
	var start GitHubConnectStart
	if err := c.do(httpReq, &start); err != nil {
		return nil, err
	}
	return &start, nil
}

// GetGitHubConnection returns the GitHub account a project is connected to,
// and the latest connect attempt either way. Not connected is a 200 with a nil
// Connection, not a 404: the attempt that just failed is part of the answer
// (fogpipe/cloud-workspace#307).
func (c *Client) GetGitHubConnection(ctx context.Context, projectID string) (*GitHubConnectionStatus, error) {
	httpReq, err := c.newRequest(ctx, http.MethodGet, "/api/v1/projects/"+projectID+"/github", nil)
	if err != nil {
		return nil, err
	}
	var status GitHubConnectionStatus
	if err := c.do(httpReq, &status); err != nil {
		return nil, err
	}
	return &status, nil
}

// DisconnectGitHub drops a project's GitHub connection.
func (c *Client) DisconnectGitHub(ctx context.Context, projectID string) error {
	httpReq, err := c.newRequest(ctx, http.MethodDelete, "/api/v1/projects/"+projectID+"/github", nil)
	if err != nil {
		return err
	}
	return c.do(httpReq, nil)
}

// ProjectStatus fetches the whole-project status document (GET
// /projects/{id}/status) and the ETag identifying the state it describes.
//
// Conditional when ifNoneMatch is a previous response's ETag: an unchanged
// project answers 304 and returns (nil, ifNoneMatch, nil), so a client watching
// a project pays for a document only when there is a new one. A nil status with
// a nil error therefore means "what you already have is still current" and is
// never an empty project.
//
// A load window asks for each app's measured use over it (AppStatus.Load);
// the zero query leaves the document as it is, so a watcher never pays for a
// metrics read it did not ask for.
func (c *Client) ProjectStatus(ctx context.Context, projectID, ifNoneMatch string, load LoadQuery) (*ProjectStatus, string, error) {
	path := "/api/v1/projects/" + projectID + "/status"
	if load.Window != "" {
		path += encodeQuery(load)
	}
	req, err := c.newRequest(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, "", err
	}
	if ifNoneMatch != "" {
		req.Header.Set("If-None-Match", ifNoneMatch)
	}
	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return nil, "", fmt.Errorf("executing request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotModified {
		return nil, ifNoneMatch, nil
	}
	if resp.StatusCode >= 400 {
		return nil, "", responseError(resp)
	}
	var status ProjectStatus
	if err := json.NewDecoder(resp.Body).Decode(&status); err != nil {
		return nil, "", fmt.Errorf("decoding response: %w", err)
	}
	return &status, resp.Header.Get("ETag"), nil
}
