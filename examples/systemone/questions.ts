import type { QuestionMap } from './decision-task.js';

/** Illustrative three-question bundle (matches bundled Ollama fixtures). */
export const mixedAssessmentQuestions: QuestionMap = {
  is_bug: {
    type: 'noul',
    instructions: 'Does the text describe a reproducible defect?',
  },
  category: {
    type: 'choice',
    instructions: 'Classify the report.',
    criteria: {
      bug: 'Broken behavior',
      feature: 'Missing capability',
      performance: 'Slowness',
      unknown: 'Insufficient detail',
    },
  },
  severity: {
    type: 'score',
    instructions: 'Estimate operational impact.',
    criteria: ['Negligible', 'Minor', 'Moderate', 'Major', 'Critical'],
  },
};

/** Single gate used for routing examples. */
export const gateQuestion: QuestionMap = {
  actionable: {
    type: 'noul',
    instructions: 'Is there enough detail to act without follow-up?',
    criteria: { true: 'Actionable', false: 'Needs clarification' },
  },
};

/** Per-item classification for concurrent collection runs. */
export const itemLabelQuestions: QuestionMap = {
  label: {
    type: 'choice',
    instructions: 'Choose the closest label.',
    criteria: {
      alpha: 'Category A',
      beta: 'Category B',
      other: 'Everything else',
    },
  },
};