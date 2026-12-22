// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// jsdom has neither modal dialogs nor popovers. These do what the browser's do as far as the
// Console relies on it: a modal opens with the focus on its first control, Escape asks the topmost
// one to close, and closing gives the focus back; a button opens and closes its popover.
export {};

const open: { dialog: HTMLDialogElement; before: Element | null }[] = [];

const controls = "button, input, select, textarea, a[href], [tabindex]";

HTMLDialogElement.prototype.showModal = function showModal(this: HTMLDialogElement): void {
  open.push({ dialog: this, before: document.activeElement });
  this.setAttribute("open", "");
  this.querySelector<HTMLElement>(controls)?.focus();
};

HTMLDialogElement.prototype.close = function close(this: HTMLDialogElement): void {
  const at = open.findIndex(({ dialog }) => dialog === this);
  const [closed] = at < 0 ? [] : open.splice(at, 1);
  if (closed === undefined) {
    return;
  }
  this.removeAttribute("open");
  if (closed.before instanceof HTMLElement) {
    closed.before.focus();
  }
  this.dispatchEvent(new Event("close"));
};

window.addEventListener("keydown", (event) => {
  const top = open.at(-1);
  if (event.key === "Escape" && !event.defaultPrevented && top !== undefined) {
    if (top.dialog.dispatchEvent(new Event("cancel", { cancelable: true }))) {
      top.dialog.close();
    }
  }
});

window.addEventListener("click", ({ target }) => {
  const button = target instanceof Element ? target.closest("[popovertarget]") : null;
  const popover = document.getElementById(button?.getAttribute("popovertarget") ?? "");
  if (popover !== null) {
    popover.style.display = popover.style.display === "block" ? "" : "block";
  }
});
