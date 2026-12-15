import test from 'node:test';
import assert from 'node:assert/strict';
import { workflow, zodToJsonSchema } from '../dist/index.js';
import { z } from 'zod';

test('zod array min/max maps to JSON Schema bounds', () => {
  const schema = zodToJsonSchema(
    z.array(z.object({ id: z.string().min(1) })).min(1).max(20),
  );
  assert.equal(schema.minItems, 1);
  assert.equal(schema.maxItems, 20);
});

function matchesItemCount(schema, items) {
  return (schema.minItems == null || items.length >= schema.minItems)
    && (schema.maxItems == null || items.length <= schema.maxItems);
}

test('zod array length accepts only the exact item count', () => {
  const schema = zodToJsonSchema(z.array(z.string()).length(2));
  assert.equal(matchesItemCount(schema, []), false);
  assert.equal(matchesItemCount(schema, ['a']), false);
  assert.equal(matchesItemCount(schema, ['a', 'b']), true);
  assert.equal(matchesItemCount(schema, ['a', 'b', 'c']), false);
});

test('zod array length zero accepts only an empty array', () => {
  const schema = zodToJsonSchema(z.array(z.string()).length(0));
  assert.equal(schema.minItems, 0);
  assert.equal(schema.maxItems, 0);
  assert.equal(matchesItemCount(schema, []), true);
  assert.equal(matchesItemCount(schema, ['a']), false);
});

test('zod array length preserves conflicting min and max bounds', () => {
  const array = z.array(z.string()).length(2);
  const withMin = zodToJsonSchema(array.min(3));
  assert.equal(withMin.minItems, 3);
  assert.equal(withMin.maxItems, 2);

  const withMax = zodToJsonSchema(array.max(1));
  assert.equal(withMax.minItems, 2);
  assert.equal(withMax.maxItems, 1);

  // The contradictory bounds reject every item count, not just 2.
  for (const schema of [withMin, withMax]) {
    for (let count = 0; count <= 4; count += 1) {
      assert.equal(matchesItemCount(schema, Array(count).fill('a')), false);
    }
  }
});

test('zod array length tightens looser bounds regardless of chaining order', () => {
  const looserMinFirst = zodToJsonSchema(z.array(z.string()).min(1).length(2));
  assert.equal(looserMinFirst.minItems, 2);
  assert.equal(looserMinFirst.maxItems, 2);

  const looserMax = zodToJsonSchema(z.array(z.string()).length(2).max(5));
  assert.equal(looserMax.minItems, 2);
  assert.equal(looserMax.maxItems, 2);

  const conflictingMinFirst = zodToJsonSchema(z.array(z.string()).min(3).length(2));
  assert.equal(conflictingMinFirst.minItems, 3);
  assert.equal(conflictingMinFirst.maxItems, 2);

  const conflictingMaxFirst = zodToJsonSchema(z.array(z.string()).max(1).length(2));
  assert.equal(conflictingMaxFirst.minItems, 2);
  assert.equal(conflictingMaxFirst.maxItems, 1);
});

test('zod refinements preserve the underlying JSON Schema shape', () => {
  const schema = zodToJsonSchema(z.string().min(3).refine((value) => value.includes('@')));
  assert.deepEqual(schema, { type: 'string', minLength: 3 });
});

test('zod string regex and exact length map to JSON Schema pattern and bounds', () => {
  assert.deepEqual(zodToJsonSchema(z.string().regex(/^[a-z0-9._-]+$/)), {
    type: 'string',
    pattern: '^[a-z0-9._-]+$',
  });
  assert.deepEqual(zodToJsonSchema(z.string().length(5)), {
    type: 'string',
    minLength: 5,
    maxLength: 5,
  });
  assert.deepEqual(zodToJsonSchema(z.string().length(5).min(7)), {
    type: 'string',
    minLength: 7,
    maxLength: 5,
  });
  assert.deepEqual(zodToJsonSchema(z.string().regex(/^a/).regex(/z$/)), {
    type: 'string',
    allOf: [{ pattern: '^a' }, { pattern: 'z$' }],
  });
  assert.equal(zodToJsonSchema(z.string().regex(/^abc$/i)).pattern, '(?i)^abc$');
  const { plan } = workflow('pattern-input', {
    input: z.object({ id: z.string().regex(/^[a-z]+$/) }),
    build: () => ({}),
  });
  assert.equal(plan.inputSchema.properties.id.pattern, '^[a-z]+$');
});

test('zod discriminatedUnion compiles to anyOf object variants', () => {
  const schema = zodToJsonSchema(
    z.discriminatedUnion('kind', [
      z.object({ kind: z.literal('go'), module: z.string() }),
      z.object({ kind: z.literal('npm'), package: z.string() }),
    ]),
  );
  assert.ok(Array.isArray(schema.anyOf));
  assert.equal(schema.anyOf.length, 2);
  assert.deepEqual(schema.anyOf[0].properties.kind, { const: 'go' });
});

test('zod number min/max/int maps to JSON Schema bounds', () => {
  assert.deepEqual(zodToJsonSchema(z.number().min(0).max(10)), {
    type: 'number',
    minimum: 0,
    maximum: 10,
  });
  assert.deepEqual(zodToJsonSchema(z.number().int()), { type: 'integer' });
});

test('zod number exclusive bounds and multipleOf are preserved', () => {
  assert.deepEqual(zodToJsonSchema(z.number().gt(2).gte(5).lt(10).lte(8).multipleOf(2)), {
    type: 'number',
    minimum: 5,
    maximum: 8,
    multipleOf: 2,
  });
  assert.deepEqual(zodToJsonSchema(z.number().gt(5).gte(5).lt(8).lte(8)), {
    type: 'number',
    exclusiveMinimum: 5,
    exclusiveMaximum: 8,
  });
});

// Faithful model of the JSON Schema numeric contract used by the Plan IR
// validator for the subset exercised here: type, bounds, and multipleOf.
function isMultiple(value, divisor) {
  // Division instead of modulo keeps fractional divisors (e.g. 0.2) exact:
  // 0.6 / 0.2 rounds cleanly, whereas 0.6 % 0.2 does not.
  const quotient = value / divisor;
  return Math.abs(quotient - Math.round(quotient)) <= 1e-9;
}
function numberMatchesSchema(schema, value) {
  if (typeof value !== 'number' || !Number.isFinite(value)) return false;
  if (schema.type === 'integer' && !Number.isInteger(value)) return false;
  const lower = schema.exclusiveMinimum ?? schema.minimum;
  if (lower !== undefined) {
    if (schema.exclusiveMinimum !== undefined && value <= lower) return false;
    if (schema.minimum !== undefined && value < lower) return false;
  }
  const upper = schema.exclusiveMaximum ?? schema.maximum;
  if (upper !== undefined) {
    if (schema.exclusiveMaximum !== undefined && value >= upper) return false;
    if (schema.maximum !== undefined && value > upper) return false;
  }
  const divisors = [schema.multipleOf, ...(schema.allOf ?? []).map((s) => s.multipleOf)]
    .filter((divisor) => typeof divisor === 'number');
  for (const divisor of divisors) {
    if (!isMultiple(value, divisor)) return false;
  }
  return true;
}

test('chained multipleOf collects all divisors into an allOf conjunction', () => {
  assert.deepEqual(zodToJsonSchema(z.number().multipleOf(2).multipleOf(3)), {
    type: 'number',
    allOf: [{ multipleOf: 2 }, { multipleOf: 3 }],
  });
  assert.deepEqual(zodToJsonSchema(z.number().multipleOf(3).multipleOf(2)), {
    type: 'number',
    allOf: [{ multipleOf: 3 }, { multipleOf: 2 }],
  });
});

test('chained multipleOf accepts common multiples and rejects the individual divisors', () => {
  for (const schema of [
    zodToJsonSchema(z.number().multipleOf(2).multipleOf(3)),
    zodToJsonSchema(z.number().multipleOf(3).multipleOf(2)),
  ]) {
    assert.equal(numberMatchesSchema(schema, 6), true);
    assert.equal(numberMatchesSchema(schema, 12), true);
    assert.equal(numberMatchesSchema(schema, 2), false);
    assert.equal(numberMatchesSchema(schema, 3), false);
  }
});

test('chained float multipleOf avoids a floating-point least common multiple', () => {
  const schema = zodToJsonSchema(z.number().multipleOf(0.2).multipleOf(0.3));
  assert.deepEqual(schema, {
    type: 'number',
    allOf: [{ multipleOf: 0.2 }, { multipleOf: 0.3 }],
  });
  assert.equal(numberMatchesSchema(schema, 0.6), true);
  assert.equal(numberMatchesSchema(schema, 1.2), true);
  assert.equal(numberMatchesSchema(schema, 0.3), false);
  assert.equal(numberMatchesSchema(schema, 0.2), false);
});

test('multipleOf allOf preserves integer type and range bounds', () => {
  const schema = zodToJsonSchema(
    z.number().int().min(0).max(10).multipleOf(2).multipleOf(3),
  );
  assert.deepEqual(schema, {
    type: 'integer',
    minimum: 0,
    maximum: 10,
    allOf: [{ multipleOf: 2 }, { multipleOf: 3 }],
  });
  assert.equal(numberMatchesSchema(schema, 6), true);
  assert.equal(numberMatchesSchema(schema, 0), true);
  assert.equal(numberMatchesSchema(schema, 2), false);
  assert.equal(numberMatchesSchema(schema, 11), false);
  assert.equal(numberMatchesSchema(schema, 3.5), false);
});

test('single multipleOf keeps the plain multipleOf key', () => {
  assert.deepEqual(zodToJsonSchema(z.number().multipleOf(4)), {
    type: 'number',
    multipleOf: 4,
  });
  const withBounds = zodToJsonSchema(z.number().min(1).max(20).multipleOf(4));
  assert.deepEqual(withBounds, {
    type: 'number',
    minimum: 1,
    maximum: 20,
    multipleOf: 4,
  });
  assert.equal(numberMatchesSchema(withBounds, 4), true);
  assert.equal(numberMatchesSchema(withBounds, 8), true);
  assert.equal(numberMatchesSchema(withBounds, 6), false);
  assert.equal(numberMatchesSchema(withBounds, 21), false);
});

test('zod object defaults omit required and emit default values', () => {
  const schema = zodToJsonSchema(
    z.object({ retries: z.number().default(3), label: z.string() }),
  );
  assert.deepEqual(schema.required, ['label']);
  assert.deepEqual(schema.properties.retries, { type: 'number', default: 3 });
});

test('zod composite shapes preserve their JSON Schema constraints', () => {
  assert.deepEqual(zodToJsonSchema(z.intersection(z.object({ a: z.string() }), z.object({ b: z.number() }))), {
    allOf: [
      { type: 'object', properties: { a: { type: 'string' } }, required: ['a'] },
      { type: 'object', properties: { b: { type: 'number' } }, required: ['b'] },
    ],
  });
  assert.deepEqual(zodToJsonSchema(z.record(z.string(), z.boolean())), {
    type: 'object',
    additionalProperties: { type: 'boolean' },
  });
  assert.deepEqual(zodToJsonSchema(z.tuple([z.string(), z.number()])), {
    type: 'array',
    prefixItems: [{ type: 'string' }, { type: 'number' }],
    items: false,
    minItems: 2,
  });
  assert.deepEqual(zodToJsonSchema(z.tuple([z.string()]).rest(z.number())), {
    type: 'array',
    prefixItems: [{ type: 'string' }],
    items: { type: 'number' },
    minItems: 1,
  });
});

test('zod object requiredness follows optionality, not nullability or wrappers', () => {
  const schema = zodToJsonSchema(z.object({
    nullable: z.string().nullable(),
    optional: z.string().optional(),
    refinedOptional: z.string().optional().refine((v) => v === undefined || v.length > 0),
    throwingRefine: z.string().optional().refine((v) => v.length > 0),
    branded: z.string().brand('Id'),
  }));
  assert.deepEqual(schema.required, ['nullable', 'branded']);
  assert.deepEqual(schema.properties.nullable, { anyOf: [{ type: 'string' }, { type: 'null' }] });
});

test('zod strict and catchall objects constrain additional properties', () => {
  assert.equal(zodToJsonSchema(z.object({ a: z.string() }).strict()).additionalProperties, false);
  assert.deepEqual(zodToJsonSchema(z.object({ a: z.string() }).catchall(z.number())).additionalProperties, { type: 'number' });
  assert.equal(zodToJsonSchema(z.object({ a: z.string() })).additionalProperties, undefined);
});

test('zod wrapper and enum types compile to their underlying schema', () => {
  const Color = { Red: 'red', Blue: 'blue' };
  const Level = { Low: 0, High: 1, 0: 'Low', 1: 'High' };
  assert.deepEqual(zodToJsonSchema(z.nativeEnum(Color)), { enum: ['red', 'blue'] });
  assert.deepEqual(zodToJsonSchema(z.nativeEnum(Level)), { enum: [0, 1] });
  assert.deepEqual(zodToJsonSchema(z.string().readonly()), { type: 'string' });
  assert.deepEqual(zodToJsonSchema(z.string().brand('Id')), { type: 'string' });
  assert.deepEqual(zodToJsonSchema(z.string().pipe(z.string().min(1))), { type: 'string' });
  assert.deepEqual(zodToJsonSchema(z.number().catch(0)), { type: 'number' });
});
