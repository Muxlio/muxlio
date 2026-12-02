/** Coordinator accounting contract. Totals are decimal strings, never inferred
 * from credits or context windows. Null means unavailable; "0" is a reading. */
type AccountingTotal = string | null;
interface AccountingMeasureSummary {
  completeness?: string;
  knownSubtotal?: AccountingTotal;
  effectiveTotal?: AccountingTotal;
  collectedSubtotal?: AccountingTotal;
  estimatedFallbackSubtotal?: AccountingTotal;
  evidence?: { collected?: string[] };
  unknownAttempts?: number;
  pendingAttempts?: number;
  attempts?: { complete?: number; partial?: number; unknown?: number; pending?: number; inapplicable?: number };
}
interface AccountingSummary {
  referenceValue?: AccountingMeasureSummary & { methods?: string[] };
  tokens?: AccountingMeasureSummary;
  tokenDimensions?: Record<string, AccountingMeasureSummary>;
  credits?: { provider: string; unit: string; value: AccountingMeasureSummary }[];
  costs?: { currency: string; basis: string; value: AccountingMeasureSummary }[];
  unattributed?: Record<string, AccountingMeasureSummary>;
}
interface UsagePresentationOptions {
  attemptCount?: number;
  runState?: string;
  runError?: unknown;
}
interface SessionCacheCoverageView {
  compatibleTurns: number;
  totalTurns: number;
  unavailableTurns: number;
  compatibleInputTokens: AccountingTotal;
  compatibleCacheReadTokens: AccountingTotal;
  uncachedInputSubtotal: AccountingTotal;
  hitRate: AccountingTotal;
}
interface SessionTurnObservabilityView {
  turnNumber: number;
  attemptId: string;
  activationId: string;
  mode: string;
  executor?: string;
  workerId?: string;
  providerCompleted: boolean;
  notStarted?: boolean;
  outputValidated: boolean;
  servedModel?: string;
  inputTokens: AccountingTotal;
  uncachedInputTokens: AccountingTotal;
  cacheReadTokens: AccountingTotal;
  cacheWriteTokens: AccountingTotal;
  outputTokens: AccountingTotal;
  queueDurationMs: number | null;
  timeToFirstOutputMs: number | null;
  executionDurationMs: number | null;
  wallDurationMs: number | null;
}
interface SessionGenerationAttribution {
  logicalKey: string;
  affinityId?: string;
  policy?: string;
  generation: number;
  state?: string;
  reason?: string;
  selectedExecutor?: string;
  ownerWorker?: string;
  providerSessionRef?: string;
  modelsObserved: string[];
  turnCount: number;
  replayedReceipts: number;
  cacheCoverage: SessionCacheCoverageView;
  accounting?: AccountingSummary;
  turns: SessionTurnObservabilityView[];
}
interface RunSessionsPayload {
  runId: string;
  bindings: any[];
  receipts: any[];
  attributions: SessionGenerationAttribution[];
}

