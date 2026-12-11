// recipes/dynamic-planning/workflow.ts
//
// Demonstrates runtime-driven fan-out: a planning agent produces a JSON array
// of tasks, and the workflow fans out over that array in parallel.
//
// This shows approach 1: compile-time graph structure (map node) with
// runtime-determined content (the planning agent decides how many tasks and
// what each one does).
//
// Check and run:
//   muxlio check recipes/dynamic-planning/workflow.ts
//   muxlio build recipes/dynamic-planning/workflow.ts --out /tmp/dynamic-planning.plan.json
//   muxlio preflight recipes/dynamic-planning/workflow.ts recipes/dynamic-planning/input.json \
//     --server yamini --workspace-id default --json
//   muxlio run recipes/dynamic-planning/workflow.ts recipes/dynamic-planning/input.json \
//     --server yamini --workspace-id default --json

import { workflow, task, artifact, zodToJsonSchema } from '@muxlio/sdk';
import { z } from 'zod';

// Schema for the planning agent's structured output.
// No path — scalar JSON output is passed through as a parsed value,
// not stored as an artifact reference. This makes plan.tasks a real
// array that the map node can iterate over at runtime.
const planSchema = z.object({
  tasks: z.array(
    z.object({
      id: z.string(),
      description: z.string(),
    })
  ),
});

// Step 1: Planning agent analyzes the goal and breaks it into tasks
const planTask = task({
  executor: 'agent/codex',
  sessionAffinity: 'planner',
  workspaceMode: 'empty',
  task: `You are a planning agent. Break down the user's goal into 2-4 independent tasks.

Write your output as raw JSON to the file path given to you by the executor for
the "plan" output port. The JSON must match this exact structure:
{
  "tasks": [
    { "id": "task-1", "description": "What this task does" },
    { "id": "task-2", "description": "What this task does" }
  ]
}

Each task should be independently executable with no dependencies between them.
The id must be a stable kebab-case string identifier.
Produce 2-4 tasks maximum.`,
  outputs: {
    // mime + schema, no path → scalar JSON value returned directly (not an artifact ref)
    plan: { mime: 'application/json', schema: zodToJsonSchema(planSchema) },
  },
  retry: { maxAttempts: 2, effect: 'retryable' },
});

// Step 2: Worker agents execute each task in parallel
const executeTask = task({
  executor: 'agent/codex',
  sessionAffinity: 'worker',
  workspaceMode: 'empty',
  task: `You are a worker agent. Execute the task described in the input.

Write a brief report to result.md describing:
- What you did
- Key findings or results
- Any assumptions made

Keep it concise — this is a demo.`,
  outputs: {
    result: artifact.markdown('result.md'),
  },
  retry: { maxAttempts: 2, effect: 'retryable' },
});

// Step 3: Integration agent collects and summarizes results
const summarizeTask = task({
  executor: 'agent/codex',
  sessionAffinity: 'summarizer',
  workspaceMode: 'empty',
  task: `You are an integration agent. Review all the task results and write a
final summary.

Write summary.md with:
- Brief overview of what was accomplished
- Key findings across all tasks
- Any next steps or recommendations

Keep it concise — 1-2 paragraphs.`,
  outputs: {
    summary: artifact.markdown('summary.md'),
  },
  retry: { maxAttempts: 2, effect: 'retryable' },
});

export default workflow('dynamic-planning', {
  input: z.object({
    goal: z.string().min(1).describe('The high-level goal to accomplish'),
  }),

  build: ({ input, step, each }) => {
    // Step 1: Planning phase
    const plan = step('plan', planTask, {
      goal: input.goal,
    });

    // Step 2: Fan-out — execute tasks in parallel
    // The number of tasks is determined at runtime by the planning agent
    // The map structure is fixed at compile time
    const results = each(
      plan.plan.tasks,  // ← runtime array from JSON artifact
      {
        key: (t) => t.id,
        concurrency: 3,   // max 3 parallel workers
        maxItems: 10,     // planning agent must produce ≤10 tasks
      },
      (task) => {
        const result = step('execute', executeTask, {
          taskId: task.id,
          taskDescription: task.description,
        });

        return {
          id: task.id,
          result: result.result,
        };
      }
    );

    // Step 3: Fan-in — summarize all results
    const summary = step('summarize', summarizeTask, {
      taskResults: results,
    });

    return {
      tasks: plan.plan,
      results,
      summary: summary.summary,
    };
  },
});
