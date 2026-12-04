import { z } from 'zod';

/** Versioned decision port value from `decision-systemone`. */
export const decisionResultSchema = z.object({
  version: z.literal('1'),
  provider: z.string(),
  requestedModel: z.string(),
  reportedModel: z.string().optional(),
  upstreamProvider: z.string().optional(),
  requestId: z.string().optional(),
  answers: z.record(z.string(), z.lazy(() => answerSchema)),
});

const probabilitiesSchema = z.record(z.string(), z.union([z.number(), z.string()]));

const noulAnswerSchema = z.object({
  type: z.literal('noul'),
  noul: z.union([z.number(), z.string()]),
  probabilities: probabilitiesSchema.optional(),
  confidence: z.union([z.number(), z.string()]).optional(),
});

const choiceAnswerSchema = z.object({
  type: z.literal('choice'),
  choice: z.string(),
  probabilities: probabilitiesSchema.optional(),
  confidence: z.union([z.number(), z.string()]).optional(),
});

const scoreAnswerSchema = z.object({
  type: z.literal('score'),
  score: z.union([z.number(), z.string()]),
  legend: z.record(z.string(), z.string()).optional(),
  probabilities: probabilitiesSchema.optional(),
  confidence: z.union([z.number(), z.string()]).optional(),
});

const refusalAnswerSchema = z.object({
  type: z.literal('refusal'),
});

export const answerSchema = z.discriminatedUnion('type', [
  noulAnswerSchema,
  choiceAnswerSchema,
  scoreAnswerSchema,
  refusalAnswerSchema,
]);

export type DecisionResult = z.infer<typeof decisionResultSchema>;
export type Answer = z.infer<typeof answerSchema>;
export type NoulAnswer = z.infer<typeof noulAnswerSchema>;
export type ChoiceAnswer = z.infer<typeof choiceAnswerSchema>;
export type ScoreAnswer = z.infer<typeof scoreAnswerSchema>;
export type RefusalAnswer = z.infer<typeof refusalAnswerSchema>;

export function isRefusal(answer: Answer): answer is RefusalAnswer {
  return answer.type === 'refusal';
}

export function isNoulAnswer(answer: Answer): answer is NoulAnswer {
  return answer.type === 'noul';
}

export function isChoiceAnswer(answer: Answer): answer is ChoiceAnswer {
  return answer.type === 'choice';
}

export function isScoreAnswer(answer: Answer): answer is ScoreAnswer {
  return answer.type === 'score';
}

/** Parse a single answer with the shared discriminated schema. */
export function narrowAnswer(value: unknown): Answer {
  return answerSchema.parse(value);
}

export function numericField(value: number | string | undefined): number | undefined {
  if (value === undefined) return undefined;
  const n = typeof value === 'number' ? value : Number(value);
  return Number.isFinite(n) ? n : undefined;
}