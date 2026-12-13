interface FormDialogOptions {
  title: string;
  fields: ComponentHTML;
  submit?: string;
  onSubmit(form: HTMLFormElement): Promise<unknown>;
}
function openFormDialog(options: FormDialogOptions): HTMLFormElement {
  const dialog = document.createElement("dialog");
  dialog.className = "ops-dialog";
  dialog.setAttribute("aria-label", options.title);
  dialog.innerHTML = renderComponent("form-dialog", {
    title: options.title,
    fields: options.fields,
    submit: options.submit ?? "Save",
  });
  let busy = false;
  document.body.append(dialog);
  dialog.addEventListener("close", () => dialog.remove(), { once: true });
  dialog.addEventListener("cancel", (event) => {
    if (busy) event.preventDefault();
  });
  const closeButtons = [
    ...dialog.querySelectorAll<HTMLButtonElement>("[data-close-dialog]"),
  ];
  closeButtons.forEach(
    (button) =>
      (button.onclick = () => {
        if (!busy) dialog.close();
      }),
  );
  const form = dialog.querySelector<HTMLFormElement>("form")!;
  const submit = form.querySelector<HTMLButtonElement>("[type=submit]")!;
  const status = form.querySelector<HTMLElement>("[data-form-status]")!;
  form.onsubmit = async (event) => {
    event.preventDefault();
    if (busy) return;
    busy = true;
    // Remember prior disabled state: callers may intentionally keep the
    // submit button disabled (e.g. managed-schedule lock) and the finally
    // block must not silently re-enable it after a failed submit.
    const submitWasDisabled = submit.disabled;
    const closeWasDisabled = closeButtons.map((button) => button.disabled);
    // If the caller toggles the lock mid-flight (e.g. unchecks an override
    // while saving), respect that final state instead of restoring the
    // pre-submit snapshot over it.
    let callerTouchedSubmit = false;
    submit.disabled = true;
    // Observe only after our own disable above: mutations queued before
    // observe() are not delivered, so this fires solely for caller toggles
    // during onSubmit (e.g. a lock change while the save is in flight).
    const submitObserver = new MutationObserver(() => {
      callerTouchedSubmit = true;
    });
    submitObserver.observe(submit, {
      attributes: true,
      attributeFilter: ["disabled"],
    });
    closeButtons.forEach((button) => (button.disabled = true));
    status.textContent = "Saving…";
    try {
      await options.onSubmit(form);
      dialog.close();
    } catch (error) {
      status.textContent =
        error instanceof Error ? error.message : String(error);
    } finally {
      busy = false;
      submitObserver.disconnect();
      if (!callerTouchedSubmit) submit.disabled = submitWasDisabled;
      closeButtons.forEach((button, i) => (button.disabled = closeWasDisabled[i]));
    }
  };
  dialog.showModal();
  return form;
}
