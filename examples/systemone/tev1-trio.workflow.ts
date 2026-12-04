import { workflow, task, artifact } from '../../muxlio-sdk/src/index.js';
import { z } from 'zod';
import { decisionTask } from './decision-task.js';
import { mixedAssessmentQuestions } from './questions.js';

// Command → decision (Ollama tev1) → agent summary. Provider credentials and
// models are operator-owned; params name the configured provider and model.
// Dry-run: muxlio test examples/systemone/tev1-trio.workflow.ts \
//   --input examples/systemone/tev1-trio.input.json \
//   --fake-config examples/systemone/tev1-trio.fake.json --json
export default workflow('systemone-tev1-trio', {
  input: z.object({
    report: z.string().min(1),
  }),
  build: ({ input, step }) => {
    const prepared = step(
      'normalize-report',
      task({
        executor: 'command',
        params: {
          program: 'node',
          args: [
            '-e',
            "const t=process.argv[2]||'';if(!String(t).trim())process.exit(2);process.stdout.write(String(t).trim())",
            '',
          ],
          argTemplates: [null, null, '{{report}}'],
          onNonZero: 'return',
        },
      }),
      { report: input.report },
    );

    const assessed = step(
      'assess',
      decisionTask({
        task: 'Score the normalized report with structured questions.',
        provider: 'ollama',
        model: 'tev1:4b-q4_K_M',
        questions: mixedAssessmentQuestions,
      }),
      { state: prepared.stdout },
    );

    const brief = step(
      'summarize',
      task({
        executor: 'agent/codex',
        task: 'Read the structured assessment JSON and write summary.md with a short neutral summary.',
        outputs: { summary: artifact.markdown('summary.md') },
      }),
      { assessment: assessed.decision },
      { after: assessed },
    );

    return {
      assessment: assessed.decision,
      summary: brief.summary,
    };
  },
});