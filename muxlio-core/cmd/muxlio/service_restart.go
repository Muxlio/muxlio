package main

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/muxlio/muxlio-core/internal/diagnostic"
)

// The receipt is a single bounded record, overwritten on every transition, that
// survives termination of the instance that wrote it.
const restartReceiptFile = "service.restart.json"

type restartReceipt struct {
	ID             string    `json:"id"`
	Status         string    `json:"status"`
	InstancePID    int       `json:"instancePid"`
	NewInstancePID int       `json:"newInstancePid,omitempty"`
	AcceptedAt     time.Time `json:"acceptedAt"`
	DrainDeadline  string    `json:"drainDeadline"`
	Message        string    `json:"message,omitempty"`
}

var restartRequestMu sync.Mutex

func restartReceiptPath(runtimeDir string) string {
	return filepath.Join(runtimeDir, restartReceiptFile)
}

func loadRestartReceipt(runtimeDir string) (restartReceipt, bool) {
	raw, err := os.ReadFile(restartReceiptPath(runtimeDir))
	if err != nil {
		return restartReceipt{}, false
	}
	var receipt restartReceipt
	if json.Unmarshal(raw, &receipt) != nil || receipt.ID == "" {
		return restartReceipt{}, false
	}
	return receipt, true
}

func restartInProgress(status string) bool {
	switch status {
	case "accepted", "draining", "recovering", "restarted":
		return true
	}
	return false
}

// foregroundSupervisor reports whether a MUXLIO_DAEMON=0 process is owned by a
// supervisor that will restart it. launchd keeps the service alive, so shutdown
// alone yields a new instance; a bare foreground process has no such owner and
// must not terminate itself expecting recovery.
func foregroundSupervisor(plistPath string, supervised bool) (string, string) {
	if !supervised {
		return "", "this foreground process is not supervised; stop and start it with the operator procedure"
	}
	exe, err := os.Executable()
	if err != nil {
		return "", "this foreground deployment's supervisor could not be verified"
	}
	raw, err := os.ReadFile(plistPath)
	if err != nil {
		return "", "this foreground deployment has no installed supervisor configuration"
	}
	body := string(raw)
	if !strings.Contains(body, "<key>KeepAlive</key>") || !strings.Contains(body, "<true/>") {
		return "", "the installed supervisor is not configured to restart this service"
	}
	if !strings.Contains(body, filepath.Base(exe)) {
		return "", "the installed supervisor configuration does not own this service binary"
	}
	return "launchd", ""
}

func launchdPlistPath() string {
	home := os.Getenv("HOME")
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	return filepath.Join(home, "Library", "LaunchAgents", "io.muxlio.service.plist")
}

// probeRestartSupervisor is replaced in tests; production reads the deployment
// lifecycle owner from the environment and the installed supervisor state.
var probeRestartSupervisor = func() (string, string) {
	switch owner := strings.TrimSpace(os.Getenv("MUXLIO_DAEMON")); owner {
	case "1":
		return "daemon", ""
	case "0":
		return foregroundSupervisor(launchdPlistPath(), os.Getppid() == 1)
	default:
		return "", "this foreground or externally managed deployment does not expose a restart owner"
	}
}

// serviceRestartUI exposes the operator-only restart operation. baseline is the
// configuration as loaded at startup, before the server pins workspace
// identities; comparing against it keeps pinned values from looking like
// operator edits. active carries the resolved runtime directory and deadlines.
func serviceRestartUI(next http.Handler, active, baseline *serviceConfig, token, activeWorkerToken string, activeExecutions func() int, requestShutdown func()) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/system/restart" {
			next.ServeHTTP(w, r)
			return
		}
		if r.Method != http.MethodPost && r.Method != http.MethodGet {
			w.Header().Set("Allow", "GET, POST")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		provided := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if token == "" || len(provided) != len(token) || subtle.ConstantTimeCompare([]byte(provided), []byte(token)) != 1 {
			http.Error(w, "operator authorization required", http.StatusUnauthorized)
			return
		}
		if active == nil {
			http.Error(w, "restart unavailable: this standalone deployment does not manage its own lifecycle", http.StatusConflict)
			return
		}
		if r.Method == http.MethodGet {
			receipt, ok := loadRestartReceipt(active.RuntimeDir)
			if !ok {
				http.Error(w, "no restart operation", http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(receipt)
			return
		}
		if owner, detail := probeRestartSupervisor(); owner == "" {
			http.Error(w, "restart unavailable: "+detail, http.StatusConflict)
			return
		}
		candidate, err := loadServiceConfig(active.configPath)
		if err != nil {
			http.Error(w, "restart rejected: configuration is invalid: "+diagnostic.Redact(err.Error()), http.StatusConflict)
			return
		}
		if err := checkServiceRuntimeActivation(candidate); err != nil {
			http.Error(w, "restart rejected: "+err.Error(), http.StatusConflict)
			return
		}
		if err := validateListenConfig(candidate.Addr, candidate.TLSCert, candidate.TLSKey); err != nil {
			http.Error(w, "restart rejected: listener configuration is invalid: "+err.Error(), http.StatusConflict)
			return
		}
		candidateToken := loadToken("", "")
		if candidateToken == "" {
			candidateToken = readConfiguredAuthToken(active.configPath)
		}
		if candidateToken != token {
			http.Error(w, "restart unavailable: authentication configuration changed; use the supported operator procedure", http.StatusConflict)
			return
		}
		candidateWorkerToken := strings.TrimSpace(os.Getenv("MUXLIO_WORKER_TOKEN"))
		if candidateWorkerToken == "" {
			candidateWorkerToken = readConfiguredWorkerToken(active.configPath)
		}
		if candidateWorkerToken != activeWorkerToken {
			http.Error(w, "restart unavailable: worker authentication configuration changed; use the supported operator procedure", http.StatusConflict)
			return
		}
		comparisonBase, comparisonCandidate := *active, candidate
		if baseline != nil {
			comparisonBase = *baseline
		}
		// Credentials are compared by their resolved values above; the shared
		// comparator only knows how to flag credential *sources*, which would
		// reject every generated or environment-provided token.
		comparisonBase.Token, comparisonCandidate.Token = "", ""
		comparisonBase.TokenFile, comparisonCandidate.TokenFile = "", ""
		if changed := compareServiceConfigs(comparisonBase, comparisonCandidate, sha256.Sum256([]byte(token)), true, sha256.Sum256([]byte(activeWorkerToken)), activeWorkerToken != ""); len(changed) > 0 {
			http.Error(w, "restart unavailable: configuration changes require the supported operator procedure: "+strings.Join(changed, ", "), http.StatusConflict)
			return
		}
		restartRequestMu.Lock()
		defer restartRequestMu.Unlock()
		if prior, ok := loadRestartReceipt(active.RuntimeDir); ok && restartInProgress(prior.Status) {
			http.Error(w, "restart already in progress", http.StatusConflict)
			return
		}
		activeCount := activeExecutions()
		// The server's existing drain deadline bounds admission and worker shutdown.
		id := time.Now().UTC().Format("20060102T150405.000000000")
		receipt := restartReceipt{ID: id, Status: "accepted", InstancePID: os.Getpid(), AcceptedAt: time.Now().UTC(), DrainDeadline: active.drainDeadline().String(), Message: "active work will drain; uncertain attempts may require reconciliation"}
		if err := writeRestartReceipt(active.RuntimeDir, receipt); err != nil {
			http.Error(w, "restart rejected: could not persist receipt", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(map[string]any{"operation": receipt, "activeExecutions": activeCount, "status": "accepted"})
		go requestShutdown()
	})
}

func writeRestartReceipt(runtimeDir string, receipt restartReceipt) error {
	raw, err := json.Marshal(receipt)
	if err != nil {
		return err
	}
	path := restartReceiptPath(runtimeDir)
	if err := os.MkdirAll(runtimeDir, 0700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// updateRestartReceipt advances a persisted receipt. Terminal outcomes are never
// downgraded so a late writer cannot erase an observed result.
func updateRestartReceipt(runtimeDir, status, message string) {
	receipt, ok := loadRestartReceipt(runtimeDir)
	if !ok {
		return
	}
	switch receipt.Status {
	case "ready", "failed":
		return
	}
	receipt.Status, receipt.Message = status, boundedRestartMessage(message)
	if status == "recovering" || status == "ready" {
		receipt.NewInstancePID = os.Getpid()
	}
	_ = writeRestartReceipt(runtimeDir, receipt)
}

// advanceRestartReceipt moves a receipt forward only when the recorded status
// is still part of the restart flow and the recorder is a different instance
// from the one that accepted the restart.
func advanceRestartReceipt(runtimeDir string, from []string, status, message string) {
	receipt, ok := loadRestartReceipt(runtimeDir)
	if !ok || receipt.InstancePID == os.Getpid() {
		return
	}
	for _, prior := range from {
		if receipt.Status == prior {
			updateRestartReceipt(runtimeDir, status, message)
			return
		}
	}
}

// markRestartOutcome records controller results for a restart the UI accepted.
func markRestartOutcome(c serviceConfig, status, message string) {
	if prior, ok := loadRestartReceipt(c.RuntimeDir); ok && restartInProgress(prior.Status) {
		updateRestartReceipt(c.RuntimeDir, status, message)
	}
}

func boundedRestartMessage(message string) string {
	if len(message) > 256 {
		return message[:256]
	}
	return message
}
