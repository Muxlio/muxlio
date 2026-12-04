import { defineWorkflow, eq, field, gt, literal, or } from '../../muxlio-sdk/src/index.js';
import { decisionExecuteFields } from './decision-task.js';
import { gateQuestion } from './questions.js';

// Routes on refusal or low noul using branch expressions (no JS truthiness on
// symbolic refs). A final command step deterministically verifies the route.
const UNCERTAINTY_THRESHOLD = 0.55;

const { plan } = defineWorkflow({
  name: 'systemone-semantic-route',
  input: {
    type: 'object',
    properties: {
      text: { type: 'string', minLength: 1 },
      provider: { type: 'string', default: 'ollama' },
      model: { type: 'string' },
    },
    required: ['text'],
  },
  build: (g) => {
    const prepared = g.execute('prepare-text', {
      executor: 'command',
      params: {
        program: 'node',
        args: ['-e', "const s=process.argv[2];process.stdout.write(String(s??'').trim())", ''],
        argTemplates: [null, null, '{{text}}'],
        onNonZero: 'return',
      },
      inputs: { text: { expr: g.inputField('text') } },
    });

    const classify = g.execute('classify', {
      ...decisionExecuteFields({
        task: 'Decide whether the text is actionable.',
        provider: 'ollama',
        questions: gateQuestion,
      }),
      inputs: { state: { ref: { node: 'prepare-text', port: 'stdout' } } },
    });

    const gateAnswer = field(field(field(classify.output('decision'), 'answers'), 'actionable'), 'type');
    const gateNoul = field(field(field(classify.output('decision'), 'answers'), 'actionable'), 'noul');
    const refusal = eq(gateAnswer, literal('refusal'));
    const lowConfidence = gt(literal(UNCERTAINTY_THRESHOLD), gateNoul);
    const uncertain = or(refusal, lowConfidence);

    const routed = g.branch('route', {
      condition: uncertain,
      then: (b) => {
        b.execute('mark-uncertain', {
          executor: 'command',
          params: { program: '/bin/echo', args: ['uncertain'], onNonZero: 'return' },
        });
        b.execute('clarify', {
          executor: 'agent/codex',
          task: 'The input was ambiguous; write clarify.md listing missing details only.',
          outputs: { note: { mime: 'text/markdown', path: 'clarify.md' } },
        });
        return { route: { expr: literal('uncertain') } };
      },
      else: (b) => {
        b.execute('mark-accept', {
          executor: 'command',
          params: { program: '/bin/echo', args: ['accept'], onNonZero: 'return' },
        });
        b.execute('handle', {
          executor: 'agent/codex',
          task: 'The input is actionable; write handle.md with next steps only.',
          outputs: { note: { mime: 'text/markdown', path: 'handle.md' } },
        });
        return { route: { expr: literal('accept') } };
      },
    });

    g.execute('verify-route', {
      executor: 'command',
      params: {
        program: 'node',
        args: [
          '-e',
          "const r=process.argv[2];process.exit(r==='uncertain'||r==='accept'?0:3)",
          '',
        ],
        argTemplates: [null, null, '{{route}}'],
        onNonZero: 'return',
      },
      inputs: { route: routed.result() },
    });

    g.output({
      route: routed.result(),
      decision: classify.output('decision'),
    });
  },
});

export default { plan };