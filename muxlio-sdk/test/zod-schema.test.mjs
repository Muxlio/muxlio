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

// Model the JSON Schema keywords used by the omission cases below.
// JSON Schema `propertyNames` applies a subschema to every object key name.
function matchesPropertyNames(propertyNames, key) {
  if (typeof key !== 'string') return false;
  if (propertyNames.enum && !propertyNames.enum.includes(key)) return false;
  if (propertyNames.const && propertyNames.const !== key) return false;
  if (propertyNames.pattern && !new RegExp(propertyNames.pattern).test(key)) return false;
  if (propertyNames.minLength != null && key.length < propertyNames.minLength) return false;
  if (propertyNames.maxLength != null && key.length > propertyNames.maxLength) return false;
  return true;
}

function matchesSchema(schema, value) {
  if (schema.not && matchesSchema(schema.not, value)) return false;
  if (schema.anyOf && !schema.anyOf.some((option) => matchesSchema(option, value))) return false;
  if (schema.type === 'string') return typeof value === 'string';
  if (schema.type === 'number') return typeof value === 'number' && Number.isFinite(value);
  if (schema.type === 'integer') return typeof value === 'number' && Number.isInteger(value);
  if (schema.type === 'boolean') return typeof value === 'boolean';
  if (schema.type === 'null') return value === null;
  if (schema.type === 'object') {
    if (value === null || typeof value !== 'object' || Array.isArray(value)) return false;
    if (schema.required?.some((key) => !Object.hasOwn(value, key))) return false;
    return Object.entries(value).every(([key, field]) => {
      if (schema.propertyNames && !matchesPropertyNames(schema.propertyNames, key)) return false;
      if (schema.properties && Object.hasOwn(schema.properties, key)) return matchesSchema(schema.properties[key], field);
      if (schema.additionalProperties === false) return false;
      if (schema.additionalProperties && typeof schema.additionalProperties === 'object') {
        return matchesSchema(schema.additionalProperties, field);
      }
      return true;
    });
  }
  return true;
}

test('zod undefined and never emit schemas that reject every JSON value', () => {
  assert.deepEqual(zodToJsonSchema(z.undefined()), { not: {} });
  assert.deepEqual(zodToJsonSchema(z.never()), { not: {} });
  assert.deepEqual(zodToJsonSchema(z.any()), {});
  assert.deepEqual(zodToJsonSchema(z.unknown()), {});
});

test('zod unions with undefined allow omission and constrain present values', () => {
  const schema = zodToJsonSchema(z.object({ v: z.union([z.string(), z.undefined()]) }));
  assert.equal(matchesSchema(schema, {}), true);
  assert.equal(matchesSchema(schema, { v: 'ok' }), true);
  assert.equal(matchesSchema(schema, { v: 3 }), false);
  assert.equal(matchesSchema(schema, { v: null }), false);
});

test('zod never makes a required field unsatisfiable and an optional field omittable', () => {
  const required = zodToJsonSchema(z.object({ v: z.never() }));
  const optional = zodToJsonSchema(z.object({ v: z.never().optional() }));
  assert.equal(matchesSchema(required, {}), false);
  assert.equal(matchesSchema(optional, {}), true);
  for (const v of ['ok', 3, null, true, [], {}]) {
    assert.equal(matchesSchema(required, { v }), false);
    assert.equal(matchesSchema(optional, { v }), false);
  }
});

test('zod void and literal undefined also reject every present JSON value', () => {
  assert.deepEqual(zodToJsonSchema(z.void()), { not: {} });
  assert.deepEqual(zodToJsonSchema(z.literal(undefined)), { not: {} });
  for (const candidate of [z.undefined(), z.never(), z.void(), z.literal(undefined)]) {
    const schema = zodToJsonSchema(candidate);
    for (const v of ['ok', 3, null, true, [], {}]) {
      assert.equal(matchesSchema(schema, v), false);
    }
  }
  const voidUnion = zodToJsonSchema(z.object({ v: z.union([z.string(), z.void()]) }));
  assert.equal(matchesSchema(voidUnion, {}), true);
  assert.equal(matchesSchema(voidUnion, { v: 'ok' }), true);
  assert.equal(matchesSchema(voidUnion, { v: 3 }), false);
  assert.equal(matchesSchema(voidUnion, { v: null }), false);
  const literalField = zodToJsonSchema(z.object({ v: z.literal(undefined) }));
  assert.equal(matchesSchema(literalField, {}), true);
  assert.equal(matchesSchema(literalField, { v: 3 }), false);
  assert.equal(matchesSchema(literalField, { v: null }), false);
});

test('zod never as a record value allows only the empty object', () => {
  const schema = zodToJsonSchema(z.record(z.string(), z.never()));
  assert.deepEqual(schema.additionalProperties, { not: {} });
  assert.equal(matchesSchema(schema, {}), true);
  assert.equal(matchesSchema(schema, { a: 'ok' }), false);
  assert.equal(matchesSchema(schema, { a: null }), false);
});

test('zod nullable strings accept null and object schemas preserve the unknown-key policy', () => {
  const object = z.object({ v: z.string().nullable() });
  const ordinary = zodToJsonSchema(object);
  const strict = zodToJsonSchema(object.strict());
  assert.equal(matchesSchema(ordinary, { v: null }), true);
  assert.equal(matchesSchema(ordinary, { v: null, extra: 3 }), true);
  assert.equal(matchesSchema(strict, { v: null }), true);
  assert.equal(matchesSchema(strict, { v: null, extra: 3 }), false);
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

test('zod record with an enum key constrains allowed key names (record-key-contract)', () => {
  const schema = zodToJsonSchema(z.record(z.enum(['x', 'y']), z.string()));
  assert.deepEqual(schema, {
    type: 'object',
    propertyNames: { enum: ['x', 'y'] },
    additionalProperties: { type: 'string' },
  });
  // Allowed keys, including the empty object (keys are not required).
  assert.equal(matchesSchema(schema, {}), true);
  assert.equal(matchesSchema(schema, { x: 'ok' }), true);
  assert.equal(matchesSchema(schema, { x: 'ok', y: 'ok' }), true);
  // Disallowed key name is rejected even though the value type would accept it.
  assert.equal(matchesSchema(schema, { z: 'ok' }), false);
  assert.equal(matchesSchema(schema, { x: 1 }), false);
});

test('zod record reuses the string converter for regex and length constrained keys', () => {
  const regexSchema = zodToJsonSchema(z.record(z.string().regex(/^[a-z]+$/), z.string()));
  assert.deepEqual(regexSchema, {
    type: 'object',
    propertyNames: { type: 'string', pattern: '^[a-z]+$' },
    additionalProperties: { type: 'string' },
  });
  assert.equal(matchesSchema(regexSchema, {}), true);
  assert.equal(matchesSchema(regexSchema, { a: 'x' }), true);
  assert.equal(matchesSchema(regexSchema, { a1: 'x' }), false);
  assert.equal(matchesSchema(regexSchema, { a: 1 }), false);

  const lengthSchema = zodToJsonSchema(z.record(z.string().min(2).max(4), z.boolean()));
  assert.deepEqual(lengthSchema, {
    type: 'object',
    propertyNames: { type: 'string', minLength: 2, maxLength: 4 },
    additionalProperties: { type: 'boolean' },
  });
  assert.equal(matchesSchema(lengthSchema, { aa: true }), true);
  assert.equal(matchesSchema(lengthSchema, { a: true }), false);
  assert.equal(matchesSchema(lengthSchema, { aaaa: true }), true);
  assert.equal(matchesSchema(lengthSchema, { aaaaa: true }), false);
});

test('zod record with an exact length key uses minLength and maxLength on propertyNames', () => {
  const schema = zodToJsonSchema(z.record(z.string().length(3), z.number()));
  assert.deepEqual(schema.propertyNames, { type: 'string', minLength: 3, maxLength: 3 });
  assert.equal(matchesSchema(schema, { abc: 1 }), true);
  assert.equal(matchesSchema(schema, { ab: 1 }), false);
  assert.equal(matchesSchema(schema, { abcd: 1 }), false);
});

test('zod record value constraints remain enforced alongside constrained keys', () => {
  const schema = zodToJsonSchema(z.record(z.enum(['x', 'y']), z.string()));
  assert.deepEqual(schema.additionalProperties, { type: 'string' });
  // Value type still constrains present values.
  assert.equal(matchesSchema(schema, { x: 'ok' }), true);
  assert.equal(matchesSchema(schema, { x: 1 }), false);
  // A valid value is still rejected when its key name is not allowed.
  assert.equal(matchesSchema(schema, { x: 'ok', z: 'ok' }), false);
});

test('zod unconstrained string record keeps its historical shape without propertyNames', () => {
  const schema = zodToJsonSchema(z.record(z.string(), z.number()));
  assert.deepEqual(schema, {
    type: 'object',
    additionalProperties: { type: 'number' },
  });
  // No key constraint: any string key is accepted.
  assert.equal(matchesSchema(schema, {}), true);
  assert.equal(matchesSchema(schema, { z: 1 }), true);
  assert.equal(matchesSchema(schema, { 'weird-key.name': 1 }), true);
});

test('zod record with an enum key and number values accepts only permitted keys (record-key-contract)', () => {
  const schema = zodToJsonSchema(z.record(z.enum(['x', 'y']), z.number()));
  assert.deepEqual(schema, {
    type: 'object',
    propertyNames: { enum: ['x', 'y'] },
    additionalProperties: { type: 'number' },
  });
  // Enum keys name the permitted properties. They are not required.
  assert.equal(schema.required, undefined);
  assert.equal(matchesSchema(schema, {}), true);
  assert.equal(matchesSchema(schema, { x: 1 }), true);
  assert.equal(matchesSchema(schema, { x: 1, y: 2 }), true);
  assert.equal(matchesSchema(schema, { z: 1 }), false);
  assert.equal(matchesSchema(schema, { x: '1' }), false);
});
