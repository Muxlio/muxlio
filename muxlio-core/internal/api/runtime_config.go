package api

import (
	"context"
	"net/http"
	"sort"
	"sync"
	"time"

	"github.com/muxlio/muxlio-core/internal/diagnostic"
	"github.com/muxlio/muxlio-core/internal/state"
)

const runtimeConfigPath = "/v1/system/config"

// RuntimeConfigProvider supplies an explicitly allowlisted, redacted
// projection of the running service's effective configuration, provenance,
// validation status, and unapplied-change comparison.
type RuntimeConfigProvider interface {
	InspectRuntimeConfig(ctx context.Context) (RuntimeConfigSnapshot, error)
}

// RuntimeConfigSnapshot is the operator-only, read-only projection exposed by
// GET /v1/system/config. It never includes raw secrets, credentials, protected
// profile bodies, or raw environment variable values.
type RuntimeConfigSnapshot struct {
	ServiceVersion string                     `json:"serviceVersion"`
	StartedAt      time.Time                  `json:"startedAt"`
	DeploymentMode string                     `json:"deploymentMode"` // "service" | "standalone"
	ObservedAt     time.Time                  `json:"observedAt"`
	Source         RuntimeConfigSource        `json:"source"`
	Effective      RuntimeConfigEffective     `json:"effective"`
	Comparison     RuntimeConfigComparison    `json:"comparison"`
	Validation     RuntimeConfigValidation    `json:"validation"`
	Observed       RuntimeConfigObservedState `json:"observed"`
}

// RuntimeConfigSource describes where configuration was loaded from and which
// environment overrides were applied.
type RuntimeConfigSource struct {
	Mode             string                     `json:"mode"` // "service" | "standalone"
	ConfigPath       string                     `json:"configPath,omitempty"`
	ConfigPathSource string                     `json:"configPathSource"` // "flag:--config" | "env:MUXLIO_CONFIG" | "default" | "none"
	FileExists       bool                       `json:"fileExists"`
	FileStatus       string                     `json:"fileStatus"` // "loaded" | "missing_optional" | "missing" | "unreadable" | "invalid_json" | "invalid_config" | "unsupported_mode"
	FileError        string                     `json:"fileError,omitempty"`
	EnvOverrides     []RuntimeConfigEnvOverride `json:"envOverrides"`
	FieldProvenance  map[string]string          `json:"fieldProvenance"`
}

// RuntimeConfigEnvOverride records that an environment variable override was
// detected for a configuration field without exposing secret values.
type RuntimeConfigEnvOverride struct {
	EnvVar  string `json:"envVar"`
	Field   string `json:"field"`
	Applied bool   `json:"applied"`
}

// RuntimeConfigEffective is the explicitly allowlisted projection of the
// running coordinator's static configuration.
type RuntimeConfigEffective struct {
	Addr         string                          `json:"addr"`
	RuntimeDir   string                          `json:"runtimeDir"`
	AgentHome    string                          `json:"agentHome,omitempty"`
	AdaptersDir  string                          `json:"adaptersDir,omitempty"`
	UIDir        string                          `json:"uiDir,omitempty"`
	Workspaces   []RuntimeConfigWorkspaceSummary `json:"workspaces"`
	Capabilities []string                        `json:"capabilities"`
	// WorkerCapacity is nil when no service configuration was loaded
	// (standalone mode), distinguishing "not configured" from an explicit
	// zero (intentional drain).
	WorkerCapacity             *int                                     `json:"workerCapacity,omitempty"`
	AttemptTimeoutSeconds      int                                      `json:"attemptTimeoutSeconds"`
	EffectiveAttemptTimeout    string                                   `json:"effectiveAttemptTimeout"`
	ShutdownGracePeriodSeconds *float64                                 `json:"shutdownGracePeriodSeconds,omitempty"`
	EffectiveShutdownGrace     string                                   `json:"effectiveShutdownGrace"`
	IsolationBackends          []string                                 `json:"isolationBackends"`
	Admission                  RuntimeConfigAdmissionSummary            `json:"admission"`
	Executors                  []RuntimeConfigExecutorSummary           `json:"executors"`
	EnvironmentProfiles        []RuntimeConfigEnvironmentProfileSummary `json:"environmentProfiles"`
	ProtectedProfiles          RuntimeConfigProtectedProfilesSummary    `json:"protectedProfiles"`
	WorkerEnv                  RuntimeConfigWorkerEnvSummary            `json:"workerEnv"`
	Auth                       RuntimeConfigAuthSummary                 `json:"auth"`
	MCP                        RuntimeConfigMCPSummary                  `json:"mcp"`
}

type RuntimeConfigWorkspaceSummary struct {
	WorkspaceID      string   `json:"workspaceId"`
	WorkerID         string   `json:"workerId"`
	Path             string   `json:"path"`
	Aliases          []string `json:"aliases,omitempty"`
	DigestConfigured bool     `json:"digestConfigured"`
	Digest           string   `json:"digest,omitempty"`
}

type RuntimeConfigAdmissionSummary struct {
	Configured    bool                             `json:"configured"`
	GlobalCap     int                              `json:"globalCap,omitempty"`
	PerRunCap     int                              `json:"perRunCap,omitempty"`
	ExecutorCaps  map[string]int                   `json:"executorCaps,omitempty"`
	KeyCaps       map[string]int                   `json:"keyCaps,omitempty"`
	ProviderCaps  map[string]int                   `json:"providerCaps,omitempty"`
	ProviderRates map[string]state.AdmissionRate   `json:"providerRates,omitempty"`
	Executors     map[string]state.AdmissionDemand `json:"executors,omitempty"`
}

type RuntimeConfigExecutorSummary struct {
	Name                  string   `json:"name"`
	Allow                 *bool    `json:"allow,omitempty"`
	TimeoutSeconds        int      `json:"timeoutSeconds,omitempty"`
	ExecutablePath        string   `json:"executablePath,omitempty"`
	ExecutableSHA256      string   `json:"executableSha256,omitempty"`
	SessionConfigRevision string   `json:"sessionConfigRevision,omitempty"`
	AuthorizationMode     string   `json:"authorizationMode,omitempty"`
	WorkspaceWrite        *bool    `json:"workspaceWrite,omitempty"`
	Network               string   `json:"network,omitempty"`
	Isolation             string   `json:"isolation,omitempty"`
	EnvKeys               []string `json:"envKeys,omitempty"`
	SecretHandles         []string `json:"secretHandles,omitempty"`
}

type RuntimeConfigEnvironmentProfileSummary struct {
	Name                   string   `json:"name"`
	Runtime                string   `json:"runtime"`
	BaseWorkload           string   `json:"baseWorkload,omitempty"`
	Kits                   []string `json:"kits,omitempty"`
	AllowedCapabilities    []string `json:"allowedCapabilities,omitempty"`
	IsolationBackends      []string `json:"isolationBackends,omitempty"`
	SupervisorIsolation    string   `json:"supervisorIsolation,omitempty"`
	NetworkMode            string   `json:"networkMode,omitempty"`
	ProviderCredentialKeys []string `json:"providerCredentialKeys,omitempty"`
	WorkerEnvKeys          []string `json:"workerEnvKeys,omitempty"`
}

// RuntimeConfigProtectedProfilesSummary exposes only count/presence; protected
// profile definitions are never serialized.
type RuntimeConfigProtectedProfilesSummary struct {
	Configured bool `json:"configured"`
	Count      int  `json:"count"`
	Redacted   bool `json:"redacted"`
}

// RuntimeConfigWorkerEnvSummary exposes only key names; values are never exposed.
type RuntimeConfigWorkerEnvSummary struct {
	Configured bool     `json:"configured"`
	Keys       []string `json:"keys"`
}

// RuntimeConfigAuthSummary exposes credential presence and TLS status without
// ever exposing tokens, hashes, or key material.
type RuntimeConfigAuthSummary struct {
	TokenConfigured       bool   `json:"tokenConfigured"`
	TokenSource           string `json:"tokenSource"` // "env:MUXLIO_TOKEN" | "config" | "token_file" | "generated" | "none"
	TokenFileConfigured   bool   `json:"tokenFileConfigured"`
	WorkerTokenConfigured bool   `json:"workerTokenConfigured"`
	ScopedGrantsCount     int    `json:"scopedGrantsCount"`
	TLSEnabled            bool   `json:"tlsEnabled"`
	TLSCertConfigured     bool   `json:"tlsCertConfigured"`
	TLSKeyConfigured      bool   `json:"tlsKeyConfigured"`
}

type RuntimeConfigMCPSummary struct {
	Configured          bool     `json:"configured"`
	Listen              string   `json:"listen,omitempty"`
	TLSEnabled          bool     `json:"tlsEnabled"`
	TokenFileConfigured bool     `json:"tokenFileConfigured"`
	AllowOrigins        []string `json:"allowOrigins,omitempty"`
}

// RuntimeConfigComparison reports opaque unapplied-change indicators between the
// active running configuration and the currently selected configuration source.
type RuntimeConfigComparison struct {
	Status           string   `json:"status"` // "in_sync" | "unapplied_changes" | "source_invalid" | "source_unavailable" | "unsupported"
	UnappliedChanges bool     `json:"unappliedChanges"`
	ChangedSections  []string `json:"changedSections"`
	Summary          string   `json:"summary"`
}

// RuntimeConfigValidation separates static config parsing/validation from
// runtime checks requiring live workers, filesystem access, or credentials.
type RuntimeConfigValidation struct {
	Static  RuntimeConfigValidationGroup `json:"static"`
	Runtime RuntimeConfigValidationGroup `json:"runtime"`
}

type RuntimeConfigValidationGroup struct {
	Status  string                         `json:"status"` // "valid" | "invalid" | "ready" | "degraded" | "unavailable"
	Summary string                         `json:"summary"`
	Checks  []RuntimeConfigValidationCheck `json:"checks"`
}

type RuntimeConfigValidationCheck struct {
	Name    string `json:"name"`
	Scope   string `json:"scope"`  // "static" | "filesystem" | "credentials" | "workers" | "subsystem"
	Status  string `json:"status"` // "pass" | "fail" | "warn" | "unavailable"
	Message string `json:"message"`
}

type RuntimeConfigObservedState struct {
	ObservedAt        time.Time                       `json:"observedAt"`
	UptimeSeconds     int64                           `json:"uptimeSeconds"`
	RegisteredWorkers int                             `json:"registeredWorkers"`
	ConnectedWorkers  int                             `json:"connectedWorkers"`
	DrainingWorkers   int                             `json:"drainingWorkers"`
	TotalCapacity     int                             `json:"totalCapacity"`
	ActiveAssignments int                             `json:"activeAssignments"`
	Subsystems        []RuntimeConfigSubsystemSummary `json:"subsystems"`
}

type RuntimeConfigSubsystemSummary struct {
	Name                string `json:"name"`
	Status              string `json:"status"`
	ConsecutiveFailures int    `json:"consecutiveFailures,omitempty"`
	LatestFailure       string `json:"latestFailure,omitempty"`
}

func handleRuntimeConfig(w http.ResponseWriter, r *http.Request, runner Runner, store state.Store, health SubsystemHealthProvider) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeError(w, http.StatusMethodNotAllowed, CodeMethodNotAllowed, "use GET")
		return
	}
	if !CallerFromRequest(r).IsAdmin {
		writeError(w, http.StatusForbidden, CodeUnauthorized, "operator admin access is required to inspect runtime configuration")
		return
	}
	provider, ok := runner.(RuntimeConfigProvider)
	if !ok {
		writeError(w, http.StatusServiceUnavailable, CodeStoreError, "runtime configuration inspection unavailable")
		return
	}
	snapshot, err := provider.InspectRuntimeConfig(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, CodeStoreError, diagnostic.Redact(err.Error()))
		return
	}
	enrichObservedRuntimeState(&snapshot, store, health)
	writeJSON(w, http.StatusOK, snapshot)
}

// Observed worker/assignment counts are cached briefly: the underlying
// listings scan the full run history, so recomputing them on every config
// GET degrades monotonically with history size. The cache is keyed by the
// store's stable identity (see observedStoreCacheKey); stores without one
// are never cached.
type observedStateCacheEntry struct {
	key     string
	at      time.Time
	ok      bool
	workers bool
	active  bool

	registered int
	connected  int
	draining   int
	capacity   int
	activeAsg  int
}

var (
	observedCacheMu sync.Mutex
	observedCache   observedStateCacheEntry
)

// storeIdentity is implemented by stores that expose a stable identity (such
// as their database path) suitable for use as a cache key.
type storeIdentity interface {
	StoreIdentity() string
}

// observedStoreCacheKey returns the stable cache identity for store. Stores
// without a stable identity report cacheable=false: keying on a pointer
// address would let a replaced store inherit a recycled address's entry, so
// such stores are always recomputed.
func observedStoreCacheKey(store state.Store) (string, bool) {
	if identified, ok := store.(storeIdentity); ok {
		if identity := identified.StoreIdentity(); identity != "" {
			return identity, true
		}
	}
	return "", false
}

func enrichObservedRuntimeState(snapshot *RuntimeConfigSnapshot, store state.Store, health SubsystemHealthProvider) {
	now := time.Now().UTC()
	snapshot.ObservedAt = now
	snapshot.Observed.ObservedAt = now
	if !snapshot.StartedAt.IsZero() {
		uptime := int64(now.Sub(snapshot.StartedAt).Seconds())
		if uptime < 0 {
			uptime = 0
		}
		snapshot.Observed.UptimeSeconds = uptime
	}
	if snapshot.Observed.Subsystems == nil {
		snapshot.Observed.Subsystems = []RuntimeConfigSubsystemSummary{}
	}
	if store != nil {
		cacheKey, cacheable := observedStoreCacheKey(store)
		observedCacheMu.Lock()
		cached := observedCache
		observedCacheMu.Unlock()
		if cacheable && cached.ok && cached.key == cacheKey && time.Since(cached.at) < 5*time.Second {
			if cached.workers {
				snapshot.Observed.RegisteredWorkers = cached.registered
				snapshot.Observed.ConnectedWorkers = cached.connected
				snapshot.Observed.DrainingWorkers = cached.draining
				snapshot.Observed.TotalCapacity = cached.capacity
			}
			if cached.active {
				snapshot.Observed.ActiveAssignments = cached.activeAsg
			}
		} else {
			fresh := observedStateCacheEntry{key: cacheKey, at: now, ok: true}
			if reg, ok := store.(workerRegistry); ok {
				if workersList, err := reg.ListWorkers(time.Time{}); err == nil {
					fresh.workers = true
					fresh.registered = len(workersList)
					for _, w := range workersList {
						fresh.capacity += w.Capacity
						if w.Draining {
							fresh.draining++
						}
						if !w.LastSeen.IsZero() && now.Sub(w.LastSeen) <= 2*time.Minute {
							fresh.connected++
						}
					}
					snapshot.Observed.RegisteredWorkers = fresh.registered
					snapshot.Observed.ConnectedWorkers = fresh.connected
					snapshot.Observed.DrainingWorkers = fresh.draining
					snapshot.Observed.TotalCapacity = fresh.capacity
				}
			}
			if assignStore, ok := store.(interface {
				ListAssignments(string) ([]state.Assignment, error)
			}); ok {
				if runs, err := store.ListRuns(); err == nil {
					fresh.active = true
					for _, run := range runs {
						if run.State == "running" || run.State == "waiting" || run.State == "paused" {
							if assignments, err := assignStore.ListAssignments(run.ID); err == nil {
								for _, a := range assignments {
									if a.State == "active" || a.State == "leased" || a.State == "dispatched" {
										fresh.activeAsg++
									}
								}
							}
						}
					}
					snapshot.Observed.ActiveAssignments = fresh.activeAsg
				}
			}
			if cacheable {
				observedCacheMu.Lock()
				observedCache = fresh
				observedCacheMu.Unlock()
			}
		}
	}
	if health != nil {
		readings := health.All()
		sort.Slice(readings, func(i, j int) bool {
			return readings[i].Name < readings[j].Name
		})
		subsystems := make([]RuntimeConfigSubsystemSummary, 0, len(readings))
		for _, reading := range readings {
			subsystems = append(subsystems, RuntimeConfigSubsystemSummary{
				Name:                reading.Name,
				Status:              string(reading.Status),
				ConsecutiveFailures: reading.ConsecutiveFailures,
				LatestFailure:       diagnostic.Redact(reading.LatestFailure),
			})
		}
		snapshot.Observed.Subsystems = subsystems
	}
}
