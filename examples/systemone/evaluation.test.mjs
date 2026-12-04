import test from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { fileURLToPath } from 'node:url';
import { dirname, join } from 'node:path';
import {
  decisionResultSchema,
  isNoulAnswer,
  isChoiceAnswer,
  numericField,
} from './types.ts';

const here = dirname(fileURLToPath(import.meta.url));

function brierBinary(predicted, label) {
  return (predicted - label) ** 2;
}

test('fixture-backed calibration metrics stay reproducible offline', () => {
  const labeled = JSON.parse(readFileSync(join(here, 'fixtures/labeled.json'), 'utf8'));
  const response = decisionResultSchema.parse(
    JSON.parse(readFileSync(join(here, 'fixtures/ollama-tev1-mixed.response.json'), 'utf8')),
  );
  const case1 = labeled.find((c) => c.id === 'case-1');
  assert.ok(case1);

  const isBug = response.answers.is_bug;
  assert.ok(isNoulAnswer(isBug));
  const p = numericField(isBug.noul);
  assert.ok(p !== undefined && p >= case1.expected.is_bug.noulMin);

  const category = response.answers.category;
  assert.ok(isChoiceAnswer(category));
  assert.equal(category.choice, case1.expected.category.choice);
  if (category.probabilities) {
    const chosen = numericField(category.probabilities[category.choice]);
    assert.ok(chosen !== undefined);
    const brier = brierBinary(chosen, 1);
    assert.ok(brier >= 0 && brier <= 1);
  }

  const rawResponse = JSON.parse(
    readFileSync(
      join(here, '../../muxlio-adapters/cmd/decision-systemone/testdata/ollama-tev1-mixed.response.json'),
      'utf8',
    ),
  );
  const inputTokens = rawResponse.usage?.input_tokens;
  const outputTokens = rawResponse.usage?.output_tokens;
  assert.equal(inputTokens, 434);
  assert.equal(outputTokens, 0);
});