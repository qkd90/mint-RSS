"use strict";

const menu = document.querySelector(".mobile-menu");
document.addEventListener("keydown", (event) => {
  if (event.key === "Escape" && menu?.open) {
    menu.open = false;
    menu.querySelector("summary").focus();
  }
});

const body = document.body;
if (Number(body.dataset.pending) > 0) {
  const initialCheck = Number(body.dataset.lastCheck);
  const labels = document.querySelectorAll("[data-sync-label]");
  const poll = async () => {
    try {
      const response = await fetch("/status", { cache: "no-store", signal: AbortSignal.timeout(5000) });
      if (!response.ok) throw new Error("status");
      const { pending, checked } = await response.json();
      if (pending > 0) {
        labels.forEach((label) => { label.textContent = `正在刷新 ${pending} 个订阅`; });
        window.setTimeout(poll, 1800);
        return;
      }
      labels.forEach((label) => {
        label.textContent = label.parentElement.querySelector("[data-sync-interval]").textContent;
      });
      document.querySelector(".refresh-button")?.removeAttribute("data-loading");
      const focus = document.activeElement;
      if (checked >= initialCheck &&
          (body.dataset.page === "reader" || body.dataset.page === "manage") &&
          !focus?.matches("input, textarea, select") && !menu?.open &&
          !document.querySelector(".is-reading")) {
        window.location.reload();
      }
    } catch {
      window.setTimeout(poll, 5000);
    }
  };
  window.setTimeout(poll, 900);
}
