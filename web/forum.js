const localTime = new Intl.DateTimeFormat(document.documentElement.lang, {
  dateStyle: "medium",
  timeStyle: "short",
});

for (const element of document.querySelectorAll("time[datetime]")) {
  const date = new Date(element.dateTime);
  if (!Number.isNaN(date.getTime())) {
    element.textContent = localTime.format(date);
  }
}

for (const toggle of document.querySelectorAll("[data-reply-toggle]")) {
  const form = document.getElementById(toggle.getAttribute("aria-controls"));
  form.hidden = true;
  toggle.hidden = false;
  toggle.addEventListener("click", () => {
    form.hidden = !form.hidden;
    toggle.setAttribute("aria-expanded", String(!form.hidden));
    if (!form.hidden) {
      form.querySelector("textarea").focus();
    }
  });
}

function openLinkedReplies() {
  const target = document.getElementById(window.location.hash.slice(1));
  const replies = target?.closest("details[data-replies]");
  if (replies && !replies.open) {
    replies.open = true;
    target.scrollIntoView();
  }
}

openLinkedReplies();
window.addEventListener("hashchange", openLinkedReplies);

const browserAPI = document.body.dataset.browserApi;

function trackFeedImpressions(feed) {
  const visible = new Set();
  const timers = new Map();
  const sent = new Set();

  function stop(card) {
    window.clearTimeout(timers.get(card));
    timers.delete(card);
  }

  function begin(card) {
    if (document.visibilityState !== "visible" || timers.has(card) || sent.has(card)) return;
    timers.set(card, window.setTimeout(() => {
      timers.delete(card);
      if (document.visibilityState !== "visible" || !visible.has(card)) return;
      sent.add(card);
      observer.unobserve(card);
      visible.delete(card);
      const body = new URLSearchParams({ post_id: card.dataset.feedPost, view_id: feed.dataset.feedView });
      const endpoint = browserAPI ? new URL("/feed/impressions", browserAPI) : "/feed/impressions";
      fetch(endpoint, { method: "POST", body, keepalive: true, credentials: "include" }).catch(() => {});
    }, 1000));
  }

  const observer = new IntersectionObserver(entries => {
    for (const entry of entries) {
      const card = entry.target;
      if (entry.isIntersecting && entry.intersectionRatio >= 0.5) {
        visible.add(card);
        begin(card);
      } else {
        visible.delete(card);
        stop(card);
      }
    }
  }, { threshold: [0.5] });
  for (const card of feed.querySelectorAll("[data-feed-post]")) observer.observe(card);
  document.addEventListener("visibilitychange", () => {
    if (document.visibilityState === "visible") {
      visible.forEach(begin);
    } else {
      timers.forEach((_, card) => stop(card));
    }
  });
}

const freshFeed = document.querySelector("[data-feed-view]");
if (freshFeed && "IntersectionObserver" in window) trackFeedImpressions(freshFeed);

const avatarDialog = document.querySelector("[data-avatar-dialog]");
if (avatarDialog && typeof avatarDialog.showModal === "function") {
  const image = avatarDialog.querySelector("img");
  for (const link of document.querySelectorAll("[data-avatar-open]")) {
    link.addEventListener("click", event => {
      if (event.button !== 0 || event.ctrlKey || event.metaKey || event.shiftKey || event.altKey) return;
      event.preventDefault();
      image.alt = link.querySelector("img").alt;
      image.src = link.href;
      avatarDialog.showModal();
    });
  }
  avatarDialog.addEventListener("close", () => {
    if (!avatarDialog.open) image.removeAttribute("src");
  });
}

const deadlineInput = document.querySelector("input[name=deadline_local]");
if (deadlineInput) {
  deadlineInput.addEventListener("input", () => deadlineInput.setCustomValidity(""));
  deadlineInput.form.addEventListener("submit", event => {
    const offsetField = deadlineInput.form.elements.deadline_offset;
    offsetField.value = "";
    if (!deadlineInput.value) return;
    const date = new Date(deadlineInput.value);
    const offset = date.getTimezoneOffset();
    const local = Number.isFinite(offset)
      ? new Date(date.getTime() - offset * 60_000).toISOString().slice(0, 16)
      : "";
    if (local !== deadlineInput.value || date.getTime() <= Date.now()) {
      event.preventDefault();
      deadlineInput.setCustomValidity("Выберите существующие дату и время в будущем.");
      deadlineInput.reportValidity();
      return;
    }
    offsetField.value = String(-offset);
  });
}

for (const deadline of document.querySelectorAll("time[data-expiry]")) {
  const post = deadline.closest("[data-expiring-post]");
  const expires = Date.parse(deadline.dateTime);
  function removeWhenExpired() {
    const remaining = expires - Date.now();
    if (remaining > 0) {
      window.setTimeout(removeWhenExpired, Math.min(remaining, 3_600_000));
    } else if (post.hasAttribute("data-post-detail")) {
      const notice = document.createElement("p");
      notice.setAttribute("role", "status");
      notice.textContent = "Дедлайн истёк. Пост удалён.";
      post.replaceChildren(notice);
    } else {
      post.remove();
    }
  }
  if (post && Number.isFinite(expires)) removeWhenExpired();
}

for (const form of document.querySelectorAll("form[data-confirm-delete]")) {
  form.addEventListener("submit", event => {
    if (!window.confirm(form.dataset.confirmDelete)) event.preventDefault();
  });
}

if (browserAPI) {
  const pending = new WeakSet();
  document.addEventListener("submit", async event => {
    const form = event.target;
    if (event.defaultPrevented || form.method !== "post" || new URL(form.action).origin !== location.origin) return;
    event.preventDefault();
    if (pending.has(form)) return;
    pending.add(form);
    form.setAttribute("aria-busy", "true");

    let feedback = form.querySelector("[data-request-error]");
    if (!feedback) {
      feedback = document.createElement("p");
      feedback.className = "feedback error";
      feedback.dataset.requestError = "";
      feedback.setAttribute("role", "alert");
      form.prepend(feedback);
    }
    feedback.hidden = true;
    try {
      const url = new URL(form.action);
      const endpoint = new URL(url.pathname + url.search, browserAPI);
      const fields = new FormData(form, event.submitter);
      const body = form.enctype === "multipart/form-data" ? fields : new URLSearchParams(fields);
      const response = await fetch(endpoint, {
        method: "POST", body, credentials: "include", redirect: "error", headers: { Accept: "application/json" },
      });
      if (response.headers.get("Content-Type")?.includes("application/json")) {
        const result = await response.json();
        if (response.ok && result.redirect?.startsWith("/") && !result.redirect.startsWith("//")) {
          const destination = new URL(result.redirect, location.origin);
          if (destination.origin === location.origin) {
            if (destination.pathname === location.pathname && destination.search === location.search) {
              history.replaceState(null, "", destination);
              location.reload();
            } else {
              location.assign(destination);
            }
            return;
          }
        }
        feedback.textContent = result.Error || "Не удалось выполнить запрос.";
      } else {
        feedback.textContent = response.ok ? "Не удалось выполнить запрос." : (await response.text()).trim();
      }
    } catch {
      feedback.textContent = "Сервер форума недоступен. Попробуйте ещё раз.";
    } finally {
      pending.delete(form);
      form.removeAttribute("aria-busy");
    }
    feedback.hidden = false;
  });
}
