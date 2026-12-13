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
interface RuntimeConfigEnvOverride {
  envVar: string;
  field: string;
  applied: boolean;
}
interface RuntimeConfigSource {
  mode: string;
  configPath?: string;
  configPathSource: string;
  fileExists: boolean;
  fileStatus: string;
  fileError?: string;
  envOverrides: RuntimeConfigEnvOverride[];
  fieldProvenance: Record<string, string>;
}
interface RuntimeConfigWorkspaceSummary {
  workspaceId: string;
  workerId: string;
  path: string;
  aliases?: string[];
  digestConfigured: boolean;
  digest?: string;
}
interface WorkspaceCatalogEntry {
  workspaceId: string;
  workerId?: string;
  ownerWorker?: string;
  aliases?: string[];
  aliasesOmitted?: number;
  digestConfigured?: boolean;
  digest?: string;
  ownerConnected?: boolean;
  status: string;
}
interface WorkspaceCatalogPage {
  workspaces: WorkspaceCatalogEntry[];
  observedAt: string;
  offset?: number;
  nextOffset?: number;
  hasMore?: boolean;
  limit?: number;
}
interface RuntimeConfigExecutorSummary {
  name: string;
  allow?: boolean;
  timeoutSeconds?: number;
  executablePath?: string;
  executableSha256?: string;
  sessionConfigRevision?: string;
  authorizationMode?: string;
  workspaceWrite?: boolean;
  network?: string;
  isolation?: string;
  envKeys?: string[];
  secretHandles?: string[];
}
interface RuntimeConfigEnvironmentProfileSummary {
  name: string;
  runtime: string;
  baseWorkload?: string;
  kits?: string[];
  allowedCapabilities?: string[];
  isolationBackends?: string[];
  supervisorIsolation?: string;
  networkMode?: string;
  providerCredentialKeys?: string[];
  workerEnvKeys?: string[];
}
interface RuntimeConfigEffective {
  addr: string;
  runtimeDir: string;
  agentHome?: string;
  adaptersDir?: string;
  uiDir?: string;
  workspaces: RuntimeConfigWorkspaceSummary[];
  capabilities: string[];
  workerCapacity?: number;
  attemptTimeoutSeconds: number;
  effectiveAttemptTimeout: string;
  shutdownGracePeriodSeconds?: number;
  effectiveShutdownGrace: string;
  isolationBackends: string[];
  admission: {
    configured: boolean;
    globalCap?: number;
    perRunCap?: number;
    executorCaps?: Record<string, number>;
    keyCaps?: Record<string, number>;
    providerCaps?: Record<string, number>;
    providerRates?: Record<string, { burst: number; perSecond: number }>;
    executors?: Record<string, { executorKey?: string; slots?: number; operatorKey?: string; providerKey?: string }>;
  };
  executors: RuntimeConfigExecutorSummary[];
  environmentProfiles: RuntimeConfigEnvironmentProfileSummary[];
  protectedProfiles: { configured: boolean; count: number; redacted: boolean };
  workerEnv: { configured: boolean; keys: string[] };
  auth: {
    tokenConfigured: boolean;
    tokenSource: string;
    tokenFileConfigured: boolean;
    workerTokenConfigured: boolean;
    scopedGrantsCount: number;
    tlsEnabled: boolean;
    tlsCertConfigured: boolean;
    tlsKeyConfigured: boolean;
  };
  mcp: {
    configured: boolean;
    listen?: string;
    tlsEnabled: boolean;
    tokenFileConfigured: boolean;
    allowOrigins?: string[];
  };
}
interface RuntimeConfigValidationCheck {
  name: string;
  scope: string;
  status: string;
  message: string;
}
interface RuntimeConfigValidationGroup {
  status: string;
  summary: string;
  checks: RuntimeConfigValidationCheck[];
}
interface RuntimeConfigSnapshot {
  serviceVersion: string;
  startedAt: string;
  deploymentMode: string;
  observedAt: string;
  source: RuntimeConfigSource;
  effective: RuntimeConfigEffective;
  comparison: {
    status: string;
    unappliedChanges: boolean;
    changedSections: string[];
    summary: string;
  };
  validation: {
    static: RuntimeConfigValidationGroup;
    runtime: RuntimeConfigValidationGroup;
  };
  observed: {
    observedAt: string;
    uptimeSeconds: number;
    registeredWorkers: number;
    connectedWorkers: number;
    drainingWorkers: number;
    totalCapacity: number;
    activeAssignments: number;
    subsystems: Array<{
      name: string;
      status: string;
      consecutiveFailures?: number;
      latestFailure?: string;
    }>;
  };
}

