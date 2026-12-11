package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/muxlio/muxlio-core/internal/storage/sqlite"
	"github.com/muxlio/muxlio-core/internal/subsystemhealth"
)

// stubHealthProvider is a minimal SubsystemHealthProvider for tests.
type stubHealthProvider struct {
	readings  []subsystemhealth.SubsystemReading
	admission *subsystemhealth.AdmissionReadiness
}

func (s *stubHealthProvider) All() []subsystemhealth.SubsystemReading {
	return s.readings
}

func (s *stubHealthProvider) AdmissionReadiness() subsystemhealth.AdmissionReadiness {
	if s.admission != nil {
		return *s.admission
	}
	return subsystemhealth.AdmissionReadiness{}
}

func makeSubsystemRouter(t *testing.T, health SubsystemHealthProvider) http.Handler {
	return makeSubsystemRouterWithGrants(t, health)
}

func makeSubsystemRouterWithGrants(t *testing.T, health SubsystemHealthProvider, grants ...AccessGrant) http.Handler {
	t.Helper()
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "sub.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return WithAuth(NewRouterWithArtifactsAndHealth(store, nil, nil, health), "admin", "worker", grants...)
}

func TestSubsystemHealthEndpointRequiresAuth(t *testing.T) {
	router := makeSubsystemRouter(t, &stubHealthProvider{})

	// Unauthenticated request must be rejected.
	r := httptest.NewRequest(http.MethodGet, "/v1/operations?kind=subsystems", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, r)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("want 401, got %d", w.Code)
	}

	// Worker credential must be rejected (operator-only).
	r = httptest.NewRequest(http.MethodGet, "/v1/operations?kind=subsystems", nil)
	r.Header.Set("Authorization", "Bearer worker")
	w = httptest.NewRecorder()
	router.ServeHTTP(w, r)
	if w.Code != http.StatusForbidden {
		t.Fatalf("want 403 for worker, got %d", w.Code)
	}
}

func TestSubsystemHealthEndpointWithNoReadings(t *testing.T) {
	router := makeSubsystemRouter(t, &stubHealthProvider{})

	r := httptest.NewRequest(http.MethodGet, "/v1/operations?kind=subsystems", nil)
	r.Header.Set("Authorization", "Bearer admin")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d: %s", w.Code, w.Body.String())
	}
	var body struct {
		Subsystems []any `json:"subsystems"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Subsystems == nil {
		t.Fatal("subsystems must be an array, not null")
	}
}

func TestSubsystemHealthEndpointWithNilProvider(t *testing.T) {
	router := makeSubsystemRouter(t, nil)

	r := httptest.NewRequest(http.MethodGet, "/v1/operations?kind=subsystems", nil)
	r.Header.Set("Authorization", "Bearer admin")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d", w.Code)
	}
	var body struct {
		Subsystems []any `json:"subsystems"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Subsystems) != 0 {
		t.Fatal("nil provider must return empty array")
	}
}

func TestSubsystemHealthEndpointExposesReadings(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	latest := "storage unavailable: permission denied"
	stub := &stubHealthProvider{
		readings: []subsystemhealth.SubsystemReading{
			{
				Name:                "env_reconcile",
				Status:              subsystemhealth.StatusDegraded,
				ConsecutiveFailures: 3,
				LatestFailure:       latest,
				UpdatedAt:           now,
			},
			{
				Name:          "subscription_dispatch",
				Status:        subsystemhealth.StatusOK,
				LastSuccessAt: &now,
				UpdatedAt:     now,
			},
		},
	}
	router := makeSubsystemRouter(t, stub)

	r := httptest.NewRequest(http.MethodGet, "/v1/operations?kind=subsystems", nil)
	r.Header.Set("Authorization", "Bearer admin")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d: %s", w.Code, w.Body.String())
	}
	var body struct {
		Subsystems []struct {
			Name                string `json:"name"`
			Status              string `json:"status"`
			ConsecutiveFailures int    `json:"consecutiveFailures"`
			LatestFailure       string `json:"latestFailure"`
		} `json:"subsystems"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("invalid JSON: %s: %v", w.Body.String(), err)
	}
	if len(body.Subsystems) != 2 {
		t.Fatalf("want 2 subsystems, got %d", len(body.Subsystems))
	}
	env := body.Subsystems[0]
	if env.Name != "env_reconcile" || env.Status != "degraded" || env.ConsecutiveFailures != 3 {
		t.Fatalf("unexpected env_reconcile reading: %+v", env)
	}
	disp := body.Subsystems[1]
	if disp.Name != "subscription_dispatch" || disp.Status != "ok" {
		t.Fatalf("unexpected subscription_dispatch reading: %+v", disp)
	}
}

func TestSubsystemTrackerWithLiveInjectedFailures(t *testing.T) {
	tracker := subsystemhealth.NewTracker()

	// Inject storage failures and verify stuck status escalation.
	storageErr := errors.New("sqlite: database is locked")
	for i := 0; i < subsystemhealth.StuckThreshold+2; i++ {
		tracker.RecordFailure("outbox_replay", storageErr, nil)
	}
	r, ok := tracker.Get("outbox_replay")
	if !ok {
		t.Fatal("reading must exist after failures")
	}
	if r.Status != subsystemhealth.StatusStuck {
		t.Fatalf("want stuck, got %s", r.Status)
	}
	if r.LatestFailure == "" {
		t.Fatal("latest failure must be set")
	}

	// Recovery: success after failures resets to ok.
	tracker.RecordSuccess("outbox_replay", nil)
	r, _ = tracker.Get("outbox_replay")
	if r.Status != subsystemhealth.StatusOK || r.ConsecutiveFailures != 0 {
		t.Fatalf("success must reset status: %+v", r)
	}
}

func TestSubsystemIdleNotFalselyUnhealthy(t *testing.T) {
	tracker := subsystemhealth.NewTracker()

	// Record success with zero pending — this is the idle state.
	zero := 0
	tracker.RecordSuccess("subscription_dispatch", &zero)
	r, _ := tracker.Get("subscription_dispatch")
	if r.Status != subsystemhealth.StatusOK {
		t.Fatalf("idle subsystem with no failures must be ok: %+v", r)
	}
	if r.PendingCount == nil || *r.PendingCount != 0 {
		t.Fatal("zero pending must be preserved, not omitted")
	}
}

func TestSubsystemHealthIndependentSubsystemsDontAffectEachOther(t *testing.T) {
	tracker := subsystemhealth.NewTracker()

	// Inject failures into one subsystem.
	for i := 0; i < subsystemhealth.StuckThreshold+1; i++ {
		tracker.RecordFailure("env_reconcile", errors.New("unreachable"), nil)
	}
	// Another subsystem should remain ok.
	tracker.RecordSuccess("subscription_dispatch", nil)

	env, _ := tracker.Get("env_reconcile")
	disp, _ := tracker.Get("subscription_dispatch")
	if env.Status != subsystemhealth.StatusStuck {
		t.Fatalf("env_reconcile must be stuck: %+v", env)
	}
	if disp.Status != subsystemhealth.StatusOK {
		t.Fatalf("subscription_dispatch must be ok: %+v", disp)
	}
}

type subsystemTestRunner struct {
	Runner
	coordinator *Coordinator
}

func (r subsystemTestRunner) Coordinator() *Coordinator { return r.coordinator }

func TestWorkerReceiptDiagnosticsAreOperatorOnlyAndInstanceScoped(t *testing.T) {
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "worker.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	coordinator := NewCoordinator(store)
	register := func(id string) {
		t.Helper()
		if _, err := coordinator.Register(WorkerRegistration{WorkerID: "worker", InstanceID: id, Capacity: 1}); err != nil {
			t.Fatal(err)
		}
	}
	register("original")
	reading := &subsystemhealth.SubsystemReading{Status: subsystemhealth.StatusDegraded, LatestFailure: "disk full; token=private-value", ConsecutiveFailures: 1}
	if _, err := coordinator.Heartbeat("worker", WorkerHeartbeat{InstanceID: "original", ReceiptOutbox: reading}); err != nil {
		t.Fatal(err)
	}
	router := WithAuth(NewRouter(store, subsystemTestRunner{coordinator: coordinator}), "admin", "worker-token")
	get := func(path, token string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w
	}
	response := get("/v1/workers", "admin")
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "disk full") || strings.Contains(response.Body.String(), "private-value") {
		t.Fatalf("unexpected operator response %d %s", response.Code, response.Body)
	}
	for _, token := range []string{"", "worker-token"} {
		response := get("/v1/workers", token)
		if response.Code == http.StatusOK || strings.Contains(response.Body.String(), "disk full") {
			t.Fatalf("unauthorized response %d %s", response.Code, response.Body)
		}
	}
	register("replacement")
	if response := get("/v1/workers", "admin"); strings.Contains(response.Body.String(), "disk full") {
		t.Fatal("diagnostics survived worker replacement")
	}
	if response := get("/healthz", ""); response.Code != http.StatusOK || strings.Contains(response.Body.String(), "disk full") {
		t.Fatalf("unexpected liveness response %d %s", response.Code, response.Body)
	}
}

func TestSubsystemDiagnosticsAdmissionCodes(t *testing.T) {
	draining := subsystemhealth.AdmissionReadiness{Reason: "Coordinator is draining", Code: subsystemhealth.AdmissionDraining}
	storage := subsystemhealth.AdmissionReadiness{Reason: "Coordinator storage is unavailable", Code: subsystemhealth.AdmissionStorageUnavailable}
	ready := subsystemhealth.AdmissionReadiness{Ready: true}
	for _, admission := range []subsystemhealth.AdmissionReadiness{draining, storage, ready} {
		stub := &stubHealthProvider{admission: &admission}
		router := makeSubsystemRouter(t, stub)
		r := httptest.NewRequest(http.MethodGet, "/v1/operations?kind=subsystems", nil)
		r.Header.Set("Authorization", "Bearer admin")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("want 200, got %d: %s", w.Code, w.Body.String())
		}
		var body struct {
			Admission *subsystemhealth.AdmissionReadiness `json:"admission"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if body.Admission == nil || body.Admission.Ready != admission.Ready || body.Admission.Code != admission.Code || body.Admission.Reason != admission.Reason {
			t.Fatalf("admission readiness was altered: %+v from %s", body.Admission, w.Body.String())
		}
	}
}

func TestSubsystemDiagnosticsRemainAdministratorOnly(t *testing.T) {
	stub := &stubHealthProvider{admission: &subsystemhealth.AdmissionReadiness{Ready: true}}
	router := makeSubsystemRouterWithGrants(t, stub, AccessGrant{Token: "scoped", RunID: "run", Permissions: []string{"read"}})
	for _, token := range []string{"", "worker", "scoped"} {
		r := httptest.NewRequest(http.MethodGet, "/v1/operations?kind=subsystems", nil)
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		if w.Code == http.StatusOK || strings.Contains(w.Body.String(), "subsystems") {
			t.Fatalf("token %q must not read global subsystem diagnostics: %d %s", token, w.Code, w.Body.String())
		}
	}
}
