package api

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"github.com/muxlio/muxlio-adapters/accounting"
	"github.com/muxlio/muxlio-adapters/contract"
	"github.com/muxlio/muxlio-core/internal/state"
)

type runSessionsResponse struct {
	RunID        string                     `json:"runId"`
	Bindings     []state.SessionBinding     `json:"bindings"`
	Receipts     []state.SessionTurnReceipt `json:"receipts"`
	Attributions []SessionGenerationSummary `json:"attributions"`
}

// SessionCacheCoverage reports prompt-cache hit metrics strictly over turns
// where both total input and cacheRead were reported. Unavailable turns are
// excluded rather than treated as zero.
type SessionCacheCoverage struct {
	CompatibleTurns           int     `json:"compatibleTurns"`
	TotalTurns                int     `json:"totalTurns"`
	UnavailableTurns          int     `json:"unavailableTurns"`
	CompatibleInputTokens     *string `json:"compatibleInputTokens"`
	CompatibleCacheReadTokens *string `json:"compatibleCacheReadTokens"`
	UncachedInputSubtotal     *string `json:"uncachedInputSubtotal"`
	HitRate                   *string `json:"hitRate"`
}

// SessionTurnObservability summarizes timing, token breakdown, and continuity
// outcome for one deduplicated turn within a session generation.
type SessionTurnObservability struct {
	TurnNumber          int     `json:"turnNumber"`
	AttemptID           string  `json:"attemptId"`
	ActivationID        string  `json:"activationId"`
	Mode                string  `json:"mode"`
	Executor            string  `json:"executor,omitempty"`
	WorkerID            string  `json:"workerId,omitempty"`
	ProviderCompleted   bool    `json:"providerCompleted"`
	NotStarted          bool    `json:"notStarted,omitempty"`
	OutputValidated     bool    `json:"outputValidated"`
	ServedModel         string  `json:"servedModel,omitempty"`
	InputTokens         *string `json:"inputTokens"`
	UncachedInputTokens *string `json:"uncachedInputTokens"`
	CacheReadTokens     *string `json:"cacheReadTokens"`
	CacheWriteTokens    *string `json:"cacheWriteTokens"`
	OutputTokens        *string `json:"outputTokens"`
	QueueDurationMs     *int64  `json:"queueDurationMs"`
	TimeToFirstOutputMs *int64  `json:"timeToFirstOutputMs"`
	ExecutionDurationMs *int64  `json:"executionDurationMs"`
	WallDurationMs      *int64  `json:"wallDurationMs"`
}

// SessionGenerationSummary attributes deduplicated attempt accounting, model
// history, cache coverage, and timing to (logicalKey, sessionGeneration).
type SessionGenerationSummary struct {
	LogicalKey         string                       `json:"logicalKey"`
	AffinityID         string                       `json:"affinityId,omitempty"`
	Policy             string                       `json:"policy,omitempty"`
	Generation         int                          `json:"generation"`
	State              string                       `json:"state,omitempty"`
	Reason             string                       `json:"reason,omitempty"`
	SelectedExecutor   string                       `json:"selectedExecutor,omitempty"`
	OwnerWorker        string                       `json:"ownerWorker,omitempty"`
	ProviderSessionRef string                       `json:"providerSessionRef,omitempty"`
	ModelsObserved     []string                     `json:"modelsObserved"`
	TurnCount          int                          `json:"turnCount"`
	ReplayedReceipts   int                          `json:"replayedReceipts"`
	CacheCoverage      SessionCacheCoverage         `json:"cacheCoverage"`
	Accounting         accounting.AccountingSummary `json:"accounting"`
	Turns              []SessionTurnObservability   `json:"turns"`
}

type resetSessionRequest struct {
	LogicalKey string `json:"logicalKey"`
	Reason     string `json:"reason"`
}

func redactProviderSessionRef(handle *contract.SessionHandle) string {
	if handle == nil || handle.ID == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(handle.ID))
	return "sessref:" + hex.EncodeToString(sum[:6])
}

func collectedCountString(m contract.Measure[contract.Count]) (string, bool) {
	if m.Collected != nil && m.Collected.Value != "" {
		return string(m.Collected.Value), true
	}
	return "", false
}

func sumAttemptDimension(acc *contract.Accounting, pick func(contract.TokenMeasures) contract.Measure[contract.Count]) (*string, bool) {
	if acc == nil || len(acc.Entries) == 0 {
		return nil, false
	}
	total := new(big.Int)
	anyPresent := false
	for _, entry := range acc.Entries {
		if entry.Tokens == nil {
			return nil, false
		}
		val, ok := collectedCountString(pick(*entry.Tokens))
		if !ok {
			return nil, false
		}
		n, ok := new(big.Int).SetString(val, 10)
		if !ok || n.Sign() < 0 {
			return nil, false
		}
		total.Add(total, n)
		anyPresent = true
	}
	if !anyPresent {
		return nil, false
	}
	s := total.String()
	return &s, true
}

func computeUncachedTokens(inputStr, cacheReadStr, cacheWriteStr *string) *string {
	if inputStr == nil || cacheReadStr == nil || cacheWriteStr == nil {
		return nil
	}
	inVal, ok1 := new(big.Int).SetString(*inputStr, 10)
	crVal, ok2 := new(big.Int).SetString(*cacheReadStr, 10)
	cwVal, ok3 := new(big.Int).SetString(*cacheWriteStr, 10)
	if !ok1 || !ok2 || !ok3 {
		return nil
	}
	sumCached := new(big.Int).Add(crVal, cwVal)
	if sumCached.Cmp(inVal) > 0 {
		return nil
	}
	uncached := new(big.Int).Sub(inVal, sumCached).String()
	return &uncached
}

func formatHitRate(cacheRead, totalInput *big.Int) *string {
	if cacheRead == nil || totalInput == nil || totalInput.Sign() <= 0 {
		return nil
	}
	// Exact half-even rounding at 6 decimal places.
	r := new(big.Rat).SetFrac(cacheRead, totalInput)
	scale := big.NewInt(1_000_000)
	n := new(big.Int).Mul(r.Num(), scale)
	q, rem := new(big.Int).QuoRem(n, r.Denom(), new(big.Int))
	twice := new(big.Int).Lsh(rem, 1)
	cmp := twice.Cmp(r.Denom())
	if cmp > 0 || (cmp == 0 && q.Bit(0) == 1) {
		q.Add(q, big.NewInt(1))
	}
	s := q.String()
	if len(s) <= 6 {
		s = strings.Repeat("0", 7-len(s)) + s
	}
	whole, frac := s[:len(s)-6], strings.TrimRight(s[len(s)-6:], "0")
	out := whole
	if frac != "" {
		out += "." + frac
	}
	return &out
}

func buildSessionAttributions(bindings []state.SessionBinding, receipts []state.SessionTurnReceipt, attempts []state.ExecutionAttempt) []SessionGenerationSummary {
	attemptByID := make(map[string]state.ExecutionAttempt, len(attempts))
	for _, a := range attempts {
		attemptByID[a.ID] = a
	}
	bindingByKey := make(map[string]state.SessionBinding, len(bindings))
	for _, b := range bindings {
		bindingByKey[b.LogicalKey] = b
	}

	type genKey struct {
		logicalKey string
		generation int
	}
	type genBucket struct {
		key        genKey
		turnsByNum map[int]state.SessionTurnReceipt
		seenIDs    map[string]bool
		replayed   int
	}

	var order []genKey
	buckets := make(map[genKey]*genBucket)
	ensureBucket := func(k genKey) *genBucket {
		if b, ok := buckets[k]; ok {
			return b
		}
		b := &genBucket{
			key:        k,
			turnsByNum: make(map[int]state.SessionTurnReceipt),
			seenIDs:    make(map[string]bool),
		}
		buckets[k] = b
		order = append(order, k)
		return b
	}

	for _, b := range bindings {
		ensureBucket(genKey{logicalKey: b.LogicalKey, generation: b.Generation})
	}
	for _, rc := range receipts {
		lk := rc.LogicalKey
		if lk == "" {
			lk = "stateless:" + rc.ActivationID
		}
		b := ensureBucket(genKey{logicalKey: lk, generation: rc.SessionGeneration})
		if b.seenIDs[rc.AttemptID] {
			b.replayed++
			continue
		}
		b.seenIDs[rc.AttemptID] = true
		turnNum := rc.TurnNumber
		if turnNum <= 0 {
			turnNum = len(b.turnsByNum) + 1
		}
		existing, exists := b.turnsByNum[turnNum]
		if exists {
			b.replayed++
			// Prefer a confirmed provider-completed turn receipt over an unstarted/failed retry.
			if !existing.ProviderCompleted && rc.ProviderCompleted {
				b.turnsByNum[turnNum] = rc
			}
			continue
		}
		b.turnsByNum[turnNum] = rc
	}

	sort.Slice(order, func(i, j int) bool {
		if order[i].logicalKey != order[j].logicalKey {
			return order[i].logicalKey < order[j].logicalKey
		}
		return order[i].generation < order[j].generation
	})

	out := make([]SessionGenerationSummary, 0, len(order))
	for _, k := range order {
		bucket := buckets[k]
		bMeta, hasBinding := bindingByKey[k.logicalKey]
		summary := SessionGenerationSummary{
			LogicalKey:       k.logicalKey,
			Generation:       k.generation,
			ModelsObserved:   []string{},
			ReplayedReceipts: bucket.replayed,
			Turns:            []SessionTurnObservability{},
		}
		if hasBinding {
			summary.AffinityID = bMeta.AffinityID
			summary.Policy = bMeta.Policy
			summary.SelectedExecutor = bMeta.SelectedExecutor
			if bMeta.Generation == k.generation {
				summary.State = bMeta.State
				summary.Reason = bMeta.Reason
				summary.OwnerWorker = bMeta.OwnerWorker
				summary.ProviderSessionRef = redactProviderSessionRef(bMeta.Handle)
			} else {
				summary.State = state.SessionBindingInvalidated
				for _, inv := range bMeta.InvalidatedGenerations {
					if inv.Generation == k.generation {
						summary.Reason = inv.Reason
						break
					}
				}
			}
		}

		turnNums := make([]int, 0, len(bucket.turnsByNum))
		for tn := range bucket.turnsByNum {
			turnNums = append(turnNums, tn)
		}
		sort.Ints(turnNums)

		var views []accounting.AttemptView
		modelSet := make(map[string]bool)
		compatibleInput := new(big.Int)
		compatibleCacheRead := new(big.Int)
		uncachedSubtotal := new(big.Int)
		anyUncached := false
		compatibleTurns := 0
		unavailableTurns := 0

		for _, tn := range turnNums {
			rc := bucket.turnsByNum[tn]
			att, hasAtt := attemptByID[rc.AttemptID]
			var acc *contract.Accounting
			attState := "succeeded"
			if hasAtt {
				acc = att.Accounting
				if att.State != "" {
					attState = att.State
				}
			}
			views = append(views, accounting.AttemptView{State: attState, Accounting: acc})

			var servedModel string
			if acc != nil {
				for _, m := range acc.Models {
					if m.Role == "served" && m.ID != "" {
						servedModel = m.ID
						modelSet[m.ID] = true
					}
				}
				if servedModel == "" && len(acc.Models) > 0 && acc.Models[0].ID != "" {
					servedModel = acc.Models[0].ID
					modelSet[servedModel] = true
				}
			}
			inTok, okIn := sumAttemptDimension(acc, func(tm contract.TokenMeasures) contract.Measure[contract.Count] { return tm.Input })
			crTok, okCR := sumAttemptDimension(acc, func(tm contract.TokenMeasures) contract.Measure[contract.Count] { return tm.CacheRead })
			cwTok, _ := sumAttemptDimension(acc, func(tm contract.TokenMeasures) contract.Measure[contract.Count] { return tm.CacheWrite })
			outTok, _ := sumAttemptDimension(acc, func(tm contract.TokenMeasures) contract.Measure[contract.Count] { return tm.Output })
			uncachedTok := computeUncachedTokens(inTok, crTok, cwTok)

			if okIn && okCR {
				inBig, _ := new(big.Int).SetString(*inTok, 10)
				crBig, _ := new(big.Int).SetString(*crTok, 10)
				if crBig.Cmp(inBig) <= 0 {
					compatibleInput.Add(compatibleInput, inBig)
					compatibleCacheRead.Add(compatibleCacheRead, crBig)
					compatibleTurns++
				} else {
					unavailableTurns++
				}
			} else {
				unavailableTurns++
			}
			if uncachedTok != nil {
				if uBig, ok := new(big.Int).SetString(*uncachedTok, 10); ok {
					uncachedSubtotal.Add(uncachedSubtotal, uBig)
					anyUncached = true
				}
			}

			var queueMs, ttfoMs, execMs, wallMs *int64
			if hasAtt {
				if att.WorkerStartedAt != nil && !att.StartedAt.IsZero() && !att.WorkerStartedAt.Before(att.StartedAt) {
					v := att.WorkerStartedAt.Sub(att.StartedAt).Milliseconds()
					queueMs = &v
				}
				if rc.FirstOutputAt != nil && att.WorkerStartedAt != nil && !rc.FirstOutputAt.Before(*att.WorkerStartedAt) {
					v := rc.FirstOutputAt.Sub(*att.WorkerStartedAt).Milliseconds()
					ttfoMs = &v
				}
				if att.ExecutionDurationMS != nil {
					v := *att.ExecutionDurationMS
					execMs = &v
				} else if !att.FinishedAt.IsZero() && att.WorkerStartedAt != nil && !att.FinishedAt.Before(*att.WorkerStartedAt) {
					v := att.FinishedAt.Sub(*att.WorkerStartedAt).Milliseconds()
					execMs = &v
				}
				if !att.FinishedAt.IsZero() && !att.StartedAt.IsZero() && !att.FinishedAt.Before(att.StartedAt) {
					v := att.FinishedAt.Sub(att.StartedAt).Milliseconds()
					wallMs = &v
				}
			}
			if summary.ProviderSessionRef == "" && rc.Handle != nil {
				summary.ProviderSessionRef = redactProviderSessionRef(rc.Handle)
			}
			summary.Turns = append(summary.Turns, SessionTurnObservability{
				TurnNumber:          tn,
				AttemptID:           rc.AttemptID,
				ActivationID:        rc.ActivationID,
				Mode:                rc.Mode,
				Executor:            rc.Executor,
				WorkerID:            rc.WorkerID,
				ProviderCompleted:   rc.ProviderCompleted,
				NotStarted:          rc.NotStarted,
				OutputValidated:     rc.OutputValidated,
				ServedModel:         servedModel,
				InputTokens:         inTok,
				UncachedInputTokens: uncachedTok,
				CacheReadTokens:     crTok,
				CacheWriteTokens:    cwTok,
				OutputTokens:        outTok,
				QueueDurationMs:     queueMs,
				TimeToFirstOutputMs: ttfoMs,
				ExecutionDurationMs: execMs,
				WallDurationMs:      wallMs,
			})
		}

		for m := range modelSet {
			summary.ModelsObserved = append(summary.ModelsObserved, m)
		}
		sort.Strings(summary.ModelsObserved)
		summary.TurnCount = len(summary.Turns)

		cov := SessionCacheCoverage{
			CompatibleTurns:  compatibleTurns,
			TotalTurns:       len(summary.Turns),
			UnavailableTurns: unavailableTurns,
		}
		if compatibleTurns > 0 {
			ci := compatibleInput.String()
			ccr := compatibleCacheRead.String()
			cov.CompatibleInputTokens = &ci
			cov.CompatibleCacheReadTokens = &ccr
			cov.HitRate = formatHitRate(compatibleCacheRead, compatibleInput)
		}
		if anyUncached {
			us := uncachedSubtotal.String()
			cov.UncachedInputSubtotal = &us
		}
		summary.CacheCoverage = cov

		if accSummary, err := accounting.SummarizeAccounting(views); err == nil {
			summary.Accounting = accSummary
		} else {
			summary.Accounting = accounting.AccountingSummary{
				Credits: []accounting.CreditSummary{},
				Costs:   []accounting.CostSummary{},
			}
		}
		out = append(out, summary)
	}
	return out
}

func handleGetRunSessions(w http.ResponseWriter, r *http.Request, store state.Store, runID string) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeError(w, http.StatusMethodNotAllowed, CodeMethodNotAllowed, "use GET")
		return
	}
	if _, err := runHeader(store, runID); err != nil {
		writeError(w, http.StatusNotFound, CodeNotFound, "run not found")
		return
	}
	bindings, err := store.ListSessionBindings(runID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, CodeStoreError, err.Error())
		return
	}
	receipts, err := store.ListSessionTurnReceipts(runID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, CodeStoreError, err.Error())
		return
	}
	attempts, err := store.ListExecutionAttempts(runID, "")
	if err != nil {
		writeError(w, http.StatusInternalServerError, CodeStoreError, err.Error())
		return
	}
	if bindings == nil {
		bindings = []state.SessionBinding{}
	}
	if receipts == nil {
		receipts = []state.SessionTurnReceipt{}
	}
	attributions := buildSessionAttributions(bindings, receipts, attempts)
	writeJSON(w, http.StatusOK, runSessionsResponse{
		RunID:        runID,
		Bindings:     bindings,
		Receipts:     receipts,
		Attributions: attributions,
	})
}

func handleResetRunSession(w http.ResponseWriter, r *http.Request, store state.Store, runID string) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeError(w, http.StatusMethodNotAllowed, CodeMethodNotAllowed, "use POST")
		return
	}
	if _, err := runHeader(store, runID); err != nil {
		writeError(w, http.StatusNotFound, CodeNotFound, "run not found")
		return
	}
	var req resetSessionRequest
	dec := json.NewDecoder(io.LimitReader(r.Body, 64<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, CodeInvalidJSON, err.Error())
		return
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		writeError(w, http.StatusBadRequest, CodeInvalidJSON, "request body must contain one JSON object")
		return
	}
	req.LogicalKey = strings.TrimSpace(req.LogicalKey)
	if req.LogicalKey == "" {
		writeError(w, http.StatusBadRequest, CodeBadRequest, "logicalKey is required")
		return
	}
	if len(req.Reason) > 1024 {
		writeError(w, http.StatusBadRequest, CodeBadRequest, "reason exceeds maximum length "+strconv.Itoa(1024))
		return
	}
	operatorID := CallerFromRequest(r).ID
	if operatorID == "" {
		operatorID = "operator"
	}
	updated, err := store.ResetSessionBinding(runID, req.LogicalKey, strings.TrimSpace(req.Reason), operatorID)
	if err != nil {
		if errors.Is(err, state.ErrSessionBindingNotFound) {
			writeError(w, http.StatusNotFound, CodeNotFound, err.Error())
			return
		}
		if errors.Is(err, state.ErrSessionBindingChanged) {
			writeError(w, http.StatusConflict, CodeSessionResetRejected, "session still has an active turn")
			return
		}
		writeError(w, http.StatusInternalServerError, CodeStoreError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"runId":   runID,
		"binding": updated,
	})
}
