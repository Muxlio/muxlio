package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"github.com/muxlio/muxlio-core/internal/state"
)

// Caller is the authenticated identity propagated to handlers via request
// context. IsAdmin denotes the coordinator control-plane credential or a
// trusted loopback caller, which is authorized for every operation. A scoped
// AccessGrant sets Permissions to its granted scope; handlers enforce any
// additional permissions required by the resource (e.g. an input request).
type Caller struct {
	ID                       string
	GrantID                  string
	ScopedGrant              bool
	WorkerID                 string
	WorkerAuthority          *state.WorkerAuthority
	SubmissionAuthority      *state.ExecutionAuthority
	TrustedWorker            bool
	AssignmentArtifactScoped bool
	StaticArtifactDigests    []string
	IsAdmin                  bool
	Permissions              []string
}

// HasPermission reports whether the caller holds the given permission. Admin
// callers hold every permission.
func (c Caller) HasPermission(p string) bool {
	if c.IsAdmin {
		return true
	}
	for _, perm := range c.Permissions {
		if perm == p {
			return true
		}
	}
	return false
}

// HasAllPermissions reports whether the caller holds every permission in the
// list. An empty list is satisfied by any caller. Admin callers always pass.
func (c Caller) HasAllPermissions(perms []string) bool {
	for _, p := range perms {
		if !c.HasPermission(p) {
			return false
		}
	}
	return true
}

type callerContextKey struct{}

// CallerFromRequest returns the authenticated Caller, or a zero-value Caller
// (no permissions, not admin) when no caller was attached.
func CallerFromRequest(r *http.Request) Caller {
	if c, ok := r.Context().Value(callerContextKey{}).(Caller); ok {
		return c
	}
	return Caller{}
}

func withCaller(r *http.Request, c Caller) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), callerContextKey{}, c))
}

// WithReloadingAuth reads the current credential snapshot for every API request.
// Operators can atomically replace credential files to rotate or revoke access
// without restarting the coordinator or changing any assignment fencing fields.
// A failed reload denies access instead of retaining a stale authorization.
func WithReloadingAuth(handler http.Handler, clientToken string, load func() (string, []AccessGrant, error)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/v1/") {
			handler.ServeHTTP(w, r)
			return
		}
		workerToken, grants, err := load()
		if err != nil {
			writeError(w, http.StatusServiceUnavailable, CodeUnauthorized, "credential configuration unavailable")
			return
		}
		WithAuth(handler, clientToken, workerToken, grants...).ServeHTTP(w, r)
	})
}

// WithAuth wraps handler to validate Bearer tokens for /v1/* routes.
// clientToken authorizes the control plane; workerToken authorizes worker
// protocol and artifact transfer used during remote execution.
// /healthz and non-/v1 paths stay public.
func WithAuth(handler http.Handler, clientToken, workerToken string, grants ...AccessGrant) http.Handler {
	clientToken = strings.TrimSpace(clientToken)
	workerToken = strings.TrimSpace(workerToken)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" || !strings.HasPrefix(r.URL.Path, "/v1/") {
			handler.ServeHTTP(w, r)
			return
		}
		if !BrowserRequestAllowed(r) {
			writeError(w, http.StatusForbidden, CodeUnauthorized, "cross-origin browser request denied")
			return
		}
		// Authentication probes are authorized by identity, not resource scope.
		downstream := handler
		if r.URL.Path == "/v1/auth" && r.Method == http.MethodGet {
			downstream = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Cache-Control", "no-store")
				w.WriteHeader(http.StatusNoContent)
			})
		}
		tok := bearerCredential(r)
		// An explicit but malformed credential must never fall back to the
		// credential-free local operator. Reject ambiguous headers as well.
		if auth := r.Header.Values("Authorization"); len(auth) > 1 || (len(auth) == 1 && tok == "") {
			writeError(w, http.StatusUnauthorized, CodeUnauthorized, "invalid authorization header")
			return
		}
		identity := fmt.Sprintf("credential:%x", sha256.Sum256([]byte(tok)))
		loopback := requestFromLoopback(r)
		enrollStore := enrollmentStoreFromHandler(handler)
		revStore := principalAuthorityStoreFromHandler(handler)

		// Single-use bootstrap redemption authenticates the bootstrap credential inside its handler.
		if r.URL.Path == "/v1/workers/enroll/redeem" && r.Method == http.MethodPost {
			downstream.ServeHTTP(w, withCaller(r, Caller{ID: "bootstrap-redeem"}))
			return
		}

		if r.URL.Path == workspaceCatalogPath && tokenMatches(tok, workerToken) {
			writeError(w, http.StatusForbidden, CodeUnauthorized, "worker token cannot access the workspace catalog")
			return
		}
		for _, grant := range grants {
			if tokenMatches(tok, grant.Token) {
				if grant.WorkerID != "" && enrollStore != nil {
					if revoked, revErr := enrollStore.IsWorkerRevoked(grant.WorkerID); revErr == nil && revoked {
						writeError(w, http.StatusUnauthorized, CodeWorkerRevoked, "worker identity has been revoked")
						return
					}
				}
				if revStore != nil {
					if revoked, revErr := revStore.IsPrincipalRevoked(identity); revErr == nil && revoked {
						writeError(w, http.StatusUnauthorized, CodeAuthorityRevoked, "submitting principal has been revoked")
						return
					}
					if grant.GrantID != "" {
						if revoked, revErr := revStore.IsPrincipalRevoked("grant:" + grant.GrantID); revErr == nil && revoked {
							writeError(w, http.StatusUnauthorized, CodeAuthorityRevoked, "access grant has been revoked")
							return
						}
						if revoked, revErr := revStore.IsPrincipalRevoked(grant.GrantID); revErr == nil && revoked {
							writeError(w, http.StatusUnauthorized, CodeAuthorityRevoked, "access grant has been revoked")
							return
						}
					}
				}
				if grant.active() && ((r.URL.Path == "/v1/auth" && r.Method == http.MethodGet) || grant.authorize(r)) {
					scopedArtifact := grant.WorkerID != "" && strings.HasPrefix(r.URL.Path, "/v1/artifacts/") && !grant.authorizeStaticArtifact(r)
					var subAuth *state.ExecutionAuthority
					if grant.SubmissionAuthority != nil {
						norm := grant.SubmissionAuthority.Normalized()
						if norm.GrantID == "" && grant.GrantID != "" {
							norm.GrantID = grant.GrantID
						}
						subAuth = &norm
					} else if grant.permits("submit") {
						subAuth = &state.ExecutionAuthority{GrantID: grant.GrantID}
					}
					if subAuth != nil {
						subAuth.AllowedArtifactDigests = grant.AuthorizedArtifactInputs()
					}
					downstream.ServeHTTP(w, withCaller(r, Caller{
						ID:                       identity,
						GrantID:                  grant.GrantID,
						ScopedGrant:              true,
						WorkerID:                 grant.WorkerID,
						WorkerAuthority:          grant.Authority,
						SubmissionAuthority:      subAuth,
						AssignmentArtifactScoped: scopedArtifact,
						StaticArtifactDigests:    append([]string(nil), grant.ArtifactDigests...),
						Permissions:              grant.Permissions,
					}))
				} else {
					writeError(w, http.StatusForbidden, CodeUnauthorized, "credential does not authorize this resource or operation")
				}
				return
			}
		}

		if tok != "" && enrollStore != nil {
			enrollment, authErr := enrollStore.AuthenticateEnrolledWorker(hashWorkerCredential(tok), time.Now())
			if authErr == nil {
				if authorizeEnrolledWorkerRequest(r, enrollment.WorkerID) {
					authCopy := enrollment.Authority
					downstream.ServeHTTP(w, withCaller(r, Caller{
						ID:                       "worker:" + enrollment.WorkerID,
						WorkerID:                 enrollment.WorkerID,
						WorkerAuthority:          &authCopy,
						AssignmentArtifactScoped: strings.HasPrefix(r.URL.Path, "/v1/artifacts/"),
						Permissions:              []string{"worker"},
					}))
				} else {
					writeError(w, http.StatusForbidden, CodeUnauthorized, "enrolled worker credential does not authorize this resource or operation")
				}
				return
			}
			if errors.Is(authErr, state.ErrEnrollmentRevoked) {
				writeError(w, http.StatusUnauthorized, CodeWorkerRevoked, "worker identity has been revoked")
				return
			}
			if errors.Is(authErr, state.ErrEnrollmentExpired) {
				writeError(w, http.StatusUnauthorized, CodeUnauthorized, "worker credential has expired")
				return
			}
		}

		if clientToken == "" && workerToken == "" && len(grants) == 0 && loopback && LocalCredentialRequest(r) && tok == "" && r.URL.Path != workspaceCatalogPath {
			downstream.ServeHTTP(w, withCaller(r, Caller{ID: "local-operator", IsAdmin: true}))
			return
		}
		switch {
		case isWorkerProtocolPath(r.URL.Path, r.Method):
			if authorizeWorkerProtocol(tok, clientToken, workerToken, loopback) {
				isAdmin := loopback && tokenMatches(tok, clientToken)
				if !isAdmin && enrollStore != nil {
					if pathWorkerID := workerIDFromProtocolPath(r.URL.Path); pathWorkerID != "" {
						if revoked, revErr := enrollStore.IsWorkerRevoked(pathWorkerID); revErr == nil && revoked {
							writeError(w, http.StatusUnauthorized, CodeWorkerRevoked, "worker identity has been revoked")
							return
						}
					}
				}
				downstream.ServeHTTP(w, withCaller(r, Caller{ID: identity, IsAdmin: isAdmin, TrustedWorker: !isAdmin}))
				return
			}
		case strings.HasPrefix(r.URL.Path, "/v1/artifacts/"):
			if authorizeArtifacts(tok, clientToken, workerToken, r.Method, r.URL.Path) {
				isAdmin := tokenMatches(tok, clientToken)
				downstream.ServeHTTP(w, withCaller(r, Caller{ID: identity, IsAdmin: isAdmin, TrustedWorker: !isAdmin}))
				return
			}
		default:
			if tokenMatches(tok, clientToken) {
				downstream.ServeHTTP(w, withCaller(r, Caller{ID: identity, IsAdmin: true}))
				return
			}
			if workerToken != "" && tokenMatches(tok, workerToken) {
				writeError(w, http.StatusForbidden, CodeUnauthorized, "worker token cannot access coordinator control API")
				return
			}
		}
		writeError(w, http.StatusUnauthorized, CodeUnauthorized, "invalid or missing authorization token")
	})
}

// WithLocalNetworkOperatorCredential supplies the service UI's automatic
// operator credential only for routes that allow implicit operator access.
func WithLocalNetworkOperatorCredential(r *http.Request, token string) *http.Request {
	if r.URL.Path == workspaceCatalogPath || token == "" || len(r.Header.Values("Authorization")) != 0 || !LocalNetworkCredentialRequest(r) {
		return r
	}
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+token)
	return r
}

func bearerCredential(r *http.Request) string {
	auth := r.Header.Get("Authorization")
	if !strings.HasPrefix(auth, "Bearer ") {
		return ""
	}
	return strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
}

func tokenMatches(got, want string) bool {
	want = strings.TrimSpace(want)
	if want == "" || got == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}

func requestFromLoopback(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func authorizeWorkerProtocol(tok, clientToken, workerToken string, loopback bool) bool {
	if workerToken != "" && tokenMatches(tok, workerToken) {
		return true
	}
	if loopback && tokenMatches(tok, clientToken) {
		return true
	}
	return false
}

func authorizeArtifacts(tok, clientToken, workerToken, method, path string) bool {
	if tokenMatches(tok, clientToken) {
		return true
	}
	return workerToken != "" && tokenMatches(tok, workerToken)
}

func isWorkerProtocolPath(path, method string) bool {
	if path == "/v1/workers/register" {
		return method == http.MethodPost
	}
	rest := strings.TrimPrefix(path, "/v1/workers/")
	if rest == path {
		return false
	}
	parts := strings.Split(rest, "/")
	if len(parts) < 2 || parts[0] == "" {
		return false
	}
	switch parts[1] {
	case "heartbeat":
		return method == http.MethodPost && len(parts) == 2
	case "assignments":
		if len(parts) == 2 {
			return method == http.MethodGet
		}
		if len(parts) == 3 && parts[2] == "log" {
			return method == http.MethodPost
		}
		if len(parts) == 3 && parts[2] == "accounting" {
			return method == http.MethodPost
		}
		if len(parts) == 3 && parts[2] == "complete" {
			return method == http.MethodPost
		}
	}
	return false
}

// BrowserRequestAllowed rejects cross-site requests before any credentials are
// supplied or evaluated. Forwarded headers are deliberately not trusted.
func BrowserRequestAllowed(r *http.Request) bool {
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" && site != "none" {
		return false
	}
	origins := r.Header.Values("Origin")
	if len(origins) == 0 {
		return true
	}
	if len(origins) != 1 {
		return false
	}
	origin, err := url.Parse(origins[0])
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	return err == nil && origin.Scheme == scheme && origin.Host == r.Host && origin.User == nil && origin.Path == "" && origin.RawQuery == "" && origin.Fragment == ""
}

// LocalCredentialRequest limits automatic operator access to loopback peers
// using a loopback Host, protecting against remote browsers and DNS rebinding.
func LocalCredentialRequest(r *http.Request) bool {
	if !requestFromLoopback(r) || !BrowserRequestAllowed(r) {
		return false
	}
	host := r.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	ip := net.ParseIP(host)
	return strings.EqualFold(host, "localhost") || (ip != nil && ip.IsLoopback())
}

// LocalNetworkCredentialRequest permits the UI's automatic operator credential
// for same-origin requests whose peer and literal Host are on a private network.
// Requiring a private IP Host prevents a public DNS name rebinding to this server.
func LocalNetworkCredentialRequest(r *http.Request) bool {
	if LocalCredentialRequest(r) {
		return true
	}
	if !BrowserRequestAllowed(r) {
		return false
	}
	peerHost := r.RemoteAddr
	if h, _, err := net.SplitHostPort(peerHost); err == nil {
		peerHost = h
	}
	peer := requestAddress(peerHost)
	host := r.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	return peer.IsValid() && peer.IsPrivate() && requestAddress(host).IsPrivate()
}

func requestAddress(host string) netip.Addr {
	host = strings.Trim(host, "[]")
	if zone := strings.LastIndexByte(host, '%'); zone >= 0 {
		host = host[:zone]
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return netip.Addr{}
	}
	return addr.Unmap()
}

type enrollmentStoreProvider interface {
	enrollmentStore() state.WorkerEnrollmentStore
}

func enrollmentStoreFromHandler(h http.Handler) state.WorkerEnrollmentStore {
	if p, ok := h.(enrollmentStoreProvider); ok {
		return p.enrollmentStore()
	}
	return nil
}

func workerIDFromProtocolPath(path string) string {
	if path == "/v1/workers/register" || !strings.HasPrefix(path, "/v1/workers/") {
		return ""
	}
	rest := strings.TrimPrefix(path, "/v1/workers/")
	parts := strings.Split(rest, "/")
	if len(parts) > 0 {
		return parts[0]
	}
	return ""
}

func authorizeEnrolledWorkerRequest(r *http.Request, workerID string) bool {
	if workerID == "" {
		return false
	}
	if r.URL.Path == "/v1/auth" && r.Method == http.MethodGet {
		return true
	}
	if r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/v1/workers/") {
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/v1/workers/"), "/")
		if len(parts) == 3 && parts[1] == "credentials" && parts[2] == "renew" {
			return parts[0] == workerID
		}
	}
	if isWorkerProtocolPath(r.URL.Path, r.Method) {
		if r.Method == http.MethodPost && r.URL.Path == "/v1/workers/register" {
			raw, err := io.ReadAll(io.LimitReader(r.Body, (4<<20)+1))
			r.Body.Close()
			r.Body = io.NopCloser(bytes.NewReader(raw))
			var registration WorkerRegistration
			return err == nil && len(raw) <= 4<<20 && json.Unmarshal(raw, &registration) == nil && registration.WorkerID == workerID
		}
		return workerIDFromProtocolPath(r.URL.Path) == workerID
	}
	if strings.HasPrefix(r.URL.Path, "/v1/artifacts/") && hasAssignmentArtifactScope(r) {
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/v1/"), "/")
		if len(parts) == 2 {
			return r.Method == http.MethodGet || r.Method == http.MethodHead || r.Method == http.MethodPut
		}
		if len(parts) == 3 && parts[2] == "transfer" {
			return r.Method == http.MethodGet
		}
		if len(parts) == 3 && parts[2] == "finalize" {
			return r.Method == http.MethodPost
		}
	}
	return false
}
