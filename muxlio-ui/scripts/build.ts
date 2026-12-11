// Preserve classic-script scope, hoisting, URLs, and source layout. The same
// assets are consumed by the standalone server, Go server, and release bundle.
import { stripTypeScriptTypes } from "node:module";
import ts from "typescript";
import {
  loadViewTemplates,
  materializeViewFixtures,
  assertUniqueTemplateMarkup,
} from "./templates.ts";
import { createRequire } from "node:module";
import { execFileSync } from "node:child_process";
import {
  readdir,
  readFile,
  writeFile,
  mkdir,
  rm,
  rename,
} from "node:fs/promises";
import { fileURLToPath } from "node:url";
import { join, relative, dirname } from "node:path";

const root = fileURLToPath(new URL("../", import.meta.url));
const source = join(root, "src");
const releaseDestination = process.env.MUXLIO_UI_BUILD_DIR;
const destination = releaseDestination || join(root, "dist");
const fixtures = join(root, "test", ".generated");
// Compile static component templates into the TypeScript browser build.
const componentDirectory = join(source, "components");
const templateNames = (await readdir(componentDirectory))
  .filter((name) => name.endsWith(".html"))
  .sort();
const templates = Object.fromEntries(
  await Promise.all(
    templateNames.map(async (name): Promise<[string, string]> => [
      name.slice(0, -5),
      (await readFile(join(componentDirectory, name), "utf8"))
        .replace(/\s+/g, " ")
        .replace(/>\s+</g, "><")
        .replace(/>\s+(\{\{\w+\}\})/g, ">$1")
        .replace(/(\{\{\w+\}\})\s+</g, "$1<")
        .trim(),
    ]),
  ),
);
const views = await loadViewTemplates(join(source, "views"));
assertUniqueTemplateMarkup({
  ...Object.fromEntries(
    Object.entries(templates).map(([name, body]) => [
      "component/" + name,
      body,
    ]),
  ),
  ...views,
});
const registryDirectory = join(root, ".generated");
await mkdir(registryDirectory, { recursive: true });
const registrySource =
  "/* Generated UI templates. */\nvar componentTemplates: Readonly<Record<string,string>> = " +
  JSON.stringify(templates) +
  ";\nvar viewTemplates: Readonly<Record<string,string>> = " +
  JSON.stringify(views) +
  ";\n";
await writeFile(join(registryDirectory, "templates.ts"), registrySource);
const canvasSchemaPath = join(
  root,
  "..",
  "muxlio-core",
  "internal",
  "canvas",
  "schema",
  "v1.json",
);
const canvasSchemaRaw = await readFile(canvasSchemaPath, "utf8");
const canvasSchemaSource =
  "/* Generated Canvas schema. */\nvar canvasSchema: Readonly<Record<string,any>> = " +
  JSON.stringify(JSON.parse(canvasSchemaRaw)) +
  ";\n";
await writeFile(
  join(registryDirectory, "canvas-schema.ts"),
  canvasSchemaSource,
);
const compiler = createRequire(import.meta.url).resolve("typescript/bin/tsc");
for (const config of [
  "tsconfig.json",
  "test/tsconfig.json",
  "scripts/tsconfig.json",
]) {
  execFileSync(
    process.execPath,
    [compiler, "-p", join(root, config), "--noEmit"],
    { stdio: "inherit" },
  );
}
if (!releaseDestination) {
  await rm(fixtures, { recursive: true, force: true });
  await mkdir(fixtures, { recursive: true });
  await rm(destination, { recursive: true, force: true });
}
await mkdir(destination, { recursive: true });
async function build(directory) {
  for (const entry of await readdir(directory, { withFileTypes: true })) {
    const path = join(directory, entry.name);
    if (entry.isDirectory()) await build(path);
    else if (
      entry.name.endsWith(".ts") &&
      !entry.name.endsWith(".d.ts") &&
      entry.name !== "server.ts"
    ) {
      const output = join(
        fixtures,
        relative(source, path).replace(/\.ts$/, ".js"),
      );
      let input = materializeViewFixtures(await readFile(path, "utf8"), views);
      const parsed = ts.createSourceFile(
        path,
        input,
        ts.ScriptTarget.Latest,
        true,
      );
      // Remove type-only wrappers before stripping so stable asset consumers
      // and source-extraction regression tests retain the existing syntax.
      const removals = [];
      function visit(node) {
        if (
          (ts.isCallExpression(node) || ts.isNewExpression(node)) &&
          node.typeArguments?.length
        ) {
          removals.push([
            node.typeArguments.pos - 1,
            node.typeArguments.end + 1,
          ]);
        }
        if (
          ts.isAsExpression(node) &&
          ts.isParenthesizedExpression(node.parent) &&
          (ts.isIdentifier(node.expression) ||
            ts.isCallExpression(node.expression) ||
            ts.isPropertyAccessExpression(node.expression))
        ) {
          removals.push(
            [node.expression.end, node.parent.end],
            [node.parent.getStart(parsed), node.expression.getStart(parsed)],
          );
        }
        ts.forEachChild(node, visit);
      }
      visit(parsed);
      for (const [start, end] of removals.sort((a, b) => b[0] - a[0])) {
        input = input.slice(0, start) + input.slice(end);
      }
      const code = stripTypeScriptTypes(input);
      await mkdir(dirname(output), { recursive: true });
      await writeFile(
        output,
        "// Generated from src/" +
          relative(source, path) +
          ". Run npm run build --workspace muxlio-ui.\n" +
          code.replace(/[ \t]+$/gm, ""),
      );
    }
  }
}
if (!releaseDestination) {
  await build(source);
  // Existing regression fixtures load scripts independently. Supply their shared
  // component dependencies without exposing generated fixtures to the HTTP server.
  const componentFiles = [
    "template",
    "view-template",
    "feedback",
    "execution-metadata",
    "data-display",
    "pagination",
    "run-table",
    "accounting-card",
    "fields",
    "workflow-version-picker",
    "form-dialog",
    "workspace-picker",
  ];
  const componentExports = [
    "componentBody",
    "componentEscape",
    "renderNotice",
    "renderPlaceholder",
    "renderStatusBadge",
    "renderAttemptStatus",
    "renderExecutionMetadata",
    "renderDefinitionRow",
    "renderSmallContent",
    "renderViewTemplate",
    "viewValue",
    "renderComponent",
    "renderEmptyState",
    "renderDataTable",
    "renderMetricCard",
    "renderSummaryCards",
    "renderPagination",
    "renderRunTable",
    "renderAccountingCard",
    "renderInputField",
    "renderTextField",
    "renderWorkflowVersionPicker",
    "openFormDialog",
    "fetchWorkspaceCatalog",
    "preferredWorkspaceId",
    "workspaceMatchesQuery",
    "renderWorkspaceOptions",
    "renderWorkspacePickerField",
    "applyWorkspacePickerPreferred",
    "bindWorkspaceSearch",
    "initWorkspacePicker",
    "populateWorkspaceDatalist",
    "getFormWorkspaceId",
  ];
  const componentFixture =
    "(function(){\n" +
    stripTypeScriptTypes(registrySource) +
    "\n" +
    (
      await Promise.all(
        componentFiles.map((name) =>
          readFile(join(fixtures, "components", name + ".js"), "utf8"),
        ),
      )
    ).join("\n") +
    "\nObject.assign(globalThis,{" +
    componentExports.join(",") +
    "});\n})();\n";
  await writeFile(join(fixtures, "components.js"), componentFixture);
  for (const name of [
    "core",
    "workspace",
    "usage-summary",
    "operations-hub",
    "system",
    "inspector",
    "operations",
    "live",
    "transcript",
    "analytics",
    "markdown",
  ]) {
    const path = join(fixtures, name + ".js");
    await writeFile(path, componentFixture + (await readFile(path, "utf8")));
  }
}

// Production JavaScript is emitted by the TypeScript compiler. Individual
// stripped scripts above are retained for existing source-extraction fixtures.
execFileSync(
  process.execPath,
  [
    compiler,
    "-p",
    join(root, "tsconfig.build.json"),
    "--outFile",
    join(destination, "app.js"),
  ],
  { stdio: "inherit" },
);

execFileSync(
  process.execPath,
  [
    compiler,
    "-p",
    join(root, "tsconfig.canvas.json"),
    "--outFile",
    join(destination, "canvas.js"),
  ],
  { stdio: "inherit" },
);
// Reuse the workbench navigation so both pages keep identical links and icons.
const workbenchHTML = await readFile(join(root, "index.html"), "utf8");
const workspaceNavigation = workbenchHTML.match(
  /<aside\b[^>]*\bid="workspaceNavigation"[\s\S]*?<\/aside>/,
)?.[0];
if (!workspaceNavigation) throw new Error("Workbench navigation is missing");
await writeFile(
  join(destination, "canvas.html"),
  (await readFile(join(root, "standalone", "canvas.html"), "utf8")).replace(
    "{{workspaceNavigation}}",
    workspaceNavigation,
  ),
);
// Loaded only when exporting. All fonts and PDF code ship locally.
const requirePDF = createRequire(import.meta.url);
const pdfLicenses = await Promise.all(
  ["pdfmake", "html-to-pdfmake"].map(
    async (name) =>
      name +
      "\n" +
      (await readFile(requirePDF.resolve(name + "/LICENSE"), "utf8")),
  ),
);
await writeFile(
  join(destination, "canvas-pdf.js"),
  "/*!\n" +
    pdfLicenses.join("\n\n").replace(/\*\//g, "* /") +
    "\n*/\n" +
    (
      await Promise.all(
        [
          "pdfmake/build/pdfmake.min.js",
          "pdfmake/build/vfs_fonts.js",
          "html-to-pdfmake/browser.js",
        ].map((name) => readFile(requirePDF.resolve(name), "utf8")),
      )
    ).join("\n;\n"),
);

execFileSync(
  process.execPath,
  [compiler, "-p", join(root, "tsconfig.server.json"), "--outDir", destination],
  { stdio: "inherit" },
);
await rename(join(destination, "server.js"), join(destination, "server.mjs"));

const styleOrder = [
  "base.css",
  "workspace.css",
  "operations.css",
  "theme.css",
  "canvas.css",
];
await writeFile(
  join(destination, "app.css"),
  (
    await Promise.all(
      styleOrder.map((name) => readFile(join(source, "styles", name), "utf8")),
    )
  ).join("\n"),
);

if (releaseDestination) {
  const version = process.env.MUXLIO_UI_RELEASE_VERSION;
  if (!version) throw new Error("Missing UI release version");
  await writeFile(join(destination, "version"), version + "\n");
}
