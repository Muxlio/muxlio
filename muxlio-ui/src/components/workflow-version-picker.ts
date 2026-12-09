function renderWorkflowVersionPicker(
  versions: RegisteredWorkflowVersion[],
  {
    label = "Pinned workflow version",
    name = "workflowDigest",
    fallbackLabel = "",
  } = {},
): string {
  const groups = groupWorkflowVersions(versions);
  const rendered = new Set<string>();
  const renderOption = (version: RegisteredWorkflowVersion, workflowId: string) => {
    if (version.retired || rendered.has(version.digest)) return "";
    rendered.add(version.digest);
    const shortDigest = version.digest.replace(/^sha256:/, "").slice(0, 12);
    const optionLabel = `${workflowRunLabel(version, workflowId)} · ${shortDigest}`;
    return renderViewTemplate("shared/select-option", [
      componentEscape(version.digest),
      componentEscape(optionLabel),
    ]);
  };
  // Use the current binding for the label when a digest also appears in history.
  const defaultOptions = groups.map(({ workflowId, current }) =>
    renderOption(current, workflowId)
  ).join("");
  const otherOptions = groups.map(({ workflowId, versions }) =>
    versions.map(version => renderOption(version, workflowId)).join("")
  ).join("");
  const options = [
    { label: "Default versions", options: defaultOptions },
    { label: "Other versions", options: otherOptions },
  ]
    .filter((group) => group.options)
    .map((group) =>
      renderComponent("workflow-version-option-group", {
        label: group.label,
        options: componentBody(group.options),
      }),
    )
    .join("");
  if (!options && !fallbackLabel) return "";
  const fallback = fallbackLabel
    ? renderViewTemplate("shared/select-option", [
        "",
        componentEscape(fallbackLabel),
      ])
    : "";
  return renderComponent("workflow-version-picker", {
    label,
    name,
    required: fallbackLabel ? "" : " required",
    options: componentBody(fallback + options),
  });
}
