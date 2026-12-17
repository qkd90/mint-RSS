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

document.querySelectorAll("[data-resize-pane]").forEach((handle) => {
  const pane = document.getElementById(handle.getAttribute("aria-controls"));
  const isRail = handle.dataset.resizePane === "rail";
  const shell = pane.closest(".app-shell");
  const articlePane = document.getElementById("article-pane");
  const workspace = shell.querySelector(".workspace");
  const key = `mint-rss-${handle.dataset.resizePane}-width`;
  const variable = `--user-${handle.dataset.resizePane}-width`;
  const min = isRail ? 184 : 236;
  let preferred = 0;
  let drag = null;
  try {
    preferred = Number(localStorage.getItem(key)) || 0;
  } catch {
    // 浏览器限制存储时，仍可调整当前页面。
  }
  const limit = () => Math.max(min, isRail ?
    Math.min(440, shell.clientWidth - (articlePane?.offsetWidth || 0) - 336) :
    Math.min(740, workspace.clientWidth - 336));
  const apply = (width) => {
    const max = limit();
    const value = Math.max(min, Math.min(max, Math.round(width)));
    if (width > 0) shell.style.setProperty(variable, `${value}px`);
    else shell.style.removeProperty(variable);
    handle.setAttribute("aria-valuemin", String(min));
    handle.setAttribute("aria-valuemax", String(max));
    handle.setAttribute("aria-valuenow", String(pane.offsetWidth));
    return value;
  };
  const save = (width) => {
    preferred = width;
    try {
      if (width > 0) localStorage.setItem(key, String(width));
      else localStorage.removeItem(key);
    } catch {
      // 当前页面已应用调整。
    }
  };
  const sync = () => {
    if (handle.offsetWidth && !drag) apply(preferred);
  };
  sync();
  window.addEventListener("resize", sync);
  handle.addEventListener("pointerdown", (event) => {
    if (!event.isPrimary || event.button !== 0) return;
    handle.focus({ preventScroll: true });
    handle.setPointerCapture(event.pointerId);
    drag = { x: event.clientX, width: pane.offsetWidth };
    handle.dataset.dragging = "true";
    body.classList.add("is-resizing");
    event.preventDefault();
  });
  handle.addEventListener("pointermove", (event) => {
    if (drag) apply(Math.max(min, drag.width + event.clientX - drag.x));
  });
  handle.addEventListener("lostpointercapture", () => {
    if (!drag) return;
    if (pane.offsetWidth !== drag.width) save(pane.offsetWidth);
    drag = null;
    delete handle.dataset.dragging;
    body.classList.remove("is-resizing");
  });
  handle.addEventListener("keydown", (event) => {
    const width = pane.offsetWidth;
    const values = { ArrowLeft: width - 16, ArrowRight: width + 16, Home: min, End: limit() };
    if (!Object.hasOwn(values, event.key)) return;
    event.preventDefault();
    save(apply(values[event.key]));
  });
  handle.addEventListener("dblclick", () => {
    save(0);
    apply(0);
  });
});

const groupsKey = "mint-rss-expanded-groups";
const readExpandedGroups = () => {
  try {
    const saved = JSON.parse(localStorage.getItem(groupsKey));
    return new Set(Array.isArray(saved) ? saved : []);
  } catch {
    return new Set();
  }
};
const saveExpandedGroups = (groups) => {
  try {
    localStorage.setItem(groupsKey, JSON.stringify([...groups]));
  } catch {
    // 隐私模式下无法写入时只在当前页面生效。
  }
};
const setGroupExpanded = (group, expanded) => {
  document.querySelectorAll(".side-group[data-group]").forEach((element) => {
    if (element.dataset.group !== group) return;
    element.classList.toggle("is-collapsed", !expanded);
    element.querySelector(".group-toggle")?.setAttribute("aria-expanded", String(expanded));
  });
};
const expandedGroups = readExpandedGroups();
expandedGroups.forEach((group) => setGroupExpanded(group, true));
document.addEventListener("click", (event) => {
  const toggle = event.target.closest(".group-toggle");
  if (!toggle) return;
  const group = toggle.closest(".side-group")?.dataset.group;
  if (group === undefined) return;
  const expand = toggle.getAttribute("aria-expanded") === "false";
  if (expand) {
    expandedGroups.add(group);
  } else {
    expandedGroups.delete(group);
  }
  saveExpandedGroups(expandedGroups);
  setGroupExpanded(group, expand);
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
    if (!window.confirm(`确认删除订阅「${feedName || link.title}」？它的文章、收藏和浏览记录也会一并删除。`)) return;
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

document.querySelector("[data-delete-feed]")?.addEventListener("click", (event) => {
  // 脚本不可用时，仍可展开详情在原页确认删除。
  event.preventDefault();
  submitFeedAction(event.currentTarget, "delete");
});

const sortRead = document.querySelector("[data-sort-read]");
if (sortRead) {
  const heading = sortRead.closest("th");
  const list = sortRead.closest("table").tBodies[0];
  const rows = [...list.rows];
  sortRead.addEventListener("click", (event) => {
    const current = heading.getAttribute("aria-sort");
    const order = event.target.dataset.order || (current === "descending" ? "ascending" : "descending");
    const direction = order === "ascending" ? 1 : -1;
    heading.setAttribute("aria-sort", order);
    rows.sort((a, b) => direction * (Number(a.dataset.readCount) - Number(b.dataset.readCount)));
    list.append(...rows);
  });
}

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

const nextBatch = document.querySelector("[data-next-batch]");
const pullFeedback = document.querySelector("[data-pull-feedback]");
if (nextBatch && pullFeedback) {
  const list = nextBatch.closest(".article-list");
  const scroll = pullFeedback.closest(".stream-scroll");
  let pull = null;
  const resetPull = () => {
    pull = null;
    pullFeedback.hidden = true;
  };
  list.addEventListener("touchstart", (event) => {
    resetPull();
    if (event.touches.length !== 1 || window.scrollY > 1 || scroll.scrollTop > 1 ||
        (menu?.open && menu.getClientRects().length > 0) || feedMenu?.hidden === false ||
        event.target.closest(".stream-heading a, .pagination")) return;
    const touch = event.touches[0];
    pull = { id: touch.identifier, x: touch.clientX, y: touch.clientY, started: false, ready: false };
  }, { passive: true });
  list.addEventListener("touchmove", (event) => {
    if (!pull) return;
    const touch = event.touches[0];
    if (event.touches.length !== 1 || touch.identifier !== pull.id) {
      resetPull();
      return;
    }
    const distance = touch.clientY - pull.y;
    const across = Math.abs(touch.clientX - pull.x);
    if (!pull.started) {
      if (Math.max(Math.abs(distance), across) < 4) return;
      if (distance <= across || window.scrollY > 1 || scroll.scrollTop > 1) {
        resetPull();
        return;
      }
      pull.started = true;
    }
    // 确认是从顶部向下拖动后才接管，保留其他方向的原生滚动。
    if (event.cancelable) event.preventDefault();
    const ready = distance >= 72 && distance > across;
    if (pullFeedback.hidden || pull.ready !== ready) {
      pullFeedback.textContent = ready ? "松开换一批" : "下拉换一批";
      pullFeedback.hidden = false;
    }
    pull.ready = ready;
  }, { passive: false });
  list.addEventListener("touchend", (event) => {
    if (pull?.started && event.cancelable) event.preventDefault();
    if (!pull?.ready || event.touches.length !== 0) {
      resetPull();
      return;
    }
    pull = null;
    pullFeedback.textContent = "正在换一批…";
    window.location.assign(nextBatch.href);
  });
  list.addEventListener("touchcancel", resetPull);
  window.addEventListener("pageshow", resetPull);
}

const toggleTranslation = document.querySelector("[data-toggle-translation]");
toggleTranslation?.addEventListener("click", () => {
  const hidden = document.querySelector(".reading-content").classList.toggle("hide-translation");
  toggleTranslation.querySelector("[data-translate-label]").textContent = hidden ? "显示译文" : "隐藏译文";
  toggleTranslation.setAttribute("aria-expanded", String(!hidden));
});

const translateButton = document.querySelector("[data-translate]");
const translateLabel = translateButton?.querySelector("[data-translate-label]");
const translateIdleLabel = translateLabel?.textContent;
const translationProgress = document.querySelector("[data-translation-progress]");
const translationKey = "mint-rss-translation-jobs";
const translationJobs = new Map();
try {
  for (const [id, started] of JSON.parse(sessionStorage.getItem(translationKey) || "[]")) {
    if (/^\d+$/.test(id) && Number.isFinite(started)) translationJobs.set(id, started);
  }
} catch {
  // 页面仍可从服务端恢复进行中的任务。
}
for (const id of (body.dataset.translating || "").split(/\s+/).filter(Boolean)) {
  if (!translationJobs.has(id)) translationJobs.set(id, Date.now());
}

const updateTranslationProgress = (updatePage = true) => {
  try {
    sessionStorage.setItem(translationKey, JSON.stringify([...translationJobs]));
  } catch {
    // 当前页仍会检查任务状态。
  }
  if (!updatePage) return;
  const currentPending = translationJobs.has(translateButton?.dataset.translate);
  if (translateButton) {
    translateButton.disabled = currentPending;
    translateButton.setAttribute("aria-busy", String(currentPending));
    translateLabel.textContent = currentPending ? "翻译中…" : translateIdleLabel;
  }
  translationProgress.hidden = translationJobs.size <= Number(currentPending);
  translationProgress.textContent = translationProgress.hidden ? "" : "翻译中…";
};

const showTranslationError = (id, message, loginURL) => {
  if (id !== translateButton?.dataset.translate) {
    if (!translationJobs.size) {
      translationProgress.textContent = message;
      translationProgress.hidden = false;
    }
    return;
  }
  const error = document.querySelector("[data-translate-error]");
  const login = error.querySelector("[data-translate-login]");
  error.querySelector("[data-translate-message]").textContent = message;
  login.hidden = !loginURL;
  if (loginURL) login.href = loginURL;
  else login.removeAttribute("href");
  error.hidden = false;
};

let translationTimer;
const pollTranslationJobs = async () => {
  const outcomes = await Promise.all([...translationJobs].map(async ([id, started]) => {
    try {
      const response = await fetch(`/articles/${id}/translation`, { cache: "no-store", signal: AbortSignal.timeout(5000) });
      const job = await response.json();
      if (job.state === "done" || job.state === "failed") return { id, ...job };
      if (job.state === "idle" && Date.now() - started > 12000) {
        return { id, state: "failed", error: "翻译任务未启动，请重新点击翻译" };
      }
    } catch {
      // 连接短暂中断时保留等待状态，继续读取后台任务。
    }
    return null;
  }));
  const finished = outcomes.filter(Boolean);
  finished.forEach(({ id }) => translationJobs.delete(id));
  const needsReload = finished.some((job) => job.state === "done");
  updateTranslationProgress(!needsReload);
  if (needsReload) {
    const currentDone = finished.some((job) => job.id === translateButton?.dataset.translate && job.state === "done");
    const currentURL = currentDone ? translateButton.dataset.articleUrl : document.querySelector("[data-reader-url]")?.dataset.readerUrl;
    if (currentURL) window.location.replace(currentURL);
    else window.location.reload();
    return;
  }
  finished.forEach((job) => showTranslationError(job.id, job.error, job.login_url));
  translationTimer = undefined;
  scheduleTranslationPoll();
};

const scheduleTranslationPoll = () => {
  if (translationJobs.size && translationTimer === undefined) {
    translationTimer = setTimeout(pollTranslationJobs, 1200);
  }
};

translateButton?.addEventListener("click", async () => {
  const id = translateButton.dataset.translate;
  translationJobs.set(id, Date.now());
  document.querySelector("[data-translate-error]").hidden = true;
  updateTranslationProgress();
  scheduleTranslationPoll();
  try {
    const response = await fetch(`/articles/${id}/translate`, {
      method: "POST",
      headers: { "Content-Type": "application/x-www-form-urlencoded" },
      body: new URLSearchParams({ csrf }).toString(),
      keepalive: true,
    });
    if (!response.ok) {
      const data = response.headers.get("content-type")?.includes("application/json") ? await response.json() : {};
      translationJobs.delete(id);
      updateTranslationProgress();
      showTranslationError(id, data.error || "翻译请求失败，请刷新页面后重试", data.login_url);
    }
  } catch {
    // 页面切换可能中断响应，后台任务状态由轮询确认。
  }
});
updateTranslationProgress();
scheduleTranslationPoll();

const historyForm = document.querySelector("[data-history-sync]");
if (historyForm?.querySelector("button").disabled) {
  const message = document.querySelector("[data-history-status]");
  const pollHistory = async () => {
    try {
      const response = await fetch(historyForm.action, { cache: "no-store", signal: AbortSignal.timeout(5000) });
      if (response.status === 404 || response.status === 401 || response.redirected) {
        window.location.reload();
        return;
      }
      if (!response.ok) throw new Error("history");
      const status = await response.json();
      if (status.message) message.textContent = status.message;
      if (status.pending) {
        window.setTimeout(pollHistory, 1500);
        return;
      }
      historyForm.querySelector("button").disabled = false;
      if (!document.querySelector(".is-reading") && !document.activeElement?.matches("input, textarea, select") &&
          !menu?.open && feedMenu?.hidden !== false) {
        window.location.reload();
      }
    } catch {
      window.setTimeout(pollHistory, 5000);
    }
  };
  window.setTimeout(pollHistory, 900);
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
        feedMenu?.hidden !== false && pullFeedback?.hidden !== false && !document.querySelector(".is-reading");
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
        label.textContent = "手动刷新";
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
