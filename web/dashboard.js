"use strict";

const byId = (id) => document.getElementById(id);
const clock = new Intl.DateTimeFormat(undefined, { hour: "2-digit", minute: "2-digit", second: "2-digit" });
const dateTime = new Intl.DateTimeFormat(undefined, { dateStyle: "short", timeStyle: "medium" });
let snapshot;
let selectedEndpoint;

function element(tag, text, className) {
  const node = document.createElement(tag);
  if (text !== undefined) node.textContent = text;
  if (className) node.className = className;
  return node;
}

function tone(outcome) {
  if (!outcome) return "unused";
  return outcome === "UP" ? "up" : "issue";
}

function badge(outcome) {
  return element("span", outcome || "PENDING", "pill " + tone(outcome));
}

function timestamp(value, full = false) {
  const date = new Date(value);
  const long = dateTime.format(date);
  const today = date.toDateString() === new Date().toDateString();
  const node = element("time", full || !today ? long : clock.format(date));
  node.dateTime = value;
  node.title = long;
  return node;
}

function milliseconds(number) {
  return number.toLocaleString(undefined, { maximumFractionDigits: number < 10 ? 2 : 1 });
}

function metric(id, number, unit) {
  byId(id).replaceChildren(document.createTextNode(number), element("small", unit));
}

function renderSummary() {
  const endpoints = snapshot.endpoints;
  const latest = snapshot.lastBatchCompletedAt ? endpoints.map((entry) => entry.checks.at(-1)).filter(Boolean) : [];
  byId("restored").hidden = Boolean(snapshot.lastBatchCompletedAt) || !endpoints.some((entry) => entry.checks.length);
  const healthy = latest.filter((check) => check.outcome === "UP").length;
  const issues = latest.length - healthy;
  metric("up-value", latest.length ? healthy : "—", " / " + endpoints.length);
  byId("health-ring").style.setProperty("--fraction", (100 * healthy / endpoints.length) + "%");
  const pending = endpoints.length - latest.length;
  const notes = [];
  if (issues) notes.push(issues + (issues === 1 ? " endpoint has an issue" : " endpoints have issues"));
  if (pending) notes.push(pending + " awaiting a check");
  byId("up-note").textContent = notes.join(" · ") || "All endpoints responded with 2xx";

  let total = 0;
  let successes = 0;
  for (const entry of endpoints) {
    total += entry.checks.length;
    successes += entry.checks.filter((check) => check.outcome === "UP").length;
  }
  metric("rate", total ? (100 * successes / total).toLocaleString(undefined, { maximumFractionDigits: 1 }) : "—", total ? "%" : "");
  byId("rate-note").textContent = successes + " of " + total + " retained checks";
  const replies = latest.filter((check) => check.status);
  const sum = replies.reduce((ms, check) => ms + check.elapsedMs, 0);
  metric("response", replies.length ? milliseconds(sum / replies.length) : "—", replies.length ? " ms" : "");
  byId("source").textContent = "Monitoring " + endpoints.length + (endpoints.length === 1 ? " endpoint from " : " endpoints from ") + snapshot.source;
  byId("cadence").textContent = "Check interval · " + snapshot.interval.replace(/(\d+m)0s$/, "$1");
}

function renderBatchStatus() {
  const status = byId("batch-status");
  const { batchStartedAt, lastBatchCompletedAt } = snapshot;
  const parts = [];
  if (batchStartedAt) parts.push("Batch in progress since ", timestamp(batchStartedAt));
  if (lastBatchCompletedAt) {
    if (parts.length) parts.push(" · ");
    parts.push("Last batch completed at ", timestamp(lastBatchCompletedAt));
  }
  status.replaceChildren(...(parts.length ? parts : ["Waiting for the first batch"]));
}

function historyButton(entry, index) {
  const button = element("button", undefined, "series");
  button.type = "button";
  button.dataset.index = index;
  button.setAttribute("aria-label", "View check history for " + entry.url);
  button.title = "View check history for " + entry.url;
  const recent = entry.checks.slice(-16);
  for (let i = recent.length - 16; i < recent.length; i++) {
    const sample = recent[i];
    const bar = element("i", undefined, tone(sample?.outcome));
    bar.setAttribute("aria-hidden", "true");
    if (sample) bar.title = dateTime.format(new Date(sample.checkedAt)) + " · " + sample.outcome;
    button.append(bar);
  }
  return button;
}

function cell(label, content) {
  const td = element("td");
  td.dataset.label = label;
  td.append(content);
  return td;
}

function renderEndpoints() {
  const rows = document.createDocumentFragment();
  const filter = byId("filter").value;
  const focused = document.activeElement.dataset.index;
  snapshot.endpoints.forEach((entry, index) => {
    const check = snapshot.lastBatchCompletedAt ? entry.checks.at(-1) : undefined;
    if (filter !== "all" && tone(check?.outcome) !== (filter === "up" ? "up" : "issue")) return;
    const row = element("tr");
    const url = element("th", entry.url, "url");
    url.scope = "row";
    row.append(url, cell("Status", badge(check?.outcome)), cell("HTTP", check?.status || "—"),
      cell("Response", check ? milliseconds(check.elapsedMs) + " ms" : "—"),
      cell("Last checked", check ? timestamp(check.checkedAt) : "—"), cell("Recent checks", historyButton(entry, index)));
    rows.append(row);
  });
  byId("empty").hidden = rows.childElementCount > 0;
  byId("empty").textContent = "No endpoints match this status.";
  byId("endpoints").replaceChildren(rows);
  if (focused !== undefined) document.querySelector('button[data-index="' + focused + '"]')?.focus({ preventScroll: true });
}

function renderChanges() {
  const changes = [];
  for (const entry of snapshot.endpoints) {
    for (let i = 1; i < entry.checks.length; i++) {
      const before = entry.checks[i - 1].outcome;
      const after = entry.checks[i];
      if (before !== after.outcome) changes.push({ url: entry.url, before, after });
    }
  }
  changes.sort((a, b) => Date.parse(b.after.checkedAt) - Date.parse(a.after.checkedAt));
  const rows = changes.slice(0, 8).map(({ url, before, after }) => {
    const row = element("li");
    const transition = element("span", undefined, "transition");
    transition.append(badge(before), " → ", badge(after.outcome));
    row.append(element("span", url, "url"), transition, timestamp(after.checkedAt));
    return row;
  });
  byId("changes").replaceChildren(...rows);
  byId("no-changes").hidden = rows.length > 0;
  byId("no-changes").textContent = "No status changes in the retained checks.";
}

function renderHistory() {
  const entry = snapshot.endpoints[selectedEndpoint];
  if (!entry) {
    byId("detail").close();
    return;
  }
  byId("detail-url").textContent = entry.url;
  byId("detail-count").textContent = entry.checks.length + " of " + snapshot.limit + " checks · Newest first";
  const rows = entry.checks.slice().reverse().map((check) => {
    const row = element("tr");
    row.append(cell("Checked at", timestamp(check.checkedAt, true)), cell("Status", badge(check.outcome)),
      cell("HTTP", check.status || "—"), cell("Response", milliseconds(check.elapsedMs) + " ms"), cell("Detail", check.reason || "—"));
    return row;
  });
  byId("history").replaceChildren(...rows);
}

byId("filter").addEventListener("change", () => { if (snapshot) renderEndpoints(); });
byId("endpoints").addEventListener("click", (event) => {
  const button = event.target.closest("button[data-index]");
  if (!button) return;
  selectedEndpoint = Number(button.dataset.index);
  renderHistory();
  byId("detail").showModal();
});
byId("detail").addEventListener("close", () => {
  document.querySelector('button[data-index="' + selectedEndpoint + '"]')?.focus({ preventScroll: true });
});

function connection(online) {
  const node = byId("connection");
  const state = online ? "live" : "offline";
  if (node.className !== state) {
    node.className = state;
    node.lastElementChild.textContent = online ? "Connected" : "Disconnected";
  }
  const problems = [];
  if (online && snapshot.historyBackup) {
    problems.push("Saved history could not be read. It was moved to " + snapshot.historyBackup + " and monitoring started without it.");
  }
  if (online && snapshot.saveError) problems.push("History could not be saved: " + snapshot.saveError);
  const notice = online ? problems.join(" ") :
    (snapshot ? "Connection lost. Showing the last received checks. Reconnecting…" : "Cannot reach the monitor. Reconnecting…");
  byId("notice").hidden = !notice;
  if (byId("notice").textContent !== notice) byId("notice").textContent = notice;
}

let etag;
async function refresh() {
  try {
    const headers = etag ? { "If-None-Match": etag } : {};
    // while the held endpoint data is still current, the monitor leaves it out
    const held = snapshot?.endpointsTag;
    const url = held ? "/api/status?endpointsTag=" + encodeURIComponent(held) : "/api/status";
    const response = await fetch(url, { cache: "no-store", headers, signal: AbortSignal.timeout(5000) });
    if (response.status !== 304) {
      if (!response.ok) throw new Error("Monitor unavailable");
      const next = await response.json();
      next.endpoints ??= snapshot.endpoints;
      snapshot = next;
      renderSummary();
      renderBatchStatus();
      renderEndpoints();
      renderChanges();
      if (byId("detail").open) renderHistory();
      etag = response.headers.get("ETag") || undefined;
    }
    connection(true);
  } catch {
    connection(false);
  } finally {
    window.setTimeout(refresh, 2000);
  }
}
refresh();
