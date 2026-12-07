"use strict";

const menu = document.querySelector(".mobile-menu");
document.addEventListener("keydown", (event) => {
  if (event.key === "Escape" && menu?.open) {
    menu.open = false;
    menu.querySelector("summary").focus();
  }
});

const body = document.body;
const csrf = body.dataset.csrf || "";

const groupsKey = "mint-rss-collapsed-groups";
const readCollapsedGroups = () => {
  try {
    const saved = JSON.parse(localStorage.getItem(groupsKey));
    return new Set(Array.isArray(saved) ? saved : []);
  } catch {
    return new Set();
  }
};
const saveCollapsedGroups = (groups) => {
  try {
    localStorage.setItem(groupsKey, JSON.stringify([...groups]));
  } catch {
    // 隐私模式下无法写入时只在当前页面生效。
  }
};
const setGroupCollapsed = (group, collapsed) => {
  document.querySelectorAll(".side-group[data-group]").forEach((element) => {
    if (element.dataset.group !== group) return;
    element.classList.toggle("is-collapsed", collapsed);
    element.querySelector(".group-toggle")?.setAttribute("aria-expanded", String(!collapsed));
  });
};
const collapsedGroups = readCollapsedGroups();
collapsedGroups.forEach((group) => setGroupCollapsed(group, true));
document.addEventListener("click", (event) => {
  const toggle = event.target.closest(".group-toggle");
  if (!toggle) return;
  const group = toggle.closest(".side-group")?.dataset.group;
  if (!group) return;
  const collapse = toggle.getAttribute("aria-expanded") !== "false";
  if (collapse) {
    collapsedGroups.add(group);
  } else {
    collapsedGroups.delete(group);
  }
  saveCollapsedGroups(collapsedGroups);
  setGroupCollapsed(group, collapse);
});

const feedMenu = document.getElementById("feed-menu");
const feedMenuItems = feedMenu ? [...feedMenu.querySelectorAll("button")] : [];
let feedMenuContext = null;

const closeFeedMenu = (restoreFocus = false) => {
  if (!feedMenu || feedMenu.hidden) return;
  feedMenu.hidden = true;
  const link = feedMenuContext?.link;
  feedMenuContext = null;
  if (restoreFocus) link?.focus();
};

const menuEdges = (li) => ({ up: !li?.previousElementSibling, down: !li?.nextElementSibling });

const updateMenuEdges = () => {
  if (!feedMenu || !feedMenuContext) return;
  const edges = menuEdges(feedMenuContext.link.closest("li"));
  feedMenu.querySelector('[data-action="up"]').disabled = edges.up;
  feedMenu.querySelector('[data-action="down"]').disabled = edges.down;
  if (document.activeElement?.disabled) {
    (feedMenuItems.find((item) => !item.disabled) || feedMenuItems[0])?.focus();
  }
};

const openFeedMenu = (link, x, y) => {
  const li = link.closest("li");
  const edges = menuEdges(li);
  feedMenuContext = { link, id: link.dataset.feedId };
  feedMenu.querySelector('[data-action="up"]').disabled = edges.up;
  feedMenu.querySelector('[data-action="down"]').disabled = edges.down;
  feedMenu.querySelector('[data-action="pin"]').textContent = link.dataset.feedPinned === "true" ? "取消置顶" : "置顶";
  feedMenu.hidden = false;
  const rect = feedMenu.getBoundingClientRect();
  const margin = 8;
  feedMenu.style.left = `${Math.min(Math.max(x, margin), window.innerWidth - rect.width - margin)}px`;
  feedMenu.style.top = `${Math.min(Math.max(y, margin), window.innerHeight - rect.height - margin)}px`;
  (feedMenuItems.find((item) => !item.disabled) || feedMenuItems[0])?.focus();
};

const moveFeedFromMenu = async (direction) => {
  const context = feedMenuContext;
  if (!context) return;
  document.querySelectorAll(`.side-feed[data-feed-id="${context.id}"]`).forEach((link) => {
    const item = link.closest("li");
    if (!item) return;
    if (direction === "up" && item.previousElementSibling) {
      item.parentElement.insertBefore(item, item.previousElementSibling);
    } else if (direction === "down" && item.nextElementSibling) {
      item.parentElement.insertBefore(item.nextElementSibling, item);
    }
  });
  updateMenuEdges();
  try {
    const response = await fetch(`/subscriptions/${context.id}/move`, {
      method: "POST",
      headers: { "Content-Type": "application/x-www-form-urlencoded" },
      body: new URLSearchParams({ dir: direction, csrf, ajax: "1" }).toString(),
    });
    if (!response.ok) throw new Error("move");
  } catch {
    window.location.reload();
  }
};

const submitFeedAction = (link, action) => {
  const { feedId, feedName, feedPinned } = link.dataset;
  const fields = { csrf };
  if (action === "delete") {
    if (!window.confirm(`删除订阅「${feedName || link.title}」及其全部文章和收藏？`)) return;
    fields.confirm = "yes";
  } else {
    const url = new URL(window.location.href);
    url.searchParams.delete("notice");
    fields.next = url.pathname + url.search;
    fields.value = feedPinned === "true" ? "0" : "1";
  }
  closeFeedMenu();
  const form = document.createElement("form");
  form.method = "post";
  form.action = `/subscriptions/${feedId}/${action}`;
  for (const [name, value] of Object.entries(fields)) {
    const input = document.createElement("input");
    input.type = "hidden";
    input.name = name;
    input.value = value;
    form.append(input);
  }
  document.body.append(form);
  form.submit();
};

if (feedMenu) {
  document.addEventListener("contextmenu", (event) => {
    const link = event.target.closest?.(".side-feed");
    if (!link) return;
    event.preventDefault();
    const rect = link.getBoundingClientRect();
    openFeedMenu(link, event.clientX || rect.left, event.clientY || rect.bottom);
  });
  document.addEventListener("mousedown", (event) => {
    if (!feedMenu.hidden && !feedMenu.contains(event.target)) closeFeedMenu();
  });
  document.addEventListener("scroll", () => closeFeedMenu(), true);
  window.addEventListener("resize", () => closeFeedMenu());
  feedMenu.addEventListener("focusout", (event) => {
    if (!feedMenu.contains(event.relatedTarget)) closeFeedMenu();
  });
  document.addEventListener("keydown", (event) => {
    if (feedMenu.hidden) return;
    if (event.key === "Escape") {
      event.preventDefault();
      closeFeedMenu(true);
      return;
    }
    if (event.key !== "ArrowDown" && event.key !== "ArrowUp") return;
    event.preventDefault();
    const items = feedMenuItems.filter((item) => !item.disabled);
    const index = items.indexOf(document.activeElement);
    const next = event.key === "ArrowDown" ? (index + 1) % items.length : (index - 1 + items.length) % items.length;
    items[next]?.focus();
  });
  feedMenu.addEventListener("click", (event) => {
    const action = event.target.closest("button")?.dataset.action;
    if ((action === "delete" || action === "pin") && feedMenuContext) {
      submitFeedAction(feedMenuContext.link, action);
    } else if (action === "up" || action === "down") {
      moveFeedFromMenu(action);
    }
  });
}

if (menu) {
  let press = null;
  let swipedLink = null;
  let tappedButton = null;
  let visibleActions = null;
  const showActions = (actions) => {
    if (visibleActions) visibleActions.hidden = true;
    visibleActions = actions;
    if (actions) actions.hidden = false;
  };

  menu.addEventListener("pointerdown", (event) => {
    if (!event.isPrimary) return;
    swipedLink = null;
    tappedButton = null;
    press = null;
    const target = event.target.closest(".side-feed, .side-swipe-actions button");
    if (!menu.open || !target || event.pointerType === "mouse") return;
    press = { target, id: event.pointerId, x: event.clientX, y: event.clientY };
  });
  menu.addEventListener("pointercancel", (event) => {
    if (press?.id === event.pointerId) press = null;
  });
  menu.addEventListener("pointerup", (event) => {
    if (press?.id !== event.pointerId) return;
    const { target, x, y } = press;
    press = null;
    const dx = event.clientX - x;
    const dy = event.clientY - y;
    if (target.matches("button")) {
      tappedButton = target;
      if (visibleActions?.contains(target) && Math.hypot(dx, dy) < 12) {
        submitFeedAction(target.closest(".side-feed-row").querySelector(".side-feed"), target.dataset.action);
      }
      return;
    }
    if (Math.abs(dx) < 56 || Math.abs(dx) < Math.abs(dy) * 1.5) return;
    swipedLink = target;
    closeFeedMenu();
    showActions(dx > 0 ? target.parentElement.querySelector(".side-swipe-actions") : null);
  });
  menu.addEventListener("click", (event) => {
    const link = event.target.closest(".side-feed");
    if (link && link === swipedLink && event.detail > 0) {
      event.preventDefault();
      return;
    }
    const button = event.target.closest(".side-swipe-actions button");
    if (button) {
      if (button !== tappedButton || event.detail === 0) {
        submitFeedAction(button.closest(".side-feed-row").querySelector(".side-feed"), button.dataset.action);
      }
    } else if (visibleActions && !visibleActions.parentElement.contains(event.target)) {
      showActions(null);
    }
  });
  menu.addEventListener("toggle", () => {
    if (!menu.open) {
      press = null;
      showActions(null);
    }
  });
}

if (Number(body.dataset.pending) > 0) {
  const initialCheck = Number(body.dataset.lastCheck);
  const labels = document.querySelectorAll("[data-sync-label]");
  const poll = async () => {
    try {
      const response = await fetch("/status", { cache: "no-store", signal: AbortSignal.timeout(5000) });
      if (response.status === 401) {
        const query = new URLSearchParams({ next: window.location.pathname + window.location.search });
        window.location.assign("/login?" + query);
        return;
      }
      if (!response.ok) throw new Error("status");
      const { pending, checked, has_articles } = await response.json();
      const focus = document.activeElement;
      const canReload = !focus?.matches("input, textarea, select") && !menu?.open &&
        feedMenu?.hidden !== false && !document.querySelector(".is-reading");
      if (has_articles && body.dataset.firstArticles === "true" && canReload) {
        window.location.reload();
        return;
      }
      if (pending > 0) {
        labels.forEach((label) => { label.textContent = `正在刷新 ${pending} 个订阅`; });
        window.setTimeout(poll, 1800);
        return;
      }
      labels.forEach((label) => {
        label.textContent = label.parentElement.querySelector("[data-sync-interval]").textContent;
      });
      document.querySelector(".refresh-button")?.removeAttribute("data-loading");
      if (checked >= initialCheck &&
          (body.dataset.page === "reader" || body.dataset.page === "manage") &&
          canReload) {
        window.location.reload();
      }
    } catch {
      window.setTimeout(poll, 5000);
    }
  };
  window.setTimeout(poll, 900);
}
