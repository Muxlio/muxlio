import { task, type RetryPolicy, type TaskDef } from '../../muxlio-sdk/src/index.js';
import { decisionResultSchema } from './types.js';

export type QuestionMap = Record<
  string,
  | { type: 'noul'; instructions: string; criteria?: { true: string; false: string } }
  | { type: 'choice'; instructions: string; criteria: Record<string, string> }
  | { type: 'score'; instructions: string; criteria: string[] }
>;

export const defaultDecisionRetry: RetryPolicy = {
  maxAttempts: 2,
  effect: 'retryable',
  backoffSeconds: 2,
  maxBackoffSeconds: 30,
};

export interface DecisionTaskOptions {
  task: string;
  provider: string;
  model?: string;
  questions: QuestionMap;
  retry?: RetryPolicy;
  timeoutSeconds?: number;
}

/** Reusable `decision-systemone` task with empty workspace and explicit retry policy. */
export function decisionTask(opts: DecisionTaskOptions): TaskDef<{ decision: typeof decisionResultSchema }> {
  const params: Record<string, unknown> = {
    provider: opts.provider,
    questions: opts.questions,
  };
  if (opts.model) params.model = opts.model;
  return task({
    executor: 'decision-systemone',
    workspaceMode: 'empty',
    task: opts.task,
    params,
    outputs: { decision: decisionResultSchema },
    retry: opts.retry ?? defaultDecisionRetry,
    timeoutSeconds: opts.timeoutSeconds,
  });
}

/** Shared execute-node fields for symbolic `defineWorkflow` examples. */
export function decisionExecuteFields(opts: DecisionTaskOptions) {
  const params: Record<string, unknown> = {
    provider: opts.provider,
    questions: opts.questions,
  };
  if (opts.model) params.model = opts.model;
  return {
    executor: 'decision-systemone' as const,
    workspaceMode: 'empty' as const,
    task: opts.task,
    params,
    retry: opts.retry ?? defaultDecisionRetry,
    timeoutSeconds: opts.timeoutSeconds,
    outputs: { decision: { mime: 'application/json' } },
  };
}