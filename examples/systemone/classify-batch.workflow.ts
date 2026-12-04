import { workflow } from '../../muxlio-sdk/src/index.js';
import { z } from 'zod';
import { decisionTask } from './decision-task.js';
import { itemLabelQuestions } from './questions.js';

// Concurrent map: each item gets an independent empty-workspace decision.
export default workflow('systemone-classify-batch', {
  input: z.object({
    items: z
      .array(
        z.object({
          id: z.string(),
          text: z.string().min(1),
        }),
      )
      .min(1)
      .max(100),
  }),
  build: ({ input, each }) => {
    const labeled = each(
      input.items,
      {
        key: (item) => item.id,
        concurrency: 4,
        maxItems: 100,
      },
      (item, ctx) => {
        const decision = ctx.step(
          'label',
          decisionTask({
            task: 'Choose the closest label for this item.',
            provider: 'ollama',
            questions: itemLabelQuestions,
          }),
          { state: item.text },
        );
        return { id: item.id, label: decision.decision };
      },
    );

    return { results: labeled };
  },
});