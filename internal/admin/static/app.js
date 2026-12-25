"use strict";

// ---- helpers ---------------------------------------------------------

const isUserPage = location.pathname.startsWith("/user");
let csrf = "";
let userToken = "";
let signedIn = false;

class APIError extends Error {
  constructor(status, message) { super(message); this.status = status; }
}

async function api(method, path, body, { signal } = {}) {
  const headers = { "Accept": "application/json" };
  if (body !== undefined) headers["Content-Type"] = "application/json";
  if (isUserPage) headers["Authorization"] = "Bearer " + userToken;
  else if (method !== "GET") headers["X-CSRF-Token"] = csrf;
  const base = isUserPage ? "/user/api/" : "/admin/api/";
  const resp = await fetch(base + path, {
    method, headers, credentials: "same-origin", signal,
    body: body === undefined ? undefined : JSON.stringify(body),
  });
  const data = await resp.json().catch(() => ({}));
  if (resp.status === 401 && path !== "login" && (!isUserPage || signedIn)) {
    if (isUserPage) userToken = "";
    showLogin();
    throw new APIError(401, data.error || "signed out");
  }
  if (!resp.ok) throw new APIError(resp.status, data.error || resp.statusText);
  return data;
}

// h builds an element. props: class, text, on<event>, dataset-free attrs;
// children are nodes or strings (always text, never HTML).
function h(tag, props, ...children) {
  const node = document.createElement(tag);
  for (const [key, value] of Object.entries(props || {})) {
    if (value === undefined || value === null || value === false) continue;
    if (key === "class") node.className = value;
    else if (key === "text") node.textContent = value;
    else if (key.startsWith("on")) node.addEventListener(key.slice(2), value);
    else if (key === "value") node.value = value;
    // CSSOM, not the style attribute: the CSP forbids inline styles.
    else if (key === "style") node.style.cssText = value;
    else node.setAttribute(key, value === true ? "" : value);
  }
  for (const child of children.flat(Infinity)) {
    if (child === null || child === undefined || child === false) continue;
    node.append(child instanceof Node ? child : String(child));
  }
  return node;
}

let toastTimer;
function toast(message, bad) {
  const box = document.getElementById("toast");
  box.textContent = message;
  box.className = "show" + (bad ? " bad" : "");
  clearTimeout(toastTimer);
  toastTimer = setTimeout(() => { box.className = ""; }, bad ? 6000 : 2500);
}

// guarded runs an async action, reporting failures as a toast.
async function guarded(action, button) {
  if (button) button.disabled = true;
  try { return await action(); }
  catch (err) { if (err.name !== "AbortError" && err.status !== 401) toast(err.message, true); }
  finally { if (button) button.disabled = false; }
}

// term shows a word with its meaning on hover.
const term = (text, hint) => hint ? h("span", { title: hint }, text) : text;

// stack shows a main value over smaller secondary lines; empty lines are
// left out.
function stack(main, ...lines) {
  return h("div", {}, h("div", {}, main),
    lines.filter(l => l !== null && l !== undefined && l !== "").map(l => h("div", { class: "sub" }, l)));
}

// joined puts the non-empty parts on one line, separated by " · ".
const joined = (...parts) => parts.filter(Boolean).join(" · ");

// A key's hash (hex SHA-256 of the key) identifies it; the UI shows a
// prefix, like git's short hashes, and the whole hash on hover.
const SHORT_HASH = 8;
const shortHash = hash => hash.slice(0, SHORT_HASH);
const hashText = hash => h("span", { class: "mono muted", title: hash }, shortHash(hash));
const SYSTEM_KEY_PREFIX = "system:";
const isSystemKey = hash => typeof hash === "string" && hash.startsWith(SYSTEM_KEY_PREFIX);
const systemKeyLabel = (name, hash) => name || hash.slice(SYSTEM_KEY_PREFIX.length);
// keyName is the key's name and short hash; text-only places (menus,
// chart tips) use keyText. System keys (e.g. "system:warmup") have no hash.
const keyName = (name, hash) => isSystemKey(hash)
  ? h("span", { class: "muted", title: hash }, systemKeyLabel(name, hash))
  : h("span", {}, name ? name + " " : "", hashText(hash));
const keyText = (name, hash) => isSystemKey(hash)
  ? systemKeyLabel(name, hash)
  : (name ? `${name} (${shortHash(hash)})` : shortHash(hash));

// table renders rows; a column's hint explains its title on hover. A num
// column aligns right; a fit column is as narrow as its content, leaving
// spare width to the others. afterRow, when set, appends an extra row (such
// as a colspan expansion) after a row's tr.
function table(columns, rows, rowClass, afterRow) {
  const cellClass = c => [c.num && "num", c.fit && "fit", c.actions && "actions-cell", c.cls].filter(Boolean).join(" ");
  return h("div", { class: "table-wrap" }, h("table", {},
    h("thead", {}, h("tr", {}, columns.map(c => h("th", { class: cellClass(c) }, term(c.title, c.hint))))),
    h("tbody", {}, rows.length === 0
      ? h("tr", {}, h("td", { colspan: columns.length, class: "muted" }, t("common.nothing_yet")))
      : rows.map(row => [
          h("tr", { class: rowClass ? rowClass(row) : "" },
            columns.map(c => h("td", { class: cellClass(c) }, c.cell(row)))),
          afterRow ? afterRow(row, columns.length) : null,
        ]))));
}

// ---- shell -----------------------------------------------------------

const views = {};
let cleanup = null;

function showLogin() {
  stopView();
  signedIn = false;
  document.getElementById("app").hidden = true;
  document.getElementById("login").hidden = false;
  document.getElementById("login-password").focus();
}

function stopView() {
  if (cleanup) cleanup();
  cleanup = null;
}

function route() {
  if (isUserPage) return;
  stopView();
  // "#upstream/12" opens the view "upstream" with the argument "12".
  const [name, ...args] = (location.hash || "#accounts").slice(1).split("/");
  const view = views[name] ? name : "accounts";
  const tab = view === "upstream" ? "calls" : view === "flagged" ? "settings" : view;
  for (const a of document.querySelectorAll("#tabs a")) a.classList.toggle("active", a.getAttribute("href") === "#" + tab);
  const container = document.getElementById("view");
  container.replaceChildren();
  cleanup = views[view](container, ...args) || null;
}

async function start() {
  try {
    const session = await api("GET", "session");
    csrf = session.csrf;
  } catch (err) {
    if (err.status !== 401) toast(err.message, true);
    return;
  }
  signedIn = true;
  document.getElementById("login").hidden = true;
  document.getElementById("app").hidden = false;
  route();
}

function startUser(keyData) {
  stopView();
  signedIn = true;
  document.getElementById("login").hidden = true;
  document.getElementById("app").hidden = false;
  const container = document.getElementById("view");
  container.replaceChildren();
  cleanup = views.user(container, keyData) || null;
}

// boot loads the UI text before anything is shown; without it the page
// cannot render, so the failure replaces the page.
async function boot() {
  try {
    await i18n.load();
  } catch (err) {
    document.body.textContent = `agyrelay: could not load the UI text (${err.message})`;
    return;
  }
  i18n.apply(document);
  if (isUserPage) {
    document.getElementById("login-label").textContent = t("user.key");
    document.getElementById("login-password").autocomplete = "off";
    document.getElementById("tabs").replaceChildren();
    showLogin();
    return;
  }
  start();
}

document.getElementById("login-form").addEventListener("submit", async event => {
  event.preventDefault();
  const input = document.getElementById("login-password");
  const error = document.getElementById("login-error");
  error.textContent = "";
  try {
    if (isUserPage) {
      userToken = input.value.trim();
      const data = await api("GET", "key");
      input.value = "";
      startUser(data);
      return;
    }
    const data = await api("POST", "login", { password: input.value });
    csrf = data.csrf;
    input.value = "";
    start();
  } catch (err) {
    error.textContent = err.message;
  }
});

document.getElementById("logout").addEventListener("click", () => guarded(async () => {
  if (isUserPage) {
    userToken = "";
    showLogin();
    return;
  }
  await api("POST", "logout");
  csrf = "";
  showLogin();
}));

window.addEventListener("hashchange", route);
window.addEventListener("DOMContentLoaded", boot);

// polling refreshes a view every interval while it is shown.
function polling(container, interval, render) {
  let timer = null;
  let stopped = false;
  const tick = async () => {
    await guarded(render);
    if (!stopped) timer = setTimeout(tick, interval);
  };
  tick();
  return () => { stopped = true; clearTimeout(timer); };
}

// ---- keys ------------------------------------------------------------

// groupName labels an account's quota pool (weekly bucket).
const groupName = g => lookup("group", g) || g;
const QUOTA_GROUPS = ["gemini", "claude-gpt"];
const modelQuotaGroup = id => id.startsWith("claude-") || id.startsWith("gpt-oss-") ? "claude-gpt" : "gemini";

// quotaText lists shares by group: "Gemini 0.05% · Claude + GPT 0.11%".
const quotaText = (byGroup, digits) => joined(...Object.entries(byGroup)
  .map(([g, share]) => [groupName(g), share])
  .sort(([a], [b]) => a.localeCompare(b))
  .map(([name, share]) => `${name} ${fmt.pct(share, digits)}`));


// limitEditor picks a key's spend limit in list-price USD: none, one
// total, or one per quota group (a blank group is unlimited).
function limitEditor(groups, k) {
  const usd = value => h("input", { type: "number", min: 0, step: "any", placeholder: t("keys.limit.placeholder"), style: "width:110px",
    value: value === undefined || value === null ? "" : String(value) });
  const workers = h("input", { type: "number", min: 1, max: 1024, step: 1, placeholder: t("keys.limit.placeholder"), style: "width:110px",
    value: k.max_workers === undefined || k.max_workers === null ? "" : String(k.max_workers) });
  const total = usd(k.limit_total);
  const perGroup = Object.fromEntries(groups.map(g => [g, usd(k.limits[g])]));
  const groupFields = () => groups.map(g => h("label", {}, t("keys.limit.label", { group: groupName(g) }), perGroup[g]));
  const initial = k.limit_total !== null ? "total" : Object.keys(k.limits).length ? "group" : "none";
  const fields = h("div", { class: "row" });
  const show = mode => {
    total.required = mode === "total";
    fields.replaceChildren(...(mode === "total" ? [h("label", {}, t("keys.limit.total"), total)]
      : mode === "group" ? groupFields() : []));
  };
  const mode = h("select", { onchange: e => show(e.target.value) },
    [["none", t("keys.limit.mode.none")], ["total", t("keys.limit.mode.total")], ["group", t("keys.limit.mode.group")]]
      .map(([m, label]) => h("option", { value: m, selected: m === initial }, label)));
  show(initial);
  const groupLimits = () => Object.fromEntries(groups
    .filter(g => perGroup[g].value.trim() !== "")
    .map(g => [g, Number(perGroup[g].value)]));
  return {
    nodes: [h("label", {}, t("keys.workers"), workers), h("label", {}, t("keys.limit.mode"), mode), fields],
    read: () => ({
      max_workers: workers.value.trim() !== "" ? Number(workers.value) : null,
      limit_total: mode.value === "total" ? Number(total.value) : null,
      limits: mode.value === "group" ? groupLimits() : {},
    }),
  };
}

function keyAccountPicker(accounts, selected) {
  const known = new Map(accounts.map(a => [a.id, a]));
  const boxes = [];
  const list = h("div", { class: "picker" });
  const add = (id, label, checked, removed, dedicated) => {
    const existing = boxes.find(b => b.value === id);
    if (existing) { existing.checked ||= checked; return; }
    const box = h("input", { type: "checkbox", value: id, checked });
    boxes.push(box);
    const title = removed ? t("keys.accounts.removed") : (dedicated ? t("accounts.dedicated.hint") : null);
    list.append(h("label", { class: "check", title },
      box, removed ? h("span", { class: "mono muted" }, label) : label));
  };
  for (const a of accounts) {
    const label = a.dedicated ? t("keys.accounts.dedicated_label", { name: a.name }) : a.name;
    add(a.id, label, selected.includes(a.id), false, a.dedicated);
  }
  for (const id of selected) {
    if (!known.has(id)) add(id, t("keys.accounts.removed_label", { id: shortHash(id) }), true, true, false);
  }
  return {
    node: boxes.length ? list : h("p", { class: "sub" }, t("keys.accounts.none")),
    read: () => boxes.filter(b => b.checked).map(b => b.value),
  };
}

// advancedKeyEditor holds rare per-key options inside a collapsible fold.
function advancedKeyEditor(accounts, k) {
  const selectedAccounts = k.accounts || [];
  const accountPicker = keyAccountPicker(accounts, selectedAccounts);
  const evictWaiting = h("input", { type: "checkbox", checked: Boolean(k.evict_waiting) });
  const autoRetry = h("input", { type: "checkbox", checked: Boolean(k.auto_retry) });
  const node = h("details", { class: "fold key-advanced", open: Boolean(selectedAccounts.length || k.evict_waiting || k.auto_retry) },
    h("summary", {}, t("keys.advanced")),
    h("div", { class: "field" }, t("keys.accounts.label"), accountPicker.node,
      h("p", { class: "sub" }, t("keys.accounts.hint"))),
    h("label", { class: "check" }, evictWaiting, t("keys.evict_waiting")),
    h("p", { class: "sub" }, t("keys.evict_waiting.hint")),
    h("label", { class: "check" }, autoRetry, t("keys.auto_retry")),
    h("p", { class: "sub" }, t("keys.auto_retry.hint")));
  return {
    node,
    read: () => ({ accounts: accountPicker.read(), evict_waiting: evictWaiting.checked, auto_retry: autoRetry.checked }),
  };
}

// keyCell shows a key's name and short hash over its note, dates, and status;
// hovering a hash or date shows the full value.
function keyCell(k) {
  const created = t("keys.created", { date: fmt.date(k.created_at) });
  const revoked = k.revoked_at && t("keys.revoked", { date: fmt.date(k.revoked_at) });
  const banned = !k.revoked_at && k.banned_at && (k.banned_until
    ? t("keys.banned_until", { time: fmt.time(k.banned_until) })
    : t("keys.banned"));
  const hits = !k.revoked_at && !k.banned_at && k.risk_hits > 0
    ? t("keys.risk_hits", { count: k.risk_hits })
    : null;
  const head = h("span", { class: "nowrap" }, k.name, " · ", hashText(k.hash));
  const note = k.note ? h("span", { class: "key-note" }, k.note) : null;
  const info = stack(head, note,
    h("span", { class: "nowrap", title: fmt.time(k.created_at) }, created));
  if (revoked) {
    info.className = "key-info";
    return h("div", {}, info,
      h("div", { class: "sub" }, h("span", { class: "bad nowrap", title: fmt.time(k.revoked_at) }, revoked)));
  }
  if (banned) {
    return h("div", {}, info,
      h("div", { class: "sub" }, h("span", { class: "bad nowrap", title: fmt.time(k.banned_at) }, banned)));
  }
  if (hits) {
    return h("div", {}, info,
      h("div", { class: "sub" }, h("span", { class: "warn nowrap" }, hits)));
  }
  return info;
}

// accessCell shows how many models a key may use over its worker limit and
// enabled advanced options; hovering counts lists the underlying items.
function accessCell(k) {
  const models = k.models.length
    ? h("div", { class: "sub nowrap", title: k.models.join("\n") }, t("keys.models.count", { count: k.models.length }))
    : h("div", { class: "sub nowrap" }, t("keys.models.all"));
  const workers = h("div", { class: "sub nowrap" },
    k.max_workers !== null ? t("keys.workers.max", { count: k.max_workers }) : t("keys.workers.unlimited"));
  const options = [];
  if (k.account_names?.length) options.push(t("keys.accounts.summary", { accounts: k.account_names.join(", ") }));
  if (k.evict_waiting) options.push(t("keys.evict_waiting"));
  if (k.auto_retry) options.push(t("keys.auto_retry"));
  const advanced = options.length
    ? h("div", { class: "sub nowrap", title: options.join("\n") }, t("keys.advanced.count", { count: options.length }))
    : null;
  return h("div", {}, models, workers, advanced);
}

function spendBar(spent, limit) {
  const level = spent >= limit ? "low" : spent >= limit * 0.8 ? "mid" : "";
  const fill = limit > 0 ? Math.min(100, (spent / limit) * 100) : 100;
  return h("div", { class: "bar " + level }, h("span", { style: `width:${fill}%` }));
}

// usageGroups are the quota groups a key has a limit, spend, or quota in.
// The spend and quota cells show a total line, then one line per group, of
// the same height, so a line's numbers read across the cells. A bar shows
// wherever a limit applies:
//
//   Total         [=====---]  $60.00 / $100.00  │   69.96%
//   Gemini                              $40.00  │   18.35%
//   Claude + GPT                        $20.00  │   51.61%
//
//   Total                               $58.19  │   59.66%
//   Gemini        [=====---]  $55.38 / $100.00  │   54.95%
//   Claude + GPT  [==------]    $2.52 / $10.00  │    4.71%
function usageGroups(k, groups) {
  const hasUse = g => (k.spent[g] || 0) > 0 || (k.quota[g]?.used || 0) > 0;
  return groups.filter(g => k.limits[g] !== undefined || hasUse(g));
}

// spendCell lines are label, limit bar, and amount. Without a total limit
// each group line has its own limit or none.
function spendCell(k, lines) {
  const hasTotal = k.limit_total !== null;
  if (!hasTotal && !lines.length) return h("div", { class: "sub nowrap" }, t("keys.usage.none"));

  const spent = g => k.spent[g] || 0;
  const amount = (value, limit, cls) => h("span", { class: "mono amount " + cls },
    limit === undefined ? fmt.usd(value) : `${fmt.usd(value)} / ${fmt.usd(limit)}`);
  const total = lines.reduce((sum, g) => sum + spent(g), 0);
  const cells = [h("span", { class: "total" }, t("keys.usage.total")),
    hasTotal ? spendBar(total, k.limit_total) : h("span"),
    amount(total, hasTotal ? k.limit_total : undefined, "total")];
  for (const g of lines) {
    const limit = k.limits[g];
    const slot = limit !== undefined ? spendBar(spent(g), limit)
      : hasTotal ? h("span")
      : h("span", { class: "muted" }, t("keys.usage.no_limit"));
    cells.push(h("span", {}, groupName(g)), slot, amount(spent(g), limit, ""));
  }
  return h("div", { class: "lines spend" }, cells);
}

// quotaCell shows a key's attributed weekly-quota share on each line of
// spendCell; the total line plainly adds the groups' shares up. Hovering
// lists each account's shares.
function quotaCell(k, lines) {
  const used = g => k.quota[g]?.used || 0;
  const total = lines.reduce((sum, g) => sum + used(g), 0);
  if (total === 0) return h("div", { class: "sub nowrap" }, t("keys.quota.none"));

  const byAccount = {};
  for (const g of lines) {
    for (const a of k.quota[g]?.accounts || []) {
      (byAccount[a.account] ||= {})[g] = a.used;
    }
  }
  const hover = Object.keys(byAccount).sort()
    .map(a => `${a}: ${quotaText(byAccount[a], 3)}`)
    .join("\n");
  const share = (value, cls) => value > 0 ? h("span", { class: cls }, fmt.pct(value, 2)) : h("span", { class: "muted" }, "—");
  return h("div", { class: "lines quota", title: hover }, share(total, "total"), lines.map(g => share(used(g), "")));
}

// totalsCell shows a key's successful calls over their tokens; hovering
// lists them by model.
function totalsCell(totals) {
  if (!totals.requests) return h("div", { class: "sub nowrap" }, t("keys.totals.none"));
  const byModel = totals.models
    .map(m => t("keys.totals.model", { model: m.model, count: m.requests, input: fmt.int(m.input), output: fmt.int(m.output) }))
    .join("\n");
  return h("div", { class: "lines", title: byModel },
    h("span", {}, t("keys.totals.calls", { count: totals.requests })),
    h("span", { class: "muted" }, t("keys.totals.tokens", { input: fmt.compact(totals.input), output: fmt.compact(totals.output) })));
}

// keyColumns are the Keys table's columns up to the actions, shared by the
// admin and user pages. spendCol lets the admin table cap or fit the spend
// column while /user/ lets it take all spare width.
function keyColumns(groups, spendCol = {}) {
  return [
    { title: t("keys.col.key"), fit: true, cell: keyCell },
    { title: t("keys.col.access"), fit: true, cell: accessCell },
    { title: t("keys.col.usage"), ...spendCol, cell: k => spendCell(k, usageGroups(k, groups)) },
    { title: t("keys.col.quota"), hint: t("keys.col.quota.hint"), num: true, fit: true, cell: k => quotaCell(k, usageGroups(k, groups)) },
    { title: t("keys.col.totals"), hint: t("keys.col.totals.hint"), fit: true, cell: k => totalsCell(k.totals) },
  ];
}

// modelPicker lists model ids as checkboxes; none checked allows every
// model. Other ids can be typed in; selected ids not on offer stay listed,
// so saving does not drop them.
function modelPicker(offered, selected) {
  const known = new Set(offered);
  const boxes = [];
  const list = h("div", { class: "picker" });
  const add = (id, checked) => {
    const existing = boxes.find(b => b.value === id);
    if (existing) { existing.checked ||= checked; return; }
    const box = h("input", { type: "checkbox", value: id, checked });
    boxes.push(box);
    list.append(h("label", { class: "check", title: known.has(id) ? null : t("keys.models.not_offered") }, box, h("span", { class: "mono" }, id)));
  };
  offered.forEach(id => add(id, selected.includes(id)));
  selected.forEach(id => add(id, true));

  const typed = h("input", { class: "mono", placeholder: t("keys.models.other"), style: "width:260px" });
  const addTyped = () => {
    const id = typed.value.trim();
    if (!id) return;
    add(id, true);
    typed.value = "";
  };
  // Enter adds the typed id instead of submitting the form.
  typed.addEventListener("keydown", e => { if (e.key === "Enter") { e.preventDefault(); addTyped(); } });
  return {
    node: h("div", {}, list,
      h("div", { class: "row", style: "margin-top:6px" }, typed, h("button", { type: "button", onclick: addTyped }, t("keys.models.add")))),
    // An id typed but not yet added still counts.
    read: () => { addTyped(); return boxes.filter(b => b.checked).map(b => b.value); },
  };
}

views.keys = container => {
  const created = h("div");
  const editor = h("div");
  const list = h("div");
  let groups = [];
  let accounts = [];
  let offered = [];
  let newLimits = null;
  let newModels = null;
  let newAdvanced = null;

  const name = h("input", { required: true, maxlength: 64, placeholder: t("keys.name.placeholder") });
  const note = h("input", { placeholder: t("common.optional") });
  const modelsBox = h("div");
  const limitsRow = h("div", { class: "row" });
  const advancedBox = h("div");
  const form = h("form", { onsubmit: event => {
    event.preventDefault();
    guarded(async () => {
      const data = await api("POST", "keys", { name: name.value, note: note.value, models: newModels.read(), ...newLimits.read(), ...newAdvanced.read() });
      created.replaceChildren(h("div", { class: "card" },
        h("h2", {}, t("keys.created.title", { name: name.value })),
        h("p", { class: "muted" }, t("keys.created.note")),
        h("div", { class: "secret" }, data.key)));
      name.value = note.value = "";
      newLimits = newModels = newAdvanced = null;
      await load();
    }, event.submitter);
  } },
    h("div", { class: "row" },
      h("label", {}, t("common.name"), name),
      h("label", { class: "grow" }, t("common.note"), note)),
    h("div", { class: "field" }, t("keys.models.label"), modelsBox),
    limitsRow,
    h("p", { class: "muted" }, t("keys.limit.hint")),
    advancedBox,
    h("button", { type: "submit" }, t("keys.create")));

  async function load() {
    const [data, catalog] = await Promise.all([api("GET", "keys"), api("GET", "models")]);
    groups = data.groups;
    accounts = data.accounts || [];
    offered = catalog.map(m => m.id);
    if (!newLimits) {
      newLimits = limitEditor(groups, { max_workers: null, limit_total: null, limits: {} });
      limitsRow.replaceChildren(...newLimits.nodes);
    }
    if (!newModels) {
      newModels = modelPicker(offered, []);
      modelsBox.replaceChildren(newModels.node);
    }
    if (!newAdvanced) {
      newAdvanced = advancedKeyEditor(accounts, { accounts: [], evict_waiting: false, auto_retry: false });
      advancedBox.replaceChildren(newAdvanced.node);
    }
    const hasSpendBar = data.keys.some(k => k.limit_total !== null || groups.some(g => k.limits[g] !== undefined));
    list.replaceChildren(table([
      ...keyColumns(groups, hasSpendBar ? { cls: "spend-col" } : { fit: true }),
      { title: "", actions: true, cell: k => k.revoked_at
          ? h("div", { class: "actions" },
            h("button", { onclick: e => restore(k, e.target) }, t("keys.restore")),
            h("button", { class: "danger", onclick: e => remove(k, e.target) }, t("keys.delete")))
          : h("div", { class: "actions" },
            k.banned_at ? h("button", { onclick: e => enableKey(k, e.target) }, t("keys.enable")) : null,
            h("button", { onclick: () => editKey(k) }, t("keys.edit")),
            h("button", { class: "danger", onclick: e => revoke(k, e.target) }, t("keys.revoke"))) },
    ], data.keys, k => k.revoked_at ? "revoked" : ""));
    return data.keys;
  }

  function editKey(k) {
    let current = k;
    const nameInput = h("input", { required: true, maxlength: 64, value: k.name, placeholder: t("keys.name.placeholder") });
    const noteInput = h("input", { value: k.note, placeholder: t("common.optional") });
    const models = modelPicker(offered, k.models);
    const limits = limitEditor(groups, k);
    const advanced = advancedKeyEditor(accounts, k);
    const save = event => {
      event.preventDefault();
      guarded(async () => {
        await api("PATCH", `keys/${k.hash}`, { name: nameInput.value, note: noteInput.value, models: models.read(), ...limits.read(), ...advanced.read() });
        editor.replaceChildren();
        toast(t("common.saved"));
        await load();
      }, event.submitter);
    };

    const includeStats = h("input", { type: "checkbox" });
    const hasResettable = group => {
      const hasSpend = group
        ? (current.spent[group] || 0) > 0
        : Object.values(current.spent).some(v => v > 0);
      if (hasSpend || !includeStats.checked) return hasSpend;
      const hasQuota = group
        ? (current.quota[group]?.used || 0) > 0
        : Object.values(current.quota).some(q => (q?.used || 0) > 0);
      const hasTotals = group
        ? current.totals.models.some(m => modelQuotaGroup(m.model) === group)
        : current.totals.requests > 0;
      return hasQuota || hasTotals;
    };
    const confirmReset = (group, withStats) => {
      if (!group) {
        return withStats
          ? t("keys.reset.confirm_all_stats", { name: current.name })
          : t("keys.reset.confirm_all", { name: current.name });
      }
      const label = groupName(group);
      return withStats
        ? t("keys.reset.confirm_group_stats", { name: current.name, group: label })
        : t("keys.reset.confirm_group", { name: current.name, group: label });
    };
    const resetButtons = [];
    const syncResetButtons = () => {
      for (const { group, button } of resetButtons) {
        button.disabled = !hasResettable(group);
      }
    };
    const resetUsage = (group, button) => {
      const withStats = includeStats.checked;
      if (!confirm(confirmReset(group, withStats))) return;
      for (const { button: b } of resetButtons) b.disabled = true;
      guarded(async () => {
        await api("POST", `keys/${k.hash}/reset-usage`, { group, include_stats: withStats });
        toast(t("keys.reset.done"));
        const keys = await load();
        const refreshed = keys.find(x => x.hash === k.hash);
        if (refreshed) current = refreshed;
      }, button).finally(syncResetButtons);
    };
    const makeResetButton = (group, label) => {
      const button = h("button", { type: "button", class: "danger", onclick: () => resetUsage(group, button) }, label);
      resetButtons.push({ group, button });
      return button;
    };
    includeStats.addEventListener("change", syncResetButtons);
    const resetAllBtn = makeResetButton("", t("keys.reset.all"));
    const groupResetBtns = groups.map(g => makeResetButton(g, t("keys.reset.group", { group: groupName(g) })));
    syncResetButtons();

    editor.replaceChildren(h("div", { class: "card" },
      h("h2", {}, t("keys.edit.title", { name: k.name })),
      h("form", { onsubmit: save },
        h("div", { class: "row" },
          h("label", {}, t("common.name"), nameInput),
          h("label", { class: "grow" }, t("common.note"), noteInput)),
        h("div", { class: "field" }, t("keys.models.label"), models.node),
        h("div", { class: "row" }, limits.nodes),
        h("p", { class: "muted" }, t("keys.limit.hint")),
        advanced.node,
        h("div", { class: "row", style: "margin-top:8px" },
          h("button", { type: "submit", class: "primary" }, t("common.save")),
          h("button", { type: "button", onclick: () => editor.replaceChildren() }, t("common.cancel")))),
      h("div", { class: "key-reset" },
        h("h3", {}, t("keys.reset.title")),
        h("label", { class: "check" }, includeStats, t("keys.reset.stats")),
        h("div", { class: "row" }, resetAllBtn, ...groupResetBtns))));
  }

  function revoke(k, button) {
    if (!confirm(t("keys.revoke.confirm", { name: k.name }))) return;
    guarded(async () => { await api("POST", `keys/${k.hash}/revoke`); await load(); }, button);
  }

  function restore(k, button) {
    guarded(async () => { await api("POST", `keys/${k.hash}/restore`); await load(); }, button);
  }

  function enableKey(k, button) {
    guarded(async () => { await api("POST", `keys/${k.hash}/enable`); await load(); }, button);
  }

  function remove(k, button) {
    if (!confirm(t("keys.delete.confirm", { name: k.name }))) return;
    guarded(async () => { await api("DELETE", `keys/${k.hash}`); await load(); }, button);
  }

  container.append(h("h1", {}, t("keys.title")), h("div", { class: "card" }, form), created, editor, h("div", { class: "card" }, list));
  guarded(load);
};

// ---- settings --------------------------------------------------------

// resetButton puts a field back to its default value; it is disabled while
// the field holds the default. The change applies on save.
function resetButton(input, value) {
  const isBox = input.type === "checkbox";
  const current = () => isBox ? input.checked : input.value;
  const button = h("button", { type: "button", class: "reset", title: t("settings.reset.title", { value: value === "" ? t("settings.reset.empty") : value }) }, "↺");
  const sync = () => { button.disabled = String(current()) === String(value); };
  button.addEventListener("click", () => {
    if (isBox) input.checked = value; else input.value = value;
    sync();
    input.dispatchEvent(new Event(isBox ? "change" : "input", { bubbles: true }));
  });
  input.addEventListener("input", sync);
  input.addEventListener("change", sync);
  sync();
  return button;
}

const withReset = (input, value) => h("span", { class: "with-reset" }, input, resetButton(input, value));

const RESET_WEEK_HOURS = 168;
const RESET_DAY_HOURS = 24;
const RESET_CURVE_SAMPLES = 96;
const RESET_SVG_WIDTH = 640;
const RESET_SVG_HEIGHT = 172;
const RESET_PAD_LEFT = 42;
const RESET_PAD_RIGHT = 20;
const RESET_PAD_TOP = 20;
const RESET_PAD_BOTTOM = 26;
const RESET_LABEL_EDGE_GUARD = 44;
const RESET_TIP_GAP = 12;

function formatResetHours(hours) {
  if (hours <= 0) return "0h";
  if (hours % RESET_DAY_HOURS === 0) return `${hours / RESET_DAY_HOURS}d (${hours}h)`;
  if (hours > RESET_DAY_HOURS) {
    const days = Math.floor(hours / RESET_DAY_HOURS);
    const rem = hours % RESET_DAY_HOURS;
    return `${days}d ${rem}h (${hours}h)`;
  }
  return `${hours}h`;
}

// resetRoutingPreview renders the live SVG weight curve (7d -> 0h) and formula
// caption for the reset-proximity routing controls.
function resetRoutingPreview() {
  const ns = "http://www.w3.org/2000/svg";
  const svgEl = (tag, attrs = {}, text) => {
    const node = document.createElementNS(ns, tag);
    for (const [k, v] of Object.entries(attrs)) node.setAttribute(k, v);
    if (text !== undefined) node.textContent = text;
    return node;
  };

  const plotW = RESET_SVG_WIDTH - RESET_PAD_LEFT - RESET_PAD_RIGHT;
  const plotH = RESET_SVG_HEIGHT - RESET_PAD_TOP - RESET_PAD_BOTTOM;
  const bottomY = RESET_PAD_TOP + plotH;
  const xOf = hours => RESET_PAD_LEFT + ((RESET_WEEK_HOURS - hours) / RESET_WEEK_HOURS) * plotW;

  const svg = svgEl("svg", { class: "reset-chart", viewBox: `0 0 ${RESET_SVG_WIDTH} ${RESET_SVG_HEIGHT}` });
  const tip = h("div", { class: "chart-tip", hidden: true });
  const box = h("div", { class: "reset-chart-box" }, svg, tip);
  const caption = h("p", { class: "muted reset-caption" });

  let hoverLine = null;
  let hoverDot = null;
  let current = { weightAt: () => 1, yOf: () => bottomY };

  const hideTip = () => {
    tip.hidden = true;
    if (hoverLine) hoverLine.setAttribute("hidden", "");
    if (hoverDot) hoverDot.setAttribute("hidden", "");
  };

  svg.addEventListener("pointerleave", hideTip);
  svg.addEventListener("pointermove", e => {
    const svgRect = svg.getBoundingClientRect();
    if (svgRect.width <= 0 || !hoverLine || !hoverDot) return;
    const svgX = ((e.clientX - svgRect.left) / svgRect.width) * RESET_SVG_WIDTH;
    const clampedX = Math.min(RESET_PAD_LEFT + plotW, Math.max(RESET_PAD_LEFT, svgX));
    const hours = Math.round(RESET_WEEK_HOURS * (1 - (clampedX - RESET_PAD_LEFT) / plotW));
    const hx = xOf(hours);
    const w = current.weightAt(hours);
    const hy = current.yOf(w);
    const shareA = Math.round((w / (w + 1)) * 100);

    hoverLine.setAttribute("x1", hx.toFixed(1));
    hoverLine.setAttribute("x2", hx.toFixed(1));
    hoverLine.removeAttribute("hidden");
    hoverDot.setAttribute("cx", hx.toFixed(1));
    hoverDot.setAttribute("cy", hy.toFixed(1));
    hoverDot.removeAttribute("hidden");

    tip.replaceChildren(
      h("div", { class: "chart-tip-time" }, t("settings.reset_routing.tip.time", { time: formatResetHours(hours) })),
      h("div", { class: "chart-tip-row" },
        h("span", {}, t("settings.reset_routing.tip.weight")),
        h("span", { class: "chart-tip-val" }, `${w.toFixed(2)}x`)),
      h("div", { class: "chart-tip-row" },
        h("span", {}, t("settings.reset_routing.tip.share")),
        h("span", { class: "chart-tip-val" }, `${shareA}% / ${100 - shareA}%`)),
    );
    tip.hidden = false;

    const boxRect = box.getBoundingClientRect();
    const px = (hx / RESET_SVG_WIDTH) * svgRect.width + (svgRect.left - boxRect.left);
    const tipW = tip.offsetWidth || 180;
    const maxRight = boxRect.width - 6;
    const preferRight = px + RESET_TIP_GAP;
    const left = preferRight + tipW <= maxRight ? preferRight : Math.max(6, px - RESET_TIP_GAP - tipW);
    tip.style.left = `${Math.round(left)}px`;
  });

  function update({ enabled, start, max, stop }) {
    box.classList.toggle("off", !enabled);
    hideTip();

    const smoothing = start / (max - 1);
    const weightAt = hours => hours >= start ? 1 : (start + smoothing) / (hours + smoothing);
    const yOf = weight => bottomY - ((weight - 1) / (max - 1)) * plotH;
    current = { weightAt, yOf };

    const nodes = [];
    const mid = (1 + max) / 2;
    const midLabel = Number.isInteger(mid) ? `${mid}x` : `${mid.toFixed(1)}x`;
    for (const [val, label, cls] of [
      [max, `${max}x`, "grid"],
      [mid, midLabel, "grid"],
      [1, "1x", "axis"],
    ]) {
      const y = yOf(val).toFixed(1);
      nodes.push(svgEl("line", { x1: RESET_PAD_LEFT, y1: y, x2: RESET_PAD_LEFT + plotW, y2: y, class: cls }));
      nodes.push(svgEl("text", { x: RESET_PAD_LEFT - 6, y: (Number(y) + 3.5).toFixed(1), "text-anchor": "end" }, label));
    }

    for (let day = 7; day >= 0; day--) {
      const tx = xOf(day * RESET_DAY_HOURS).toFixed(1);
      nodes.push(svgEl("line", { x1: tx, y1: bottomY, x2: tx, y2: bottomY + 4, class: "axis" }));
      nodes.push(svgEl("text", { x: tx, y: bottomY + 16, "text-anchor": "middle" }, day === 0 ? "0h" : `${day}d`));
    }

    if (start < RESET_WEEK_HOURS) {
      const sx = xOf(start);
      let labelX = sx;
      let anchor = "middle";
      if (sx < RESET_PAD_LEFT + RESET_LABEL_EDGE_GUARD) {
        labelX = sx + 4;
        anchor = "start";
      } else if (sx > RESET_PAD_LEFT + plotW - RESET_LABEL_EDGE_GUARD) {
        labelX = sx - 4;
        anchor = "end";
      }
      nodes.push(svgEl("line", { x1: sx.toFixed(1), y1: RESET_PAD_TOP, x2: sx.toFixed(1), y2: bottomY, class: "start-line" }));
      nodes.push(svgEl("text", { x: labelX.toFixed(1), y: RESET_PAD_TOP - 6, "text-anchor": anchor, class: "start-label" }, formatResetHours(start)));
    }

    const pts = [];
    if (start < RESET_WEEK_HOURS) pts.push([xOf(RESET_WEEK_HOURS), bottomY]);
    for (let i = 0; i <= RESET_CURVE_SAMPLES; i++) {
      const hours = start * (1 - i / RESET_CURVE_SAMPLES);
      pts.push([xOf(hours), yOf(weightAt(hours))]);
    }
    const linePath = pts.map(([x, y], idx) => `${idx === 0 ? "M" : "L"}${x.toFixed(1)},${y.toFixed(1)}`).join(" ");
    const areaPath = `${linePath} L${xOf(0).toFixed(1)},${bottomY} L${pts[0][0].toFixed(1)},${bottomY} Z`;
    nodes.push(svgEl("path", { d: areaPath, class: "curve-area" }));
    nodes.push(svgEl("path", { d: linePath, class: "curve-line" }));

    if (start < RESET_WEEK_HOURS) {
      nodes.push(svgEl("circle", { cx: xOf(start).toFixed(1), cy: bottomY, r: 3, class: "curve-knee" }));
    }
    nodes.push(svgEl("circle", { cx: xOf(0).toFixed(1), cy: RESET_PAD_TOP, r: 3.2, class: "curve-peak" }));

    hoverLine = svgEl("line", { x1: RESET_PAD_LEFT, y1: RESET_PAD_TOP, x2: RESET_PAD_LEFT, y2: bottomY, class: "hover-line", hidden: "" });
    hoverDot = svgEl("circle", { cx: RESET_PAD_LEFT, cy: bottomY, r: 4, class: "hover-dot", hidden: "" });
    nodes.push(hoverLine, hoverDot);
    svg.replaceChildren(...nodes);

    const c = Number.isInteger(smoothing) ? String(smoothing) : smoothing.toFixed(1);
    const vars = { start, startLabel: formatResetHours(start), max, c, stop };
    caption.textContent = stop > 0
      ? t("settings.reset_routing.caption.stop", vars)
      : t("settings.reset_routing.caption.nostop", vars);
  }

  return { box, caption, update };
}

// rowEditor edits a list of objects as table rows, one input per field,
// with buttons to add a row and to put back the default rows.
function rowEditor(fields, rows, defaults, blank, addLabel) {
  const body = h("tbody");
  const read = () => [...body.children].map(tr => tr.read());
  const reset = h("button", { type: "button", class: "reset" }, t("settings.defaults"));
  const defaultJSON = JSON.stringify(defaults.map(r => Object.fromEntries(fields.map(f => [f.key, r[f.key]]))));
  const sync = () => { reset.disabled = JSON.stringify(read()) === defaultJSON; };
  const add = row => {
    const inputs = fields.map(f => f.input(row[f.key]));
    const tr = h("tr", {}, inputs.map(i => h("td", {}, i)),
      h("td", {}, h("button", { type: "button", class: "danger", onclick: () => { tr.remove(); sync(); } }, t("common.remove"))));
    tr.read = () => Object.fromEntries(fields.map((f, i) => [f.key, f.read(inputs[i])]));
    tr.addEventListener("input", sync);
    body.append(tr);
  };
  reset.addEventListener("click", () => { body.replaceChildren(); defaults.forEach(add); sync(); });
  rows.forEach(add);
  sync();
  return {
    node: h("div", {},
      h("div", { class: "table-wrap" }, h("table", {}, h("thead", {}, h("tr", {}, fields.map(f => h("th", {}, f.title)), h("th"))), body)),
      h("div", { class: "row", style: "margin-top:8px" },
        h("button", { type: "button", onclick: () => { add(blank); sync(); } }, addLabel), reset)),
    read,
  };
}

function flaggedTable(prompts, reload, { detailMode = false, onDeleted = reload } = {}) {
  const cancel = (p, button) => guarded(async () => {
    await api("POST", `flagged-prompts/${encodeURIComponent(p.fingerprint)}/cancel`);
    toast(t("flagged.cancelled"));
    await reload();
  }, button);
  const remove = (p, button) => {
    if (!confirm(t("flagged.delete.confirm", { hash: shortHash(p.fingerprint) }))) return;
    guarded(async () => {
      await api("DELETE", `flagged-prompts/${encodeURIComponent(p.fingerprint)}`);
      toast(t("flagged.deleted"));
      await onDeleted();
    }, button);
  };
  // The list is drawn again afterwards, so a failed change shows the
  // real state.
  const setPinned = (p, pinned, box) => guarded(async () => {
    try { await api("POST", `flagged-prompts/${encodeURIComponent(p.fingerprint)}/${pinned ? "pin" : "unpin"}`); }
    finally { await reload(); }
  }, box);
  const flaggedUntil = p => {
    if (p.pinned) return h("span", {}, t("flagged.kept"));
    return p.active ? fmt.time(p.until) : h("span", { class: "muted" }, t("flagged.ended"));
  };
  const promptCell = p => detailMode
    ? h("span", { class: "mono", title: p.fingerprint }, shortHash(p.fingerprint))
    : h("div", {}, h("span", { class: "mono", title: p.fingerprint }, shortHash(p.fingerprint)), " ",
        h("a", { href: "#flagged/" + encodeURIComponent(p.fingerprint) }, t("flagged.view")));
  const where = p => joined(p.session && p.account ? `${p.account}/${p.session}` : p.account, p.model);
  return table([
    { title: t("flagged.prompt"), cell: promptCell },
    { title: t("flagged.last"), cell: p => fmt.time(p.last_at) },
    { title: t("flagged.until"), cell: p => flaggedUntil(p) },
    { title: t("flagged.keep"), cell: p => h("input", { type: "checkbox", checked: p.pinned, title: t("flagged.keep.hint"),
      onchange: e => setPinned(p, e.target.checked, e.target) }) },
    { title: t("flagged.hits"), num: true, cell: p => String(p.hits) },
    { title: t("flagged.by"), cell: p => stack(keyName(p.key_name, p.key_hash), where(p)) },
    { title: "", actions: true, cell: p => p.active
      ? h("button", { type: "button", class: "danger", onclick: e => cancel(p, e.target) }, t("flagged.cancel"))
      : h("button", { type: "button", class: "danger", onclick: e => remove(p, e.target) }, t("flagged.delete")) },
  ], prompts);
}

views.settings = (container, openTopic) => {
  // general holds the settings form, a card per topic; the list of flagged
  // prompts sits in the form, in the card of the risk-control setting.
  const general = h("div");
  const flaggedList = h("div");
  const password = h("div", { class: "card" });
  const sessions = h("div", { class: "card" });
  const audit = h("div", { class: "card" });

  // topic is a settings card that folds away under its title.
  const topic = (title, ...body) => h("details", { class: "card fold topic" }, h("summary", {}, title), body);

  container.append(h("h1", {}, t("settings.title")), general, password, sessions, audit);

  async function loadFlagged() {
    const { prompts } = await api("GET", "flagged-prompts");
    flaggedList.replaceChildren(flaggedTable(prompts, loadFlagged));
  }

  async function loadGeneral() {
    const [s, catalog] = await Promise.all([api("GET", "settings"), api("GET", "models")]);
    const d = s.defaults;
    const turns = h("input", { type: "number", min: 1, max: 64, value: s.turns_per_account });
    const maxWorkers = h("input", { type: "number", min: 0, max: 1024, value: s.max_workers });
    const ttl = h("input", { value: s.snapshot_ttl, pattern: "[0-9hms.]+" });
    const idleClose = h("input", { value: s.session_idle_close, pattern: "[0-9hms.]+" });
    const parkTTL = h("input", { value: s.park_ttl, pattern: "[0-9hms.]+" });
    const level = h("select", {}, ["debug", "info", "warn", "error"].map(l => h("option", { value: l, selected: l === s.log_level }, l)));
    const retention = h("input", { type: "number", min: 1, max: 3650, value: s.retention_days });
    const fallback = h("input", { value: s.fallback_proxy, placeholder: "http://127.0.0.1:7890" });
    const direct = h("input", { type: "checkbox", checked: s.allow_direct });
    const ruleLines = text => text.split(/\r?\n/).map(l => l.trim()).filter(Boolean);
    const egressRules = h("textarea", { rows: 5, spellcheck: "false", style: "width:100%" });
    egressRules.value = s.egress_rules.join("\n");
    const egressRulesReset = h("button", { type: "button", class: "reset" }, t("settings.defaults"));
    const syncEgressRules = () => { egressRulesReset.disabled = JSON.stringify(ruleLines(egressRules.value)) === JSON.stringify(d.egress_rules); };
    egressRulesReset.addEventListener("click", () => { egressRules.value = d.egress_rules.join("\n"); syncEgressRules(); });
    egressRules.addEventListener("input", syncEgressRules);
    syncEgressRules();
    const capture = h("input", { type: "checkbox", checked: s.capture_upstream });
    const captureLimit = h("input", { type: "number", min: 1, max: 256, value: s.capture_response_mib });
    const resetRouting = h("input", { type: "checkbox", checked: s.reset_routing });
    const resetStartHours = h("input", { type: "number", min: 1, max: 168, step: 1, value: s.reset_routing_start_hours, style: "width:90px" });
    const resetMaxWeight = h("input", { type: "number", min: 2, max: 20, step: 1, value: s.reset_routing_max_weight, style: "width:90px" });
    const resetStopPercent = h("input", { type: "number", min: 0, max: 50, step: 1, value: s.reset_routing_stop_percent, style: "width:90px" });
    const resetPreview = resetRoutingPreview();
    const clampSettingInt = (raw, min, max, fallback) => {
      const trimmed = raw.trim();
      if (trimmed === "") return fallback;
      const n = Math.trunc(Number(trimmed));
      if (!Number.isFinite(n)) return fallback;
      return Math.min(max, Math.max(min, n));
    };
    const updateResetPreview = () => {
      resetPreview.update({
        enabled: resetRouting.checked,
        start: clampSettingInt(resetStartHours.value, 1, 168, d.reset_routing_start_hours),
        max: clampSettingInt(resetMaxWeight.value, 2, 20, d.reset_routing_max_weight),
        stop: clampSettingInt(resetStopPercent.value, 0, 50, d.reset_routing_stop_percent),
      });
    };
    resetRouting.addEventListener("change", updateResetPreview);
    resetStartHours.addEventListener("input", updateResetPreview);
    resetMaxWeight.addEventListener("input", updateResetPreview);
    resetStopPercent.addEventListener("input", updateResetPreview);
    updateResetPreview();
    const warmupFullPools = h("input", { type: "checkbox", checked: s.warmup_full_pools });
    const warmupGroupMatches = (group, id) => {
      if (id.startsWith("claude-") || id.startsWith("gpt-oss-")) return group === "claude-gpt";
      if (id.startsWith("gemini-")) return group === "gemini";
      return true;
    };
    const knownModels = new Map(catalog.map(m => [m.id, m.name]));
    for (const p of s.prices) {
      if (p.model && !knownModels.has(p.model)) knownModels.set(p.model, p.model);
    }
    const warmupGroups = QUOTA_GROUPS;
    const warmupModels = Object.fromEntries(warmupGroups.map(g => [
      g,
      h("input", {
        value: (s.warmup_models && s.warmup_models[g]) || "",
        list: `warmup-models-${g}`,
        placeholder: t("settings.warmup.auto"),
        style: "width:240px",
      }),
    ]));
    const readWarmupModels = () => Object.fromEntries(
      warmupGroups.map(g => [g, warmupModels[g].value.trim()]).filter(([, v]) => v !== ""));
    const warmupDatalists = warmupGroups.map(g => h("datalist", { id: `warmup-models-${g}` },
      [...knownModels.entries()]
        .filter(([id]) => warmupGroupMatches(g, id))
        .map(([id, name]) => h("option", { value: id }, name))));
    const riskControl = h("input", { type: "checkbox", checked: s.risk_control });
    const flaggedRetention = h("input", { type: "number", min: 1, max: 3650, value: s.flagged_prompt_retention_days });
    const riskBanThreshold = h("input", { type: "number", min: 0, max: 1000, value: s.risk_ban_threshold });
    const riskBanDuration = h("input", { value: s.risk_ban_duration, pattern: "[0-9hms.]+", placeholder: t("settings.risk.ban_duration.placeholder") });
    const refuseHarness = h("input", { type: "checkbox", checked: s.refuse_harness_prompts });
    const refuseLowToolCount = h("input", { type: "checkbox", checked: s.refuse_low_tool_count });
    const minTools = h("input", { type: "number", min: 1, max: 64, value: s.min_tools });
    // The harness signatures are edited as JSON; ↺ puts back the built-in list.
    const signaturesJSON = list => JSON.stringify(list, null, 2);
    const signatures = h("textarea", { rows: 18, spellcheck: "false", style: "width:100%" });
    signatures.value = signaturesJSON(s.harness_signatures);
    const signaturesReset = h("button", { type: "button", class: "reset" }, t("settings.defaults"));
    const syncSignatures = () => { signaturesReset.disabled = signatures.value === signaturesJSON(d.harness_signatures); };
    signaturesReset.addEventListener("click", () => { signatures.value = signaturesJSON(d.harness_signatures); syncSignatures(); });
    signatures.addEventListener("input", syncSignatures);
    syncSignatures();
    const readSignatures = () => {
      try { return JSON.parse(signatures.value); }
      catch (err) { throw new Error(t("settings.signatures.invalid", { error: err.message })); }
    };

    const modelInput = value => h("input", { value, list: "settings-models", required: true, style: "width:260px" });
    const number = (min, step) => value => h("input", { type: "number", min, step, value, style: "width:110px" });
    const prices = rowEditor([
      { key: "model", title: t("common.model"), input: modelInput, read: i => i.value.trim() },
      { key: "input", title: t("settings.prices.input"), input: number(0, "any"), read: i => Number(i.value) },
      { key: "output", title: t("settings.prices.output"), input: number(0, "any"), read: i => Number(i.value) },
      { key: "cached", title: t("settings.prices.cached"), input: number(0, "any"), read: i => Number(i.value) },
      { key: "cache_write", title: t("settings.prices.cache_write"), input: number(0, "any"), read: i => Number(i.value) },
    ], s.prices, d.prices, { model: "", input: 0, cached: 0, cache_write: 0, output: 0 }, t("settings.prices.add"));

    const form = h("form", { onsubmit: event => {
      event.preventDefault();
      guarded(async () => {
        await api("PUT", "settings", {
          turns_per_account: Number(turns.value), max_workers: Number(maxWorkers.value), snapshot_ttl: ttl.value, session_idle_close: idleClose.value, park_ttl: parkTTL.value, log_level: level.value,
          retention_days: Number(retention.value), prices: prices.read(),
          refuse_harness_prompts: refuseHarness.checked, harness_signatures: readSignatures(),
          refuse_low_tool_count: refuseLowToolCount.checked, min_tools: Number(minTools.value),
          fallback_proxy: fallback.value.trim(), allow_direct: direct.checked, egress_rules: ruleLines(egressRules.value),
          capture_upstream: capture.checked, capture_response_mib: Number(captureLimit.value),
          risk_control: riskControl.checked, flagged_prompt_retention_days: Number(flaggedRetention.value),
          risk_ban_threshold: Number(riskBanThreshold.value), risk_ban_duration: riskBanDuration.value.trim(),
          reset_routing: resetRouting.checked,
          reset_routing_start_hours: Math.trunc(Number(resetStartHours.value)),
          reset_routing_max_weight: Math.trunc(Number(resetMaxWeight.value)),
          reset_routing_stop_percent: Math.trunc(Number(resetStopPercent.value)),
          warmup_full_pools: warmupFullPools.checked, warmup_models: readWarmupModels(),
        });
        toast(t("common.saved"));
        await loadGeneral();
      }, event.submitter);
    } },
      h("datalist", { id: "settings-models" }, catalog.map(m => h("option", { value: m.id }, m.name))),
      warmupDatalists,
      h("div", { class: "card" }, h("h2", {}, t("settings.sessions")),
        h("div", { class: "row" },
          h("label", {}, t("settings.turns"), withReset(turns, d.turns_per_account)),
          h("label", {}, t("settings.max_workers"), withReset(maxWorkers, d.max_workers)),
          h("label", {}, t("settings.ttl"), withReset(ttl, d.snapshot_ttl)),
          h("label", { title: t("settings.idle_close.hint") }, t("settings.idle_close"), withReset(idleClose, d.session_idle_close)),
          h("label", { title: t("settings.park_ttl.hint") }, t("settings.park_ttl"), withReset(parkTTL, d.park_ttl)))),
      h("div", { class: "card" }, h("h2", {}, t("settings.outbound")),
        h("div", { class: "row" },
          h("label", { class: "grow" }, t("settings.fallback"), withReset(fallback, d.fallback_proxy)),
          h("span", { class: "with-reset" }, h("label", { class: "check" }, direct, t("settings.direct")), resetButton(direct, d.allow_direct))),
        h("p", { class: "muted" }, t("settings.outbound.note")),
        h("h3", {}, t("settings.egress_rules")),
        h("p", { class: "muted" }, t("settings.egress_rules.note")),
        egressRules,
        h("div", { class: "row", style: "margin-top:8px" }, egressRulesReset)),
      topic(t("settings.quota_pools"),
        h("h3", { style: "margin-top:0" }, t("settings.reset_routing")),
        h("div", { class: "row" },
          h("span", { class: "with-reset" }, h("label", { class: "check" }, resetRouting, t("settings.reset_routing.enable")), resetButton(resetRouting, d.reset_routing)),
          h("label", {}, t("settings.reset_routing.start_hours"), withReset(resetStartHours, d.reset_routing_start_hours)),
          h("label", {}, t("settings.reset_routing.max_weight"), withReset(resetMaxWeight, d.reset_routing_max_weight)),
          h("label", {}, t("settings.reset_routing.stop_percent"), withReset(resetStopPercent, d.reset_routing_stop_percent))),
        h("p", { class: "muted" }, t("settings.reset_routing.note")),
        resetPreview.box,
        resetPreview.caption,
        h("h3", {}, t("settings.warmup")),
        h("div", { class: "field" }, h("span", { class: "with-reset" },
          h("label", { class: "check" }, warmupFullPools, t("settings.warmup.enable")), resetButton(warmupFullPools, d.warmup_full_pools))),
        h("p", { class: "muted" }, t("settings.warmup.note")),
        h("h3", {}, t("settings.warmup.models")),
        h("div", { class: "row" }, warmupGroups.map(g =>
          h("label", {}, groupName(g), withReset(warmupModels[g], (d.warmup_models && d.warmup_models[g]) || ""))))),
      topic(t("settings.records"),
        h("div", { class: "row" },
          h("label", {}, t("settings.log_level"), withReset(level, d.log_level)),
          h("label", {}, t("settings.retention"), withReset(retention, d.retention_days))),
        h("h3", {}, t("settings.capture")),
        h("div", { class: "row" },
          h("span", { class: "with-reset" }, h("label", { class: "check" }, capture, t("settings.capture.enable")), resetButton(capture, d.capture_upstream)),
          h("label", {}, t("settings.capture.limit"), withReset(captureLimit, d.capture_response_mib))),
        h("p", { class: "muted" }, t("settings.capture.note"))),
      topic(t("settings.harness"),
        h("div", { class: "field" }, h("span", { class: "with-reset" },
          h("label", { class: "check" }, refuseHarness, t("settings.refuse_harness")), resetButton(refuseHarness, d.refuse_harness_prompts))),
        h("p", { class: "muted" }, t("settings.refuse_harness.note")),
        h("h3", {}, t("settings.signatures")),
        h("p", { class: "muted" }, t("settings.signatures.note")),
        signatures,
        h("div", { class: "row", style: "margin-top:8px" }, signaturesReset),
        h("h3", {}, t("settings.min_tools")),
        h("div", { class: "row" },
          h("span", { class: "with-reset" }, h("label", { class: "check" }, refuseLowToolCount, t("settings.min_tools.enable")), resetButton(refuseLowToolCount, d.refuse_low_tool_count)),
          h("label", {}, t("settings.min_tools.count"), withReset(minTools, d.min_tools))),
        h("p", { class: "muted" }, t("settings.min_tools.note"))),
      h("details", { class: "card fold topic", open: openTopic === "flagged" },
        h("summary", {}, t("flagged.title")),
        h("div", { class: "row" },
          h("span", { class: "with-reset" }, h("label", { class: "check" }, riskControl, t("settings.risk.enable")), resetButton(riskControl, d.risk_control)),
          h("label", {}, t("settings.risk.retention"), withReset(flaggedRetention, d.flagged_prompt_retention_days)),
          h("label", {}, t("settings.risk.ban_threshold"), withReset(riskBanThreshold, d.risk_ban_threshold)),
          h("label", {}, t("settings.risk.ban_duration"), withReset(riskBanDuration, d.risk_ban_duration))),
        h("p", { class: "muted" }, t("flagged.note")),
        flaggedList),
      topic(t("settings.prices"),
        h("p", { class: "muted" }, t("settings.prices.note")),
        prices.node),
      h("div", { class: "row", style: "margin-bottom:16px" },
        h("span", { class: "grow" }),
        h("button", { type: "submit" }, t("settings.save"))));
    general.replaceChildren(form);
  }

  function renderPassword() {
    const current = h("input", { type: "password", autocomplete: "current-password", required: true });
    const next = h("input", { type: "password", autocomplete: "new-password", minlength: 12, required: true });
    const again = h("input", { type: "password", autocomplete: "new-password", required: true });
    const form = h("form", { class: "row", onsubmit: event => {
      event.preventDefault();
      if (next.value !== again.value) { toast(t("password.differ"), true); return; }
      guarded(async () => {
        const data = await api("POST", "password", { current: current.value, new: next.value });
        csrf = data.csrf;
        current.value = next.value = again.value = "";
        toast(t("password.changed"));
        await loadSessions();
      }, event.submitter);
    } },
      h("label", {}, t("password.current"), current), h("label", {}, t("password.new"), next), h("label", {}, t("password.again"), again),
      h("button", { type: "submit" }, t("password.change")));
    password.replaceChildren(h("h2", {}, t("password.title")), form);
  }

  async function loadSessions() {
    const list = await api("GET", "sessions");
    sessions.replaceChildren(h("h2", {}, t("browsers.title")), table([
      { title: t("browsers.last_seen"), cell: s => fmt.time(s.seen_at) },
      { title: t("common.ip"), cell: s => s.ip },
      { title: t("browsers.browser"), cell: s => h("span", { class: "mono" }, s.user_agent) },
      { title: t("browsers.expires"), cell: s => fmt.time(s.expires_at) },
      { title: "", cell: s => s.current ? h("span", { class: "muted" }, t("browsers.this"))
          : h("button", { class: "danger", onclick: e => guarded(async () => { await api("DELETE", `sessions/${s.id}`); await loadSessions(); }, e.target) }, t("browsers.sign_out")) },
    ], list));
  }

  async function loadAudit() {
    const entries = await api("GET", "audit");
    audit.replaceChildren(h("h2", {}, t("audit.title")), table([
      { title: t("common.time"), cell: e => fmt.time(e.at) },
      { title: t("common.ip"), cell: e => e.ip },
      { title: t("audit.action"), cell: e => h("span", { class: e.action.endsWith("failed") ? "bad" : "" }, e.action) },
      { title: t("audit.detail"), cell: e => e.detail },
    ], entries));
  }

  renderPassword();
  guarded(loadGeneral);
  guarded(loadFlagged);
  guarded(loadSessions);
  guarded(loadAudit);
};

// ---- accounts --------------------------------------------------------

// accountBadge shows why an account is out of rotation, or ready when the
// account's checks passed.
function accountBadge(a, ready) {
  if (a.paused && a.pause_reason) return h("span", { class: "badge bad", title: a.pause_reason }, t("account.auto_paused"));
  if (a.paused) return h("span", { class: "badge warn" }, t("account.paused"));
  if (a.disabled) return h("span", { class: "badge bad", title: a.disabled }, t("account.needs_signin"));
  if (a.auth_recheck) return h("span", { class: "badge warn", title: a.auth_recheck }, t("account.rechecking_signin"));
  if (a.blocked) return h("span", { class: "badge bad", title: a.blocked }, t("account.no_proxy"));
  if (a.verify) return h("span", { class: "badge bad" }, t("account.needs_verification"));
  return ready;
}

views.accounts = container => {
  const cards = h("div", { class: "grid" });
  const emptyNotice = h("p", { class: "muted" }, t("accounts.empty"));
  const cardEntries = new Map(); // account id → {node, body, panels, actions}
  const signins = new Map(); // account id → {code, node}
  const imports = new Map(); // account id → {token, node}
  const routings = new Map(); // account id → {node, sync}
  const tests = new Map(); // account id → {node}
  const moreOpen = new Set(); // account ids showing their secondary actions
  const quotaShown = new Set(); // out-of-rotation account ids with their quota unfolded

  const setChildren = (node, ...children) => node.replaceChildren(...h("div", {}, ...children).childNodes);

  const name = h("input", { required: true, maxlength: 64, placeholder: t("accounts.name.placeholder") });
  const proxy = h("input", { placeholder: "http://127.0.0.1:7890" });
  const env = h("textarea", { rows: 1, placeholder: t("accounts.env.placeholder") });
  const form = h("form", { class: "row", onsubmit: event => {
    event.preventDefault();
    const importing = event.submitter.dataset.then === "import";
    guarded(async () => {
      const created = await api("POST", "accounts", { name: name.value.trim(), proxy: proxy.value, env: env.value.split("\n").map(s => s.trim()).filter(Boolean) });
      name.value = proxy.value = env.value = "";
      if (!importing) return startSignin(created.id);
      imports.set(created.id, makeImportPanel(created.id));
      await load();
    }, event.submitter);
  } },
    h("label", {}, t("common.name"), name),
    h("label", {}, t("accounts.proxy"), proxy),
    h("label", { class: "grow" }, t("accounts.env"), env),
    h("button", { type: "submit" }, t("accounts.add")),
    h("button", { type: "submit", "data-then": "import" }, t("accounts.add_import")));

  let manualScrolls = 0;
  const onManualScroll = () => { manualScrolls++; };
  window.addEventListener("wheel", onManualScroll, { passive: true });
  window.addEventListener("touchmove", onManualScroll, { passive: true });

  function runCardAction(accountID, button, action) {
    const snap = captureAnchor(accountID);
    return guarded(async () => {
      restoreScroll(snap);
      await action(snap);
    }, button);
  }

  function renameAccount(a, button) {
    const snap = captureAnchor(a.id);
    const value = prompt(t("accounts.rename.prompt", { name: a.name }), a.name);
    restoreScroll(snap);
    if (value === null) return;
    const next = value.trim();
    if (!next || next === a.name) return;
    guarded(async () => {
      restoreScroll(snap);
      await api("PUT", `accounts/${encodeURIComponent(a.id)}/name`, { name: next });
      toast(t("common.saved"));
      await load(snap);
    }, button);
  }

  function editProxy(a, button) {
    const snap = captureAnchor(a.id);
    const value = prompt(t("accounts.proxy.prompt", { name: a.name }), a.proxy);
    restoreScroll(snap);
    if (value === null) return;
    guarded(async () => {
      restoreScroll(snap);
      await api("PUT", `accounts/${encodeURIComponent(a.id)}/proxy`, { proxy: value });
      await load(snap);
    }, button);
  }

  async function startSignin(accountID, button) {
    await runCardAction(accountID, button, async snap => {
      const data = await api("POST", `accounts/${encodeURIComponent(accountID)}/signin`);
      signins.set(accountID, makeSigninPanel(accountID, data.url));
      await load(snap);
    });
  }

  async function submitSignin(accountID, button) {
    const state = signins.get(accountID);
    await runCardAction(accountID, button, async snap => {
      const data = await api("POST", `accounts/${encodeURIComponent(accountID)}/signin/code`, { code: state.code });
      signins.delete(accountID);
      toast(t("accounts.signed_in", { email: data.email }));
      await load(snap);
      setTimeout(() => { if (cards.isConnected) guarded(load); }, 8000);
    });
  }

  async function cancelSignin(accountID, button) {
    signins.delete(accountID);
    await runCardAction(accountID, button, async snap => {
      await api("DELETE", `accounts/${encodeURIComponent(accountID)}/signin`);
      await load(snap);
    });
  }

  function makeSigninPanel(accountID, url) {
    const state = { code: "", node: null };
    const code = h("input", { class: "grow", placeholder: t("accounts.signin.code"),
      oninput: e => { state.code = e.target.value; } });
    const link = h("a", { href: url, target: "_blank", rel: "noopener noreferrer" }, t("accounts.signin.link"));
    state.node = h("div", { class: "card" },
      h("h3", {}, t("accounts.signin.title")),
      h("ol", {},
        h("li", {}, tx("accounts.signin.step1", { link })),
        h("li", {}, t("accounts.signin.step2"))),
      h("div", { class: "row" }, code,
        h("button", { class: "primary", onclick: e => submitSignin(accountID, e.target) }, t("accounts.signin.finish")),
        h("button", { onclick: e => cancelSignin(accountID, e.target) }, t("common.cancel"))));
    return state;
  }

  async function submitImport(accountID, button) {
    const state = imports.get(accountID);
    await runCardAction(accountID, button, async snap => {
      const data = await api("POST", `accounts/${encodeURIComponent(accountID)}/signin/import`, { token: state.token });
      imports.delete(accountID);
      toast(data.verify ? t("accounts.imported_verify") : t("accounts.imported", { email: data.email }), data.verify);
      await load(snap);
    });
  }

  function makeImportPanel(accountID) {
    const state = { token: "", node: null };
    const token = h("textarea", { class: "grow mono", rows: 3, autocomplete: "off", spellcheck: "false",
      placeholder: t("accounts.import.placeholder"), oninput: e => { state.token = e.target.value; } });
    state.node = h("div", { class: "card" },
      h("h3", {}, t("accounts.import.title")),
      h("p", { class: "muted" }, t("accounts.import.hint")),
      h("div", { class: "row" }, token,
        h("button", { class: "primary", onclick: e => submitImport(accountID, e.target) }, t("accounts.import.submit")),
        h("button", { onclick: () => { imports.delete(accountID); refreshCard(accountID); } }, t("common.cancel"))));
    return state;
  }

  function accountModelPicker(offered, selected) {
    const boxes = [];
    const list = h("div", { class: "picker" });
    const add = (id, checked) => {
      const box = h("input", { type: "checkbox", value: id, checked });
      boxes.push(box);
      list.append(h("label", { class: "check" }, box, h("span", { class: "mono" }, id)));
    };
    if (offered) {
      for (const m of offered) add(m.id, selected.includes(m.id));
      return {
        node: boxes.length ? list : h("p", { class: "muted" }, "—"),
        read: () => boxes.filter(b => b.checked).map(b => b.value),
      };
    }
    for (const id of selected) add(id, true);
    return {
      node: h("div", {}, ...(boxes.length ? [list] : []), h("p", { class: "muted" }, t("accounts.models.unknown"))),
      read: () => boxes.filter(b => b.checked).map(b => b.value),
    };
  }

  function makeRoutingPanel(a) {
    const accountID = a.id;
    const priority = h("input", { type: "number", step: 1, value: String(a.priority), style: "width:90px" });
    const dedicated = h("input", { type: "checkbox", checked: Boolean(a.dedicated) });
    let known = Boolean(a.models);
    let models = accountModelPicker(a.models, a.allowed_models);
    const modelsBox = h("div", {}, models.node);
    const sync = next => {
      if (known || !next.models) return;
      known = true;
      models = accountModelPicker(next.models, models.read());
      modelsBox.replaceChildren(models.node);
    };
    const save = event => {
      event.preventDefault();
      runCardAction(accountID, event.submitter, async snap => {
        await api("PUT", `accounts/${encodeURIComponent(accountID)}/routing`, {
          priority: Math.trunc(Number(priority.value) || 0),
          dedicated: dedicated.checked,
          allowed_models: models.read(),
        });
        routings.delete(accountID);
        toast(t("common.saved"));
        await load(snap);
      });
    };
    const node = h("form", { class: "card", onsubmit: save },
      h("h3", {}, t("accounts.routing.title")),
      h("div", { class: "row" },
        h("label", { title: t("accounts.routing.priority.hint") }, t("accounts.routing.priority"), priority),
        h("label", { class: "check", title: t("accounts.routing.dedicated.hint") }, dedicated, t("accounts.routing.dedicated"))),
      h("div", { class: "field" }, t("accounts.routing.models"), modelsBox),
      h("div", { class: "row", style: "margin-top:8px" },
        h("button", { type: "submit", class: "primary" }, t("common.save")),
        h("button", { type: "button", onclick: () => { routings.delete(accountID); refreshCard(accountID); } }, t("common.cancel"))));
    return { node, sync };
  }

  function testModelOptions(a) {
    if (a.models && a.models.length) return a.models;
    const seen = new Map();
    for (const other of accounts) {
      for (const m of other.models || []) {
        if (!seen.has(m.id)) seen.set(m.id, m);
      }
    }
    return [...seen.values()];
  }

  // makeTestPanel runs one "who are you" call through the account; the model
  // is picked from the offered ones or typed, empty = the cheapest.
  function makeTestPanel(a) {
    const accountID = a.id;
    const listID = `test-models-${accountID}`;
    const datalist = h("datalist", { id: listID });
    const sync = next => {
      datalist.replaceChildren(...testModelOptions(next).map(m => h("option", { value: m.id }, m.name)));
    };
    sync(a);
    const model = h("input", { list: listID, placeholder: t("accounts.test.auto"), style: "width:240px" });
    const outcome = h("div");
    const run = event => {
      event.preventDefault();
      outcome.replaceChildren();
      runCardAction(accountID, event.submitter, async snap => {
        try {
          const result = await api("POST", `accounts/${encodeURIComponent(accountID)}/test`, { model: model.value.trim() });
          outcome.replaceChildren(
            h("p", { class: "muted" }, t("accounts.test.result", { model: result.model, effort: result.effort, ms: result.duration_ms })),
            h("p", { class: "mono" }, result.reply));
        } finally {
          await load(snap);
        }
      });
    };
    const node = h("form", { class: "card", onsubmit: run },
      h("h3", {}, t("accounts.test.title")),
      datalist,
      h("div", { class: "row" },
        h("label", {}, t("accounts.test.model"), model),
        h("button", { type: "submit", class: "primary" }, t("accounts.test.run")),
        h("button", { type: "button", onclick: () => { tests.delete(accountID); refreshCard(accountID); } }, t("accounts.test.close"))),
      outcome);
    return { node, sync };
  }

  // autoPauseNotice explains why the account was auto-paused and what to fix
  // before resuming manually.
  function autoPauseNotice(a) {
    if (!a.paused || !a.pause_reason) return null;
    return h("div", { class: "card" },
      h("p", { class: "bad" }, t("accounts.auto_paused")),
      h("p", { class: "bad mono" }, a.pause_reason));
  }

  // verifyNotice tells what to do about Google's verification request.
  function verifyNotice(a) {
    if (!a.verify) return null;
    const link = a.verify_url
      ? h("a", { href: a.verify_url, target: "_blank", rel: "noopener noreferrer" }, t("accounts.verify.link"))
      : h("span", {}, t("accounts.verify.no_link"), " ", h("a", { href: "#workers" }, t("nav.workers")));
    return h("div", { class: "card" }, h("p", { class: "bad" }, t("accounts.verify")), h("p", {}, link));
  }

  const bucketQuotaGroup = id => id.startsWith("3p-") ? "claude-gpt"
    : id.startsWith("gemini-") ? "gemini" : "";

  function quotaExhausted(a, m) {
    const group = modelQuotaGroup(m.id);
    if (a.cooldowns && a.cooldowns[group]) return true;
    const buckets = (a.quota || []).flatMap(g => g.buckets).filter(b => bucketQuotaGroup(b.id) === group);
    if (buckets.length) return buckets.some(b => b.remaining <= 0);
    const qi = m.upstream && m.upstream.quotaInfo;
    return Boolean(qi && !(qi.remainingFraction > 0));
  }

  function allPoolsExhausted(a) {
    if (a.quota && a.quota.length) {
      return a.quota.every(g => g.buckets.some(b => b.remaining <= 0 || Boolean(a.cooldowns && a.cooldowns[bucketQuotaGroup(b.id)])));
    }
    if (a.models && a.models.length) return a.models.every(m => quotaExhausted(a, m));
    return ["gemini", "claude-gpt"].every(g => a.cooldowns && a.cooldowns[g]);
  }

  function status(a) {
    if (allPoolsExhausted(a)) return accountBadge(a, h("span", { class: "badge warn" }, t("account.cooling_down")));
    if (!a.user) return accountBadge(a, h("span", { class: "badge muted" }, t("account.not_checked")));
    return accountBadge(a, h("span", { class: "badge ok" }, t("account.ready")));
  }

  function poolUsageLine(u) {
    if (!u) return null;
    const since = t("accounts.quota.used_since", { time: fmt.time(u.since) });
    if (!u.requests) return h("div", { class: "sub", style: "margin-top:2px", title: since }, t("accounts.quota.used_none"));
    const cached = u.input > 0 ? t("calls.tokens.cached", { pct: fmt.pct(cachePct(u.input, u.cached)) }) : "";
    const cost = fmt.usd(u.cost_usd) + (u.unpriced ? " " + t("calls.total.unpriced", { count: u.unpriced }) : "");
    const summary = joined(t("accounts.quota.used", { cost, input: fmt.compact(u.input), output: fmt.compact(u.output) }), cached);
    const models = u.models.map(m => {
      const mCached = m.input > 0 ? t("calls.tokens.cached", { pct: fmt.pct(cachePct(m.input, m.cached)) }) : "";
      const mCost = fmt.usd(m.cost_usd) + (m.unpriced ? " " + t("calls.total.unpriced", { count: m.unpriced }) : "");
      return joined(t("accounts.quota.used_model", { model: m.model, cost: mCost, count: m.requests, input: fmt.int(m.input), output: fmt.int(m.output) }), mCached);
    });
    return h("div", { class: "sub", style: "margin-top:2px", title: [since, ...models].join("\n") }, summary);
  }

  function quota(a) {
    const checked = a.sampled_at ? h("p", { class: "muted account-checked" }, t("accounts.sampled", { time: fmt.time(a.sampled_at) })) : null;
    if (!a.quota || !a.quota.length) {
      return [checked, a.sample_error ? null : h("p", { class: "muted" }, t("accounts.quota.none"))];
    }
    const poolUsage = g => {
      const group = g.buckets.map(b => bucketQuotaGroup(b.id)).find(Boolean);
      return group && a.pool_usage && a.pool_usage[group];
    };
    return [checked, ...a.quota.map(g => h("div", {},
      h("h3", { title: g.description || "" }, g.name),
      g.buckets.map(b => {
        const level = b.remaining <= 0.1 ? "low" : b.remaining <= 0.35 ? "mid" : "";
        return h("div", { class: "row", title: b.name },
          h("span", { class: "muted", style: "width:52px" }, b.window),
          h("div", { class: "bar grow " + level }, h("span", { style: `width:${Math.max(0, Math.min(100, b.remaining * 100))}%` })),
          h("span", { class: "mono", style: "width:150px;text-align:right" }, t("accounts.quota.left", { left: fmt.pct(b.remaining, 1), reset: fmt.until(b.reset_at) })));
      }),
      poolUsageLine(poolUsage(g))))];
  }

  function syncCardPanels(entry, a) {
    const routing = routings.get(a.id);
    if (routing) routing.sync(a);
    const test = tests.get(a.id);
    if (test) test.sync(a);
    const activePanels = [signins.get(a.id)?.node, imports.get(a.id)?.node, routing?.node, test?.node].filter(Boolean);
    const unchanged = entry.panels.children.length === activePanels.length
      && activePanels.every((n, i) => entry.panels.children[i] === n);
    if (!unchanged) entry.panels.replaceChildren(...activePanels);
  }

  function removeAccount(a, button) {
    const snap = captureAnchor(a.id);
    const ok = confirm(t("accounts.remove.confirm", { name: a.name }));
    restoreScroll(snap);
    if (!ok) return;
    guarded(async () => {
      restoreScroll(snap);
      await api("DELETE", `accounts/${encodeURIComponent(a.id)}`);
      await load(snap);
    }, button);
  }

  function updateCardControls(entry, a) {
    syncCardPanels(entry, a);
    const enc = encodeURIComponent(a.id);
    const act = (label, action, cls) => h("button", {
      class: cls || "",
      onclick: e => runCardAction(a.id, e.target, async snap => { await action(); await load(snap); }),
    }, label);
    // Sign-in buttons stay up front only while the account needs a sign-in;
    // otherwise they join the metadata edits behind More.
    const needsSignin = !a.user || Boolean(a.disabled);
    const signinActions = [
      signins.has(a.id) ? null : h("button", { onclick: e => startSignin(a.id, e.target) }, a.user || a.disabled ? t("accounts.signin_again") : t("accounts.signin")),
      imports.has(a.id) ? null : h("button", { onclick: () => { imports.set(a.id, makeImportPanel(a.id)); refreshCard(a.id); } }, t("accounts.import")),
    ];
    const showMore = moreOpen.has(a.id);
    const toggleMore = () => {
      if (showMore) moreOpen.delete(a.id);
      else moreOpen.add(a.id);
      refreshCard(a.id);
    };
    const remove = h("button", { class: "danger account-remove", onclick: e => removeAccount(a, e.target) }, t("common.remove"));
    // Remove ends the last row: the secondary one while open, sharing its
    // line when there is room and wrapping bottom-right when not.
    const secondaryActions = h("div", { class: "row account-more" },
      needsSignin ? null : signinActions,
      h("button", { onclick: e => renameAccount(a, e.target) }, t("accounts.rename")),
      routings.has(a.id) ? null : h("button", { onclick: () => { routings.set(a.id, makeRoutingPanel(a)); refreshCard(a.id); } }, t("accounts.routing.edit")),
      h("button", { onclick: e => editProxy(a, e.target) }, t("accounts.proxy.edit")),
      remove);
    setChildren(entry.actions,
      needsSignin ? signinActions : null,
      act(t("accounts.refresh"), () => api("POST", `accounts/${enc}/refresh`)),
      tests.has(a.id) ? null : h("button", {
        onclick: () => { tests.set(a.id, makeTestPanel(a)); refreshCard(a.id); },
      }, t("accounts.test")),
      a.paused ? act(t("accounts.resume"), () => api("POST", `accounts/${enc}/resume`)) : act(t("accounts.pause"), () => api("POST", `accounts/${enc}/pause`)),
      h("button", { "aria-expanded": String(showMore), onclick: toggleMore }, showMore ? t("accounts.less") : t("accounts.more")),
      showMore ? secondaryActions : remove);
  }

  // quotaSection folds an out-of-rotation account's quota until the user
  // unfolds it; the choice survives reloads.
  function quotaSection(a) {
    if (!outOfRotation(a)) return quota(a);
    const remember = e => {
      if (e.target.open) quotaShown.add(a.id);
      else quotaShown.delete(a.id);
    };
    return h("details", { class: "fold account-quota", open: quotaShown.has(a.id), ontoggle: remember },
      h("summary", {}, t("accounts.quota.title")),
      quota(a));
  }

  function updateCardEntry(entry, a) {
    const route = a.route || t("accounts.route_unknown");
    const routedModels = a.models
      ? a.allowed_models.filter(id => a.models.some(m => m.id === id))
      : a.allowed_models;
    setChildren(entry.body,
      h("div", { class: "row" },
        h("h2", { class: "grow" }, a.name, " ", hashText(a.id)),
        a.dedicated ? h("span", { class: "badge muted", title: t("accounts.dedicated.hint") }, t("account.dedicated")) : null,
        status(a)),
      a.user ? h("p", {}, `${a.user.email} · ${a.user.tier || a.user.plan}`) : null,
      a.disabled ? h("p", { class: "bad" }, a.disabled) : null,
      a.auth_recheck ? h("p", { class: "warn" }, t("accounts.auth_recheck", { error: a.auth_recheck })) : null,
      a.blocked ? h("p", { class: "bad" }, a.blocked) : null,
      autoPauseNotice(a),
      verifyNotice(a),
      Object.entries(a.cooldowns).map(([group, until]) => h("p", { class: "warn" }, t("accounts.cooldown", { group, time: fmt.until(until) }))),
      a.sample_error ? h("p", { class: "bad mono" }, t("accounts.sample_error", { error: a.sample_error })) : null,
      h("p", { class: "muted" }, joined(
        t("accounts.priority", { priority: a.priority }),
        t("accounts.turns", { count: a.turns }),
        t("accounts.procs", { count: a.procs }),
        a.env_names.length ? t("accounts.env_names", { names: a.env_names.join(", ") }) : "")),
      h("p", { class: "muted" }, a.proxy ? t("accounts.traffic", { route }) : t("accounts.traffic.no_own_proxy", { route })),
      h("p", {}, a.models ? t("accounts.models", { models: a.models.map(m => m.id).join(", ") || "—" }) : h("span", { class: "muted" }, t("accounts.models.unknown"))),
      a.allowed_models.length ? h("p", {}, t("accounts.allowed_models", { models: routedModels.join(", ") || "—" })) : null,
      quotaSection(a));
    updateCardControls(entry, a);
  }

  function outOfRotation(a) {
    return a.paused ? (a.pause_reason ? t("account.auto_paused") : t("account.paused"))
      : a.disabled ? t("account.needs_signin") : a.auth_recheck ? t("account.rechecking_signin")
      : a.blocked ? t("account.no_proxy")
      : a.verify ? t("account.needs_verification") : "";
  }

  const accountNote = a => outOfRotation(a) || (a.dedicated ? t("account.dedicated") : "");
  const accountHover = accounts => accounts.map(a => joined(a.name, accountNote(a))).join("\n");
  const accountSummary = accounts => accounts[0].name + (accounts.length > 1 ? ` (+${accounts.length - 1})` : "");

  // accountSet shows the first account in rotation and how many more
  // there are, "main (+2)"; all of them, with why one is out of rotation,
  // show on hover.
  function accountSet(accounts) {
    const ready = accounts.filter(a => !outOfRotation(a));
    const hover = accountHover(accounts);
    if (!ready.length) return h("span", { class: "muted", title: hover }, t("accounts.models.none_ready"));
    return h("span", { title: hover }, accountSummary(ready));
  }

  // modelGroups gathers the models accounts reported into available,
  // dedicated (only offered by dedicated accounts), quota-exhausted,
  // manually disabled (excluded by allowed_models), out-of-rotation (no
  // account in rotation), and upstream-unavailable sets, each grouped by
  // the set of accounts.
  function modelGroups(accounts) {
    const available = new Map();
    const dedicated = new Map();
    const exhausted = new Map();
    const manuallyDisabled = new Map();
    const inactive = new Map();
    const disabled = new Map();
    const add = (byId, m, a) => {
      if (!byId.has(m.id)) {
        byId.set(m.id, { ...m, accounts: [], exhaustedOn: [], manuallyDisabledOn: [], disabledOn: [] });
      }
      const entry = byId.get(m.id);
      entry.accounts.push(a);
      entry.upstream ||= m.upstream;
    };
    const allowsModel = (a, id) => !a.allowed_models.length || a.allowed_models.includes(id);
    for (const a of accounts) {
      for (const m of a.models || []) {
        if (outOfRotation(a)) add(inactive, m, a);
        else if (!allowsModel(a, m.id)) add(manuallyDisabled, m, a);
        else if (quotaExhausted(a, m)) add(exhausted, m, a);
        else if (a.dedicated) add(dedicated, m, a);
        else add(available, m, a);
      }
      for (const m of a.unavailable) add(disabled, m, a);
    }
    for (const [id] of dedicated) {
      if (available.has(id)) dedicated.delete(id);
    }
    for (const [id, m] of exhausted) {
      const target = available.get(id) || dedicated.get(id);
      if (!target) continue;
      target.exhaustedOn = m.accounts;
      exhausted.delete(id);
    }
    for (const [id, m] of manuallyDisabled) {
      const target = available.get(id) || dedicated.get(id);
      if (!target) continue;
      target.manuallyDisabledOn = m.accounts;
      manuallyDisabled.delete(id);
    }
    for (const [id] of inactive) {
      if (available.has(id) || dedicated.has(id) || exhausted.has(id) || manuallyDisabled.has(id)) inactive.delete(id);
    }
    for (const [id, m] of disabled) {
      const target = available.get(id) || dedicated.get(id) || exhausted.get(id) || manuallyDisabled.get(id) || inactive.get(id);
      if (!target) continue;
      target.disabledOn = m.accounts;
      disabled.delete(id);
    }
    const group = byId => {
      const groups = new Map();
      for (const m of byId.values()) {
        const key = m.accounts.map(a => a.id).join("\n");
        if (!groups.has(key)) groups.set(key, { accounts: m.accounts, models: [] });
        groups.get(key).models.push(m);
      }
      return [...groups.values()];
    };
    const unavailableCount = new Set([...exhausted.keys(), ...manuallyDisabled.keys(), ...inactive.keys(), ...disabled.keys()]).size;
    return {
      available: group(available),
      dedicated: group(dedicated),
      exhausted: group(exhausted),
      manuallyDisabled: group(manuallyDisabled),
      inactive: group(inactive),
      unavailable: group(disabled),
      counts: [available.size, dedicated.size, unavailableCount],
    };
  }

  // upstreamText lists a model's upstream record, one field per line.
  const upstreamText = record => Object.entries(record || {})
    .map(([key, value]) => `${key}: ${typeof value === "object" ? JSON.stringify(value) : value}`).join("\n");

  function modelTable(models, unavailable) {
    const up = (m, key) => m.upstream && m.upstream[key];
    const notice = m => {
      const tag = up(m, "tagDescription") || "";
      const exhausted = m.exhaustedOn.length ? t("accounts.models.exhausted_elsewhere", { accounts: m.exhaustedOn.map(a => a.name).join(", ") }) : "";
      const manual = m.manuallyDisabledOn.length ? t("accounts.models.manually_disabled_elsewhere", { accounts: m.manuallyDisabledOn.map(a => a.name).join(", ") }) : "";
      const elsewhere = m.disabledOn.length ? t("accounts.models.disabled_on", { accounts: m.disabledOn.map(a => a.name).join(", ") }) : "";
      return h("span", { class: unavailable ? "warn" : "muted" }, joined(tag, exhausted, manual, elsewhere));
    };
    return h("div", { class: "compact" }, table([
      { title: t("common.model"), cell: m => h("span", { title: upstreamText(m.upstream) || null },
          h("span", { class: "mono" }, m.id), m.name && m.name !== m.id ? h("span", { class: "muted" }, " " + m.name) : "") },
      { title: t("accounts.models.context"), num: true, cell: m => up(m, "maxTokens") ? fmt.compact(Number(up(m, "maxTokens"))) : "—" },
      { title: t("accounts.models.output"), num: true, cell: m => up(m, "maxOutputTokens") ? fmt.compact(Number(up(m, "maxOutputTokens"))) : "—" },
      { title: t("accounts.models.tiers"), cell: m => {
        const tiers = (m.efforts || []).join("/");
        return tiers ? h("span", { title: tiers }, tiers) : "";
      } },
      { title: t("accounts.models.notice"), cell: notice },
    ], models));
  }

  // The model list keeps its open/closed state across reloads.
  const modelsSummary = h("summary");
  const modelsBody = h("div");
  const modelsFold = h("details", { class: "card fold models" }, modelsSummary, modelsBody);

  function renderModels(accounts) {
    const { available, dedicated, exhausted, manuallyDisabled, inactive, unavailable, counts } = modelGroups(accounts);
    const unreported = accounts.filter(a => !a.models).length;
    modelsSummary.textContent = joined(t("accounts.models.title"), t("accounts.models.available", { count: counts[0] }),
      counts[1] ? t("accounts.models.dedicated", { count: counts[1] }) : "",
      counts[2] ? t("accounts.models.unavailable", { count: counts[2] }) : "");
    modelsBody.replaceChildren(
      ...available.map(g => h("div", { class: "model-group" }, h("h3", {}, accountSet(g.accounts)), modelTable(g.models, false))),
      ...dedicated.map(g => h("div", { class: "model-group" },
        h("h3", {}, t("accounts.models.dedicated_on"), " ", accountSet(g.accounts)), modelTable(g.models, false))),
      ...exhausted.map(g => h("div", { class: "model-group" },
        h("h3", { class: "warn" }, t("accounts.models.exhausted_on"), " ", accountSet(g.accounts)), modelTable(g.models, true))),
      ...manuallyDisabled.map(g => h("div", { class: "model-group" },
        h("h3", { class: "warn" }, t("accounts.models.manually_disabled_on"), " ", accountSet(g.accounts)), modelTable(g.models, true))),
      ...inactive.map(g => h("div", { class: "model-group" },
        h("h3", { class: "warn", title: accountHover(g.accounts) }, joined(t("accounts.models.no_rotation"), accountSummary(g.accounts))),
        modelTable(g.models, true))),
      ...unavailable.map(g => h("div", { class: "model-group" },
        h("h3", { class: "warn" }, t("accounts.models.unavailable_on"), " ", accountSet(g.accounts)), modelTable(g.models, true))),
      ...(unreported ? [h("p", { class: "muted" }, t("accounts.models.unreported", { count: unreported }))] : []));
  }

  function pickAnchorCard(anchorID) {
    if (anchorID) {
      const target = cardEntries.get(anchorID);
      if (target && target.node.isConnected) return target.node;
    }
    const headerBottom = document.querySelector("header")?.getBoundingClientRect().bottom ?? 0;
    for (const entry of cardEntries.values()) {
      if (entry.node.isConnected && entry.node.getBoundingClientRect().bottom > headerBottom) return entry.node;
    }
    return null;
  }

  function captureAnchor(anchorID) {
    const anchor = pickAnchorCard(anchorID);
    const prevCard = anchor ? anchor.previousElementSibling : null;
    return {
      anchorID,
      scrollBefore: window.scrollY,
      manualAtStart: manualScrolls,
      anchor,
      topBefore: anchor ? anchor.getBoundingClientRect().top : 0,
      prevCard,
      prevTopBefore: prevCard ? prevCard.getBoundingClientRect().top : 0,
    };
  }

  // restoreScroll keeps the acted-on (or top visible) account card at the
  // same viewport offset when focus loss, dialogs, or DOM updates shift layout.
  function restoreScroll(snap) {
    if (!snap || snap.scrollBefore <= 0 || !cards.isConnected) return;
    if (snap.anchor && snap.anchor.isConnected) {
      const delta = snap.anchor.getBoundingClientRect().top - snap.topBefore;
      if (delta) window.scrollBy(0, delta);
      return;
    }
    if (snap.prevCard && snap.prevCard.isConnected) {
      const delta = snap.prevCard.getBoundingClientRect().top - snap.prevTopBefore;
      if (delta) window.scrollBy(0, delta);
      return;
    }
    if (window.scrollY !== snap.scrollBefore) window.scrollTo(0, snap.scrollBefore);
  }

  function refreshCard(accountID) {
    const a = accounts.find(x => x.id === accountID);
    const entry = cardEntries.get(accountID);
    if (!a || !entry) return;
    const snap = captureAnchor(accountID);
    updateCardControls(entry, a);
    restoreScroll(snap);
  }

  function renderCards(list) {
    if (!list.length) {
      cardEntries.clear();
      cards.replaceChildren(emptyNotice);
      return;
    }
    emptyNotice.remove();

    const activeIDs = new Set(list.map(a => a.id));
    for (const [acctID, entry] of cardEntries) {
      if (activeIDs.has(acctID)) continue;
      entry.node.remove();
      cardEntries.delete(acctID);
      signins.delete(acctID);
      imports.delete(acctID);
      routings.delete(acctID);
      tests.delete(acctID);
      moreOpen.delete(acctID);
      quotaShown.delete(acctID);
    }

    let cursor = cards.firstElementChild;
    for (const a of list) {
      let entry = cardEntries.get(a.id);
      if (!entry) {
        const body = h("div");
        const panels = h("div");
        const actions = h("div", { class: "row account-actions" });
        entry = { node: h("div", { class: "card account-card" }, body, panels, actions), body, panels, actions };
        cardEntries.set(a.id, entry);
      }
      if (cursor !== entry.node) cards.insertBefore(entry.node, cursor);
      else cursor = cursor.nextElementSibling;
      updateCardEntry(entry, a);
    }
  }

  let accounts = [];
  async function load(priorSnap) {
    accounts = await api("GET", "accounts");
    for (const a of accounts) if (a.login_pending === false) signins.delete(a.id);
    const snap = priorSnap && priorSnap.manualAtStart === manualScrolls
      ? priorSnap
      : captureAnchor(priorSnap?.anchorID);
    renderModels(accounts);
    renderCards(accounts);
    restoreScroll(snap);
  }

  // refreshAll refreshes every account; the server runs them one at a time.
  function refreshAll(button) {
    guarded(async () => {
      const results = await Promise.allSettled(accounts.map(a => api("POST", `accounts/${encodeURIComponent(a.id)}/refresh`)));
      const failed = results.flatMap((r, i) => r.status === "rejected" && r.reason.status !== 401 ? [`${accounts[i].name}: ${r.reason.message}`] : []);
      if (failed.length) toast(failed.join("; "), true);
      else toast(t("accounts.refreshed_all", { count: results.length }));
      await load();
    }, button);
  }

  container.append(
    h("div", { class: "row" }, h("h1", { class: "grow" }, t("accounts.title")),
      h("button", { onclick: e => refreshAll(e.target) }, t("accounts.refresh_all"))),
    h("div", { class: "card" }, form), modelsFold, cards);
  // Re-render on a timer unless a sign-in, import, routing edit, or test is open.
  const stopPolling = polling(container, 10000, async () => {
    if (signins.size === 0 && imports.size === 0 && routings.size === 0 && tests.size === 0) await load();
  });
  return () => {
    stopPolling();
    window.removeEventListener("wheel", onManualScroll);
    window.removeEventListener("touchmove", onManualScroll);
  };
};

// ---- workers ---------------------------------------------------------

const LOG_PAGE_SIZE = 200;
const LOG_SCROLL_MARGIN = 160;

// agyLogViewer reads an account's agy logs: its own card, which the
// Workers page keeps across its refreshes.
function agyLogViewer() {
  const state = { account: "", file: "", level: "", q: "" };
  const box = h("div", { class: "logs" });
  const info = h("p", { class: "muted" });
  const accountSelect = h("select", { onchange: e => { state.account = e.target.value; state.file = ""; guarded(reload); } });
  const fileSelect = h("select", { onchange: e => { state.file = e.target.value; guarded(loadEntries); } });
  const level = h("select", { onchange: e => { state.level = e.target.value; guarded(loadEntries); } },
    ["", "W", "E"].map(l => h("option", { value: l }, lookup("agy_log_level", l || "all"))));
  const search = h("input", { placeholder: t("workers.logs.search.placeholder"),
    onchange: e => { state.q = e.target.value.trim(); guarded(loadEntries); } });
  const card = h("div", { class: "card" },
    h("h2", {}, t("workers.logs.title")),
    h("div", { class: "row" },
      h("label", {}, t("common.account"), accountSelect),
      h("label", {}, t("workers.logs.file"), fileSelect),
      h("label", {}, t("logs.level"), level),
      h("label", { class: "grow" }, t("logs.search"), search),
      h("button", { onclick: e => guarded(reload, e.target) }, t("workers.logs.reload"))),
    info, box);
  const enc = () => encodeURIComponent(state.account);

  let filesCtl = null;
  let entriesCtl = null;
  let entriesEpoch = 0;
  let nextBefore = "";
  let loadingOlder = false;
  let shownCount = 0;
  let totalMatched = 0;
  const partialFiles = new Set();

  function abortFiles() { if (filesCtl) { filesCtl.abort(); filesCtl = null; } }
  function abortEntries() { if (entriesCtl) { entriesCtl.abort(); entriesCtl = null; } }

  function buildEntryNodes(entries) {
    const rows = [];
    let file = "";
    for (const e of entries) {
      if (e.file !== file) {
        const hdr = h("div", { class: "muted", "data-file-header": e.file }, `— ${e.file}`);
        rows.push(hdr);
        file = e.file;
      }
      rows.push(h("div", { class: e.level === "W" ? "WARN" : e.level === "E" || e.level === "F" ? "ERROR" : "" }, e.text));
    }
    return { rows, lastFile: file };
  }

  function updateInfo() {
    const summary = nextBefore
      ? t("workers.logs.shown_more", { shown: shownCount })
      : t("workers.logs.matched", { count: totalMatched, shown: shownCount });
    info.textContent = joined(summary,
      partialFiles.size ? t("workers.logs.partial", { files: [...partialFiles].join(", ") }) : "");
  }

  function entryParams(before) {
    const q = new URLSearchParams({ limit: String(LOG_PAGE_SIZE) });
    for (const f of ["file", "level", "q"]) if (state[f]) q.set(f, state[f]);
    if (before) q.set("before", before);
    return q;
  }

  async function loadFiles() {
    abortFiles();
    const ctl = new AbortController();
    filesCtl = ctl;
    const data = await api("GET", `workers/${enc()}/logs`, undefined, { signal: ctl.signal });
    if (filesCtl !== ctl) return;
    if (!data.files.some(f => f.name === state.file)) state.file = "";
    const total = data.total ?? data.files.length;
    const allLabel = total > data.files.length
      ? t("workers.logs.all_files_capped", { shown: fmt.int(data.files.length), total: fmt.int(total) })
      : t("workers.logs.all_files");
    fileSelect.replaceChildren(h("option", { value: "" }, allLabel),
      ...data.files.map(f => h("option", { value: f.name, selected: f.name === state.file, title: f.name },
        joined(lookup("agy_log_kind", f.kind) || f.kind || f.name, f.pid ? `pid ${f.pid}` : "", fmt.bytes(f.size), fmt.time(f.modified),
          f.running ? t("workers.logs.running") : ""))));
  }

  async function loadOlderEntries() {
    if (!state.account || !nextBefore || loadingOlder || !entriesCtl) return;
    const epoch = entriesEpoch;
    const signal = entriesCtl.signal;
    loadingOlder = true;
    try {
      const data = await api("GET", `workers/${enc()}/logs/entries?${entryParams(nextBefore)}`, undefined, { signal });
      if (epoch !== entriesEpoch) return;
      nextBefore = data.next_before || "";
      for (const f of data.partial || []) partialFiles.add(f);
      if (data.entries.length) {
        const { rows, lastFile } = buildEntryNodes(data.entries);
        const prevHeight = box.scrollHeight;
        const prevTop = box.scrollTop;
        const first = box.firstElementChild;
        if (first && first.getAttribute("data-file-header") === lastFile) first.remove();
        box.prepend(...rows);
        box.scrollTop = prevTop + (box.scrollHeight - prevHeight);
        shownCount += data.entries.length;
      }
      if (!nextBefore) {
        totalMatched = shownCount + Math.max(0, (data.matched || 0) - data.entries.length);
      }
      updateInfo();
    } finally {
      if (epoch === entriesEpoch) loadingOlder = false;
    }
    if (epoch === entriesEpoch && nextBefore && box.isConnected && box.scrollTop < LOG_SCROLL_MARGIN) {
      guarded(loadOlderEntries);
    }
  }

  async function loadEntries() {
    if (!state.account) return;
    const epoch = ++entriesEpoch;
    abortEntries();
    const ctl = new AbortController();
    entriesCtl = ctl;
    loadingOlder = false;
    nextBefore = "";
    shownCount = 0;
    totalMatched = 0;
    partialFiles.clear();

    const data = await api("GET", `workers/${enc()}/logs/entries?${entryParams("")}`, undefined, { signal: ctl.signal });
    if (epoch !== entriesEpoch) return;
    nextBefore = data.next_before || "";
    shownCount = data.entries.length;
    totalMatched = data.matched || 0;
    for (const f of data.partial || []) partialFiles.add(f);

    const { rows } = buildEntryNodes(data.entries);
    box.replaceChildren(...rows);
    box.scrollTop = box.scrollHeight;
    updateInfo();
    if (nextBefore && box.isConnected && box.scrollTop < LOG_SCROLL_MARGIN) {
      guarded(loadOlderEntries);
    }
  }

  box.addEventListener("scroll", () => {
    if (box.scrollTop < LOG_SCROLL_MARGIN) guarded(loadOlderEntries);
  });

  async function reload() {
    if (!state.account) return;
    await Promise.all([loadFiles(), loadEntries()]);
  }

  return {
    card,
    stop() {
      entriesEpoch++;
      abortFiles();
      abortEntries();
    },
    // setAccounts keeps the account list current; the first account is
    // shown until another is picked.
    setAccounts(accounts) {
      const changed = accountSelect.options.length !== accounts.length
        || accounts.some((a, i) => accountSelect.options[i].value !== a.id || accountSelect.options[i].textContent !== a.name);
      if (changed) {
        accountSelect.replaceChildren(...accounts.map(a => h("option", { value: a.id }, a.name)));
      }
      if (!accounts.some(a => a.id === state.account)) {
        state.account = accounts[0]?.id || "";
        state.file = "";
        guarded(reload);
      }
      accountSelect.value = state.account;
    },
    show(id) {
      state.account = id;
      state.file = "";
      accountSelect.value = id;
      card.scrollIntoView({ behavior: "smooth" });
      guarded(reload);
    },
  };
}

views.workers = container => {
  const cards = h("div", { class: "grid worker-grid" });
  const logs = agyLogViewer();
  container.append(h("h1", {}, t("workers.title")), cards, logs.card);

  const action = (label, cls, confirmText, run) => h("button", { class: cls, onclick: e => {
    if (confirmText && !confirm(confirmText)) return;
    guarded(async () => { await run(); await load(); }, e.target);
  } }, label);

  function processes(a, now) {
    if (!a.procs.length) return h("p", { class: "muted" }, t("workers.no_procs"));
    const rows = [];
    for (const p of a.procs) {
      rows.push({ kind: "front", label: t("workers.kind.front"), pid: p.pid, agent: p.agent, up: fmt.span(p.started, now), rss: p.rss_bytes, cpu: p.cpu_seconds, sessions: "", error: p.error });
      for (const w of p.workers) {
        rows.push({ kind: "worker", label: t("workers.kind.worker", { number: w.number }), pid: w.pid, agent: "", up: "", rss: w.rss_bytes, cpu: w.cpu_seconds,
          sessions: w.sessions.map(id => id.slice(0, 8)).join(", ") });
      }
    }
    const total = rows.reduce((sum, r) => sum + r.rss, 0);
    return [
      table([
        { title: t("workers.process"), cell: r => h("span", { class: "nowrap" }, term(r.label, lookup("process", r.kind))) },
        { title: t("workers.pid"), num: true, cell: r => r.pid },
        { title: t("workers.profile"), cell: r => h("span", { class: "mono" }, r.agent) },
        { title: t("workers.up"), cell: r => h("span", { class: "nowrap" }, r.up) },
        { title: t("workers.memory"), num: true, cell: r => fmt.bytes(r.rss) },
        { title: t("workers.cpu"), num: true, cell: r => fmt.seconds(r.cpu) },
        { title: t("workers.sessions"), cell: r => h("span", { class: "mono" }, r.sessions) },
        { title: "", cell: r => r.error ? h("span", { class: "bad" }, r.error) : "" },
      ], rows),
      h("p", { class: "muted" }, t("workers.procs_total", { count: rows.length, memory: fmt.bytes(total) })),
    ];
  }

  function sessions(a, now) {
    const enc = encodeURIComponent(a.id);
    const where = s => s.worker ? t("workers.kind.worker", { number: s.worker })
      : s.pid ? t("workers.in_process")
      : term(t("workers.closed"), t("workers.closed.hint"));
    const turnTime = s => !s.turn || !s.turn.started ? "" : s.turn.parked_at
      ? t("workers.turn.parked", { elapsed: fmt.span(s.turn.started, now), waiting: fmt.span(s.turn.parked_at, now), left: fmt.span(now, s.turn.park_timeout) })
      : fmt.span(s.turn.started, now);
    return table([
      { title: t("workers.session"), cell: s => stack(h("span", { class: "mono", title: s.id }, s.id.slice(0, 8)), where(s)) },
      { title: t("common.key"), cell: s => keyName(s.key, s.key_hash) },
      { title: t("workers.state"), cell: s => !s.turn ? stack(term(t("workers.idle"), lookup("turn_state", "idle")), t("workers.last_used", { time: fmt.span(s.last_used, now) }))
          : stack(h("span", { class: s.turn.state.startsWith("waiting") ? "warn" : "ok", title: lookup("turn_state", s.turn.state) }, s.turn.state),
            joined(s.turn.model, turnTime(s))) },
      { title: "", fit: true, cell: s => {
          const path = `workers/${enc}/sessions/${encodeURIComponent(s.id)}`;
          if (s.turn) return action(t("workers.cancel_turn"), "danger nowrap", t("workers.cancel_turn.confirm", { key: keyText(s.key, s.key_hash) }), () => api("POST", path + "/cancel"));
          if (!s.pid) return "";
          return action(t("workers.close"), "nowrap", "", () => api("POST", path + "/close"));
        } },
    ], a.sessions);
  }

  function hostStatText(x) {
    if (!x.rejected) return `${x.host} ×${x.connections}`;
    const rej = t("workers.egress.rejected", { count: x.rejected });
    return x.connections ? `${x.host} ×${x.connections} (${rej})` : `${x.host} (${rej})`;
  }

  function egress(a) {
    const e = a.egress;
    if (!e) return null;
    return h("div", {},
      h("h3", {}, t("workers.outbound")),
      h("p", {}, joined(
        t("workers.egress.route", { route: e.route }),
        t("workers.egress.open", { count: e.open }),
        t("workers.egress.connections", { count: e.connections }),
        t("workers.egress.bytes", { out: fmt.bytes(e.bytes_out), in: fmt.bytes(e.bytes_in) }),
        e.rejected ? t("workers.egress.rejected", { count: e.rejected }) : "",
        e.refused ? t("workers.egress.refused", { count: e.refused }) : "")),
      e.last_error ? h("p", { class: "bad mono" }, `${fmt.time(e.last_error_at)}: ${e.last_error}`) : null,
      e.hosts.length ? h("p", { class: "muted mono" }, e.hosts.map(hostStatText).join("  ·  ")) : null);
  }

  function card(a, now) {
    const badge = accountBadge(a, h("span", { class: "badge ok" }, t("workers.turns", { count: a.turns })));
    return h("div", { class: "card" },
      h("div", { class: "row" }, h("h2", { class: "grow" }, a.name), badge,
        h("button", { onclick: () => logs.show(a.id) }, t("workers.logs.open")),
        action(t("workers.restart"), "danger", t("workers.restart.confirm", { name: a.name }),
          () => api("POST", `workers/${encodeURIComponent(a.id)}/restart`))),
      h("h3", {}, t("workers.processes")), processes(a, now),
      h("h3", {}, t("workers.sessions")), sessions(a, now),
      egress(a));
  }

  async function load() {
    const data = await api("GET", "workers");
    logs.setAccounts(data.accounts);
    cards.replaceChildren(...(data.accounts.length ? data.accounts.map(a => card(a, data.now)) : [h("p", { class: "muted" }, t("workers.empty"))]));
  }
  const stopPolling = polling(container, 3000, load);
  return () => {
    stopPolling();
    logs.stop();
  };
};

// ---- calls -----------------------------------------------------------

const PALETTE = ["#2563eb", "#16a34a", "#d97706", "#dc2626", "#7c3aed", "#0891b2", "#db2777", "#65a30d", "#9333ea", "#ea580c"];

function cachePct(input, cached) { return input > 0 ? cached / input : null; }

// tokensCell shows in/out over cache hit and reasoning, for a request or a
// sum of them. A tool_calls response without tokens made no model call.
function tokensCell(row) {
  if (!row.input && !row.output) {
    if (row.status === "ok" && row.finish === "tool_calls") return term(t("calls.tokens.serial"), t("calls.tokens.serial.hint"));
    return h("span", { class: "muted" }, "—");
  }
  return stack(t("calls.tokens.in_out", { in: fmt.compact(row.input), out: fmt.compact(row.output) }),
    joined(t("calls.tokens.cached", { pct: fmt.pct(cachePct(row.input, row.cached)) }),
      row.reasoning ? t("calls.tokens.reasoning", { n: fmt.compact(row.reasoning) }) : ""));
}

const MS_HOUR = 3600e3;
const MS_DAY = 86400e3;
const CHART_HEIGHT = 188;
const CHART_Y_WIDTH = 54;
const CHART_BASE_PLOT = 860;
const CHART_BOTTOM = 28;
const CHART_TOP_PAD = 12;
const CHART_MIN_SLOT = 5;
const CHART_MAX_BAR = 40;
const CHART_MAX_PAN_DAY_SLOT = 160;
const CHART_HOUR_LABEL_GAP = 38;
const CHART_DATE_LABEL_GAP = 42;
const CHART_DAY_LABEL_GAP = 46;
const CHART_LOAD_MARGIN = 240;
const CHART_HOUR_STEPS = [1, 2, 3, 4, 6, 12, 24];

const bucketStep = granularity => granularity === "hour" ? MS_HOUR : MS_DAY;

// alignBucketMs floors a UTC Unix ms timestamp to the start of its local
// fixed-offset hour or day bucket (returned as UTC Unix ms).
function alignBucketMs(ms, tzMin, granularity) {
  const step = bucketStep(granularity);
  const tzMs = tzMin * 60e3;
  return Math.floor((ms + tzMs) / step) * step - tzMs;
}

// formatBucket turns a tz-shifted epoch ms into "YYYY-MM-DD" or "YYYY-MM-DD HH:00",
// matching SQLite's date/strftime(..., at / 1000 + tzSec, 'unixepoch').
function formatBucket(shiftedMs, granularity) {
  const d = new Date(shiftedMs);
  const date = `${d.getUTCFullYear()}-${String(d.getUTCMonth() + 1).padStart(2, "0")}-${String(d.getUTCDate()).padStart(2, "0")}`;
  if (granularity === "day") return date;
  return `${date} ${String(d.getUTCHours()).padStart(2, "0")}:00`;
}

function parseBucketShiftedMs(bucket, granularity) {
  const iso = granularity === "hour"
    ? bucket.replace(" ", "T") + ":00Z"
    : bucket + "T00:00:00Z";
  const ms = Date.parse(iso);
  return Number.isNaN(ms) ? null : ms;
}

// buildBuckets returns every day or hour bucket covering [fromMs, toMs] in the
// fixed tzMin offset, extending end if any server row lands past toMs (clock skew).
function buildBuckets(fromMs, toMs, tzMin, granularity, sums) {
  const step = bucketStep(granularity);
  const tzMs = tzMin * 60e3;
  const start = Math.floor((fromMs + tzMs) / step) * step;
  let end = Math.floor((toMs + tzMs) / step) * step;
  for (const s of sums) {
    const parsed = parseBucketShiftedMs(s.group.split("\x1f")[0], granularity);
    if (parsed !== null && parsed > end) end = parsed;
  }
  const buckets = [];
  for (let t = start; t <= end; t += step) buckets.push(formatBucket(t, granularity));
  return buckets;
}

// mergeSummaries combines two disjoint time-range summary lists by group key.
function mergeSummaries(older, newer) {
  const merged = new Map();
  for (const s of [...older, ...newer]) {
    const prev = merged.get(s.group);
    if (!prev) {
      merged.set(s.group, { ...s });
      continue;
    }
    for (const f of ["requests", "errors", "input", "cached", "output", "reasoning", "cost_usd", "unpriced"]) {
      prev[f] = (prev[f] || 0) + (s[f] || 0);
    }
    if (!prev.key_name && s.key_name) prev.key_name = s.key_name;
  }
  return [...merged.values()];
}

// computeSlot picks the CSS-pixel width per bucket so the selected range fills
// one viewport (down to CHART_MIN_SLOT) while prepended history keeps the same scale.
function computeSlot(viewWidth, totalBuckets, rangeBuckets, granularity) {
  let slot = viewWidth / Math.max(rangeBuckets, 1);
  if (granularity === "day" && totalBuckets > rangeBuckets) {
    slot = Math.min(slot, CHART_MAX_PAN_DAY_SLOT);
  }
  slot = Math.max(slot, CHART_MIN_SLOT);
  if (totalBuckets * slot < viewWidth) {
    slot = viewWidth / Math.max(totalBuckets, 1);
  }
  return slot;
}

// bucketTicks picks X-axis labels from the actual 1:1 CSS-pixel slot width so
// timestamps fill available space without colliding and stay anchored when panning.
function bucketTicks(buckets, granularity, slot) {
  const out = [];
  if (granularity === "day") {
    const step = Math.max(1, Math.ceil(CHART_DAY_LABEL_GAP / slot));
    const last = buckets.length - 1;
    buckets.forEach((b, i) => {
      if ((last - i) % step === 0) out.push({ index: i, text: b.slice(5), date: "", major: true });
    });
    return out;
  }
  const step = CHART_HOUR_STEPS.find(s => s * slot >= CHART_HOUR_LABEL_GAP) || 24;
  let firstMidnightX = Infinity;
  buckets.forEach((b, i) => {
    const hour = Number(b.slice(11, 13));
    if (hour % step !== 0) return;
    const isMidnight = hour === 0;
    if (isMidnight && firstMidnightX === Infinity) firstMidnightX = i * slot + slot / 2;
    out.push({
      index: i,
      text: step === 24 ? b.slice(5, 10) : b.slice(11),
      date: step < 24 && isMidnight ? b.slice(5, 10) : "",
      major: isMidnight,
    });
  });
  if (step < 24 && out.length > 0 && !out[0].date) {
    const firstX = out[0].index * slot + slot / 2;
    if (firstMidnightX - firstX >= CHART_DATE_LABEL_GAP) {
      out[0].date = buckets[out[0].index].slice(5, 10);
    }
  }
  return out;
}

// stackedBars builds a 1:1 CSS-pixel SVG bar chart and fixed Y-axis with O(1)
// visible-range Y rescaling and an instant column hover highlight.
function stackedBars({ buckets, series, valueOf, label, granularity, viewWidth, rangeBuckets, rangeStartIndex }) {
  const ns = "http://www.w3.org/2000/svg";
  const svgEl = (tag, attrs, text) => {
    const node = document.createElementNS(ns, tag);
    for (const [k, v] of Object.entries(attrs)) node.setAttribute(k, v);
    if (text !== undefined) node.textContent = text;
    return node;
  };

  const totals = buckets.map(b => series.reduce((sum, s) => sum + valueOf(b, s), 0));
  const baseTop = Math.max(...totals, 0) || 1;
  const axisY = CHART_HEIGHT - CHART_BOTTOM;
  const barAreaH = axisY - CHART_TOP_PAD;

  const topText = svgEl("text", { x: 2, y: 10 }, label(baseTop));
  const yAxis = svgEl("svg", { class: "chart-y", viewBox: `0 0 ${CHART_Y_WIDTH} ${CHART_HEIGHT}` });
  yAxis.append(topText, svgEl("text", { x: 2, y: axisY }, label(0)));

  const slot = computeSlot(viewWidth, buckets.length, rangeBuckets, granularity);
  const plotWidth = Math.max(Math.ceil(buckets.length * slot), viewWidth);
  const scrollable = plotWidth > viewWidth + 1;
  const svg = svgEl("svg", { class: "chart", viewBox: `0 0 ${plotWidth} ${CHART_HEIGHT}` });
  svg.style.width = `${plotWidth}px`;

  const hoverRect = svgEl("rect", {
    class: "chart-hover", x: 0, y: 0, width: Math.max(slot, 2), height: axisY, hidden: "",
  });
  svg.append(hoverRect);

  if (rangeStartIndex > 0 && rangeStartIndex < buckets.length) {
    const bx = rangeStartIndex * slot;
    svg.append(svgEl("line", { x1: bx, y1: 0, x2: bx, y2: axisY, class: "range-bound" }));
  }

  const barsGroup = svgEl("g", { transform: `translate(0, ${axisY}) scale(1, 1)` });
  const barWidth = Math.max(Math.min(slot * 0.7, CHART_MAX_BAR), 1);

  buckets.forEach((bucket, i) => {
    let cumH = 0;
    const x = i * slot + (slot - barWidth) / 2;
    series.forEach((s, j) => {
      const v = valueOf(bucket, s);
      if (v <= 0) return;
      const hNorm = (v / baseTop) * barAreaH;
      cumH += hNorm;
      barsGroup.append(svgEl("rect", { x, y: -cumH, width: barWidth, height: hNorm, fill: PALETTE[j % PALETTE.length] }));
    });
  });
  svg.append(barsGroup);
  svg.append(svgEl("line", { x1: 0, y1: axisY, x2: plotWidth, y2: axisY, class: "axis" }));

  const placeText = (cx, y, text, cls) => {
    const half = text.length * 3.1;
    let anchor = "middle";
    let tx = cx;
    if (cx < half) {
      anchor = "start";
      tx = Math.max(0, cx - 2);
    } else if (cx + half > plotWidth) {
      anchor = "end";
      tx = Math.min(plotWidth, cx + 2);
    }
    const attrs = { x: tx, y, "text-anchor": anchor };
    if (cls) attrs.class = cls;
    svg.append(svgEl("text", attrs, text));
  };

  for (const tick of bucketTicks(buckets, granularity, slot)) {
    const cx = tick.index * slot + slot / 2;
    svg.append(svgEl("line", { x1: cx, y1: axisY, x2: cx, y2: axisY + (tick.major ? 4 : 2), class: "axis" }));
    placeText(cx, axisY + 13, tick.text, "");
    if (tick.date) placeText(cx, axisY + 25, tick.date, "tick-date");
  }

  function updateScale(scrollLeft, clientWidth) {
    const first = Math.max(0, Math.floor(scrollLeft / slot));
    const last = Math.min(buckets.length - 1, Math.ceil((scrollLeft + clientWidth) / slot) - 1);
    let visMax = 0;
    for (let i = first; i <= last; i++) {
      if (totals[i] > visMax) visMax = totals[i];
    }
    const target = visMax > 0 ? visMax : baseTop;
    barsGroup.setAttribute("transform", `translate(0, ${axisY}) scale(1, ${baseTop / target})`);
    topText.textContent = label(target);
  }

  function setHover(index) {
    if (index === null || index < 0 || index >= buckets.length) {
      hoverRect.setAttribute("hidden", "");
      return;
    }
    hoverRect.removeAttribute("hidden");
    hoverRect.setAttribute("x", index * slot);
    hoverRect.setAttribute("width", Math.max(slot, 2));
  }

  return { yAxis, svg, slot, plotWidth, scrollable, updateScale, setHover };
}

// usagePanel renders the usage filters, totals, per-day/per-hour chart,
// per-key breakdown, and request history. On /user, userMode hides the key selector.
function usagePanel(container, { userMode = false, onRefresh = null } = {}) {
  const defaultGranularity = range => range === "24h" ? "hour" : "day";
  const state = { range: "7d", key: "", model: "", account: "", metric: "cost", granularity: "day" };
  const filters = h("div", { class: "row" });
  const totals = h("div", { class: "card" });
  const chart = h("div", { class: "card" });
  const byKey = h("div", { class: "card" });
  const list = h("div", { class: "card" });
  container.append(h("div", { class: "card" }, filters), totals, chart, byKey, list);

  const chartHeader = h("div", { class: "row chart-head" });
  const chartYWrap = h("div", { style: "flex:none" });
  const chartScroll = h("div", { class: "chart-scroll" });
  const chartTip = h("div", { class: "chart-tip", hidden: true });
  const chartBox = h("div", { class: "chart-box", hidden: true }, chartYWrap, chartScroll, chartTip);
  const chartEmpty = h("p", { class: "muted", hidden: true }, t("calls.no_calls"));
  const chartLegend = h("div", { class: "legend" });
  chart.append(chartHeader, chartBox, chartEmpty, chartLegend);

  const ranges = { "24h": 1, "7d": 7, "30d": 30, "90d": 90 };
  const preloadDays = {
    hour: { "24h": 1, "7d": 7, "30d": 0, "90d": 0 },
    day: { "24h": 7, "7d": 7, "30d": 30, "90d": 90 },
  };
  const chunkDays = {
    hour: { "24h": 2, "7d": 7, "30d": 14, "90d": 30 },
    day: { "24h": 14, "7d": 14, "30d": 30, "90d": 90 },
  };
  const since = () => Date.now() - ranges[state.range] * MS_DAY;
  const query = (extra, sinceMs = Math.floor(since())) => {
    const q = new URLSearchParams({ since: String(sinceMs), ...extra });
    for (const f of ["key", "model", "account"]) if (state[f]) q.set(f, state[f]);
    return q.toString();
  };

  let earliestAt = 0;
  const preserved = {};

  const makeSelect = (field, all) => h("select", {
    onchange: e => {
      state[field] = e.target.value;
      if (preserved[field] && preserved[field].value !== state[field]) {
        preserved[field].remove();
        preserved[field] = null;
      }
      guarded(reload);
    },
  }, h("option", { value: "" }, all));

  function setOptions(el, field, options, all) {
    const selected = state[field];
    let kept = null;
    if (selected && !options.some(([v]) => v === selected)) {
      const prev = [...el.options].find(o => o.value === selected);
      kept = h("option", { value: selected, selected: true }, prev ? prev.textContent : selected);
    }
    preserved[field] = kept;
    el.replaceChildren(
      h("option", { value: "" }, all),
      ...(kept ? [kept] : []),
      ...options.map(([v, label]) => h("option", { value: v, selected: v === selected }, label)));
    el.value = selected;
  }

  const keySelect = userMode ? null : makeSelect("key", t("calls.all_keys"));
  const modelSelect = makeSelect("model", t("calls.all_models"));
  const accountSelect = makeSelect("account", t("calls.all_accounts"));
  const metrics = [["cost", t("calls.metric.cost")], ["tokens", t("calls.metric.tokens")]];

  filters.replaceChildren(
    h("label", {}, t("calls.range"), h("select", {
      onchange: e => {
        state.range = e.target.value;
        state.granularity = defaultGranularity(state.range);
        guarded(reloadWithFilters);
      },
    }, Object.keys(ranges).map(r => h("option", { value: r, selected: r === state.range }, t("calls.range.last", { range: r }))))),
    ...(keySelect ? [h("label", {}, t("common.key"), keySelect)] : []),
    h("label", {}, t("common.model"), modelSelect),
    h("label", {}, t("common.account"), accountSelect),
    h("label", {}, t("calls.chart"), h("select", { onchange: e => { state.metric = e.target.value; renderChart({ preserveScroll: true }); } },
      metrics.map(([v, label]) => h("option", { value: v, selected: v === state.metric }, label)))),
    h("span", { class: "grow" }),
    h("button", { onclick: e => guarded(async () => { await Promise.all([onRefresh ? onRefresh() : null, reloadWithFilters()]); }, e.target) }, t("common.refresh")));

  function applyFilterValues(values) {
    earliestAt = values.earliest_at || 0;
    if (keySelect) setOptions(keySelect, "key", values.key.map(k => [k.hash, keyText(k.name, k.hash)]), t("calls.all_keys"));
    setOptions(modelSelect, "model", values.model.map(v => [v, v]), t("calls.all_models"));
    setOptions(accountSelect, "account", values.account.map(a => [a.id, a.name]), t("calls.all_accounts"));
  }

  const stat = (label, value, hint) => h("div", { title: hint || "" }, h("div", { class: "muted" }, label), h("div", { style: "font-size:18px;font-weight:600" }, value));

  // quota is the weekly-quota report: uses by key, account, and group, and
  // by group the accounts with that weekly bucket.
  let quota = { accounts: {}, uses: [] };

  // accountQuota adds up each account's shares by group; shares of
  // different accounts stay apart, since plans differ in bucket size.
  function accountQuota() {
    const byAccount = new Map();
    for (const u of quota.uses) {
      let entry = byAccount.get(u.account);
      if (!entry) {
        entry = { id: u.account, name: u.account_name || u.account, groups: {} };
        byAccount.set(u.account, entry);
      }
      entry.groups[u.group] = (entry.groups[u.group] || 0) + u.used;
    }
    const entries = [...byAccount.values()].sort((a, b) => a.name.localeCompare(b.name) || a.id.localeCompare(b.id));
    if (!entries.length) return "—";
    return entries.map(e => h("div", { class: "mono", style: "font-size:13px", title: e.id || undefined }, `${e.name}: ${quotaText(e.groups, 2)}`));
  }

  // keyQuota shows the key's average share over the accounts with each
  // group's bucket (an account it did not use counts as 0), and each
  // account's share on hover.
  function keyQuota(hash) {
    const mine = quota.uses.filter(u => u.key_hash === hash);
    if (!mine.length) return null;
    const average = {};
    for (const u of mine) average[u.group] = (average[u.group] || 0) + u.used / quota.accounts[u.group].length;
    const accountLabel = u => (u.account_name && u.account_name !== u.account) ? `${u.account_name} (${u.account})` : (u.account_name || u.account);
    const byAccount = mine.map(u => `${accountLabel(u)} · ${groupName(u.group)}: ${fmt.pct(u.used, 3)}`);
    return term(t("calls.quota_average", { quota: quotaText(average, 2) }), [t("calls.quota_average.hint"), ...byAccount].join("\n"));
  }

  // quotaCell is a request's attributed quota share, or why it has none.
  function quotaCell(r) {
    if (r.quota_used !== null) return t("calls.quota_share", { pct: fmt.pct(r.quota_used, 3) });
    if (r.quota_skip === "failed") return term(t("calls.quota_failed"), lookup("quota_skip", r.quota_skip));
    if (r.quota_skip) return term(t("calls.quota_skipped"), lookup("quota_skip", r.quota_skip) || r.quota_skip);
    return term(t("calls.quota_pending"), t("calls.quota_pending.hint"));
  }

  function renderTotals(sums) {
    const sum = sums.reduce((a, s) => {
      for (const k of ["requests", "errors", "input", "cached", "output", "reasoning", "cost_usd", "unpriced"]) a[k] = (a[k] || 0) + s[k];
      return a;
    }, {});
    const price = fmt.usd(sum.cost_usd || 0) + (sum.unpriced ? " " + t("calls.total.unpriced", { count: sum.unpriced }) : "");
    totals.replaceChildren(h("div", { class: "row", style: "gap:28px" },
      stat(t("common.requests"), fmt.int(sum.requests || 0)),
      stat(t("calls.total.errors"), fmt.int(sum.errors || 0)),
      stat(t("calls.total.input"), fmt.compact(sum.input)),
      stat(t("calls.total.cached"), fmt.compact(sum.cached)),
      stat(t("calls.total.cache_hit"), fmt.pct(cachePct(sum.input, sum.cached))),
      stat(t("calls.total.output"), fmt.compact(sum.output)),
      stat(t("calls.total.price"), price),
      h("div", { title: t("calls.total.quota.hint") }, h("div", { class: "muted" }, t("calls.total.quota")), accountQuota())));
  }

  // chartWindow records the latest reload's range start, end, tz offset, and
  // filters; seriesCache holds each granularity's loaded range and rows so
  // Day/Hour toggles reuse data and panning left extends history seamlessly.
  let chartWindow = { rangeFrom: 0, to: 0, tzMin: 0, filters: { key: "", model: "", account: "" } };
  let seriesCache = { day: null, hour: null };
  let keyOrder = [];
  let activeChart = null;
  let reloadSeq = 0;
  let granularitySeq = 0;
  let drag = null;
  let hoveredIndex = -1;
  let lastPointerX = null;
  let suppressScroll = false;

  const earliestBound = (tzMin, granularity) => (earliestAt > 0 ? alignBucketMs(earliestAt, tzMin, granularity) : 0);

  function initialChartFrom(rangeFrom, tzMin, granularity) {
    const bound = earliestBound(tzMin, granularity);
    const extra = preloadDays[granularity][state.range] * MS_DAY;
    if (!bound || bound >= rangeFrom || extra === 0) return rangeFrom;
    return Math.max(bound, alignBucketMs(rangeFrom - extra, tzMin, granularity));
  }

  function chartQuery(granularity, fromMs, untilMs = 0) {
    const by = granularity === "hour" ? "hour_key" : "day_key";
    const q = new URLSearchParams({ since: String(fromMs), by, tz: String(chartWindow.tzMin) });
    if (untilMs > 0) q.set("until", String(untilMs));
    for (const f of ["key", "model", "account"]) if (chartWindow.filters[f]) q.set(f, chartWindow.filters[f]);
    return q.toString();
  }

  function hideHover() {
    hoveredIndex = -1;
    chartTip.hidden = true;
    if (activeChart) activeChart.setHover(null);
  }

  function renderTooltip(idx) {
    const { buckets, keys, names, valueOf, label } = activeChart;
    const bucket = buckets[idx];
    const rows = [];
    let total = 0;
    keys.forEach((k, j) => {
      const v = valueOf(bucket, k);
      if (v <= 0) return;
      total += v;
      rows.push({ color: PALETTE[j % PALETTE.length], name: keyText(names.get(k), k), val: label(v) });
    });
    const parts = [h("div", { class: "chart-tip-time" }, bucket)];
    for (const r of rows) {
      parts.push(h("div", { class: "chart-tip-row" },
        h("i", { style: `background:${r.color}` }),
        h("span", {}, r.name),
        h("span", { class: "chart-tip-val" }, r.val)));
    }
    if (rows.length > 1) {
      parts.push(h("div", { class: "chart-tip-row chart-tip-total" },
        h("span", {}, t("calls.chart.total")),
        h("span", { class: "chart-tip-val" }, label(total))));
    }
    chartTip.replaceChildren(...parts);
    chartTip.hidden = false;
  }

  function positionTooltip(clientX) {
    const boxRect = chartBox.getBoundingClientRect();
    const tipWidth = chartTip.offsetWidth || 160;
    const cursorX = clientX - boxRect.left;
    const gap = 14;
    let left = cursorX + gap;
    if (left + tipWidth > boxRect.width - 4) {
      left = Math.max(CHART_Y_WIDTH + 4, cursorX - tipWidth - gap);
    }
    chartTip.style.left = `${Math.round(left)}px`;
  }

  function showHover(clientX) {
    if (!activeChart || drag) return;
    const scrollRect = chartScroll.getBoundingClientRect();
    const relX = clientX - scrollRect.left;
    if (relX < 0 || relX > scrollRect.width) {
      hideHover();
      return;
    }
    lastPointerX = clientX;
    const plotX = relX + chartScroll.scrollLeft;
    const idx = Math.max(0, Math.min(activeChart.buckets.length - 1, Math.floor(plotX / activeChart.slot)));
    if (idx !== hoveredIndex) {
      hoveredIndex = idx;
      activeChart.setHover(idx);
      renderTooltip(idx);
    }
    positionTooltip(clientX);
  }

  async function loadEarlier() {
    const gran = state.granularity;
    const entry = seriesCache[gran];
    if (!entry || entry.loading) return;
    const bound = earliestBound(chartWindow.tzMin, gran);
    if (!bound || entry.from <= bound) return;
    const stepMs = chunkDays[gran][state.range] * MS_DAY;
    const nextFrom = Math.max(bound, alignBucketMs(entry.from - stepMs, chartWindow.tzMin, gran));
    if (nextFrom >= entry.from) return;

    const seq = reloadSeq;
    entry.loading = true;
    try {
      const older = await api("GET", "usage?" + chartQuery(gran, nextFrom, entry.from));
      if (seq !== reloadSeq) return;
      const prevBucketsLen = activeChart ? activeChart.buckets.length : 0;
      const prevScrollLeft = chartScroll.scrollLeft;
      entry.rows = mergeSummaries(older, entry.rows);
      entry.from = nextFrom;
      if (state.granularity === gran) renderChart({ prependFromCount: prevBucketsLen, prevScrollLeft });
    } finally {
      entry.loading = false;
    }
  }

  chartScroll.addEventListener("pointerdown", e => {
    if (e.pointerType === "touch" || e.button !== 0 || !chartScroll.classList.contains("pannable")) return;
    hideHover();
    drag = { id: e.pointerId, startX: e.clientX, startScroll: chartScroll.scrollLeft };
    if (chartScroll.setPointerCapture) chartScroll.setPointerCapture(e.pointerId);
    chartScroll.classList.add("dragging");
  });
  chartScroll.addEventListener("pointermove", e => {
    if (drag && e.pointerId === drag.id) {
      chartScroll.scrollLeft = drag.startScroll - (e.clientX - drag.startX);
      return;
    }
    showHover(e.clientX);
  });
  const endDrag = (e, resumeHover) => {
    if (!drag || e.pointerId !== drag.id) return;
    drag = null;
    chartScroll.classList.remove("dragging");
    if (resumeHover) showHover(e.clientX);
  };
  chartScroll.addEventListener("pointerup", e => endDrag(e, true));
  chartScroll.addEventListener("pointercancel", e => endDrag(e, false));
  chartScroll.addEventListener("pointerleave", () => {
    lastPointerX = null;
    if (!drag) hideHover();
  });
  chartScroll.addEventListener("scroll", () => {
    if (suppressScroll || !activeChart) return;
    activeChart.updateScale(chartScroll.scrollLeft, chartScroll.clientWidth || CHART_BASE_PLOT);
    if (!drag && hoveredIndex >= 0 && lastPointerX !== null) {
      hoveredIndex = -1;
      showHover(lastPointerX);
    }
    if (chartScroll.scrollLeft < CHART_LOAD_MARGIN) guarded(loadEarlier);
  });

  let lastObservedWidth = 0;
  let resizeObserver = null;
  if (typeof ResizeObserver !== "undefined") {
    resizeObserver = new ResizeObserver(() => {
      const w = Math.floor(chartScroll.clientWidth);
      if (!w || w === lastObservedWidth || !activeChart) return;
      lastObservedWidth = w;
      renderChart({ preserveScroll: true });
    });
    resizeObserver.observe(chartScroll);
  }

  async function setGranularity(next) {
    if (state.granularity === next) return;
    const reqSeq = ++granularitySeq;
    if (seriesCache[next] !== null) {
      state.granularity = next;
      renderChart();
      return;
    }
    const seq = reloadSeq;
    const chartFrom = initialChartFrom(chartWindow.rangeFrom, chartWindow.tzMin, next);
    const data = await api("GET", "usage?" + chartQuery(next, chartFrom));
    if (seq !== reloadSeq) return;
    seriesCache[next] = { from: chartFrom, rows: data, loading: false };
    if (reqSeq !== granularitySeq) return;
    state.granularity = next;
    renderChart();
  }

  function renderChart({ prependFromCount = 0, prevScrollLeft = 0, preserveScroll = false } = {}) {
    const entry = seriesCache[state.granularity];
    if (entry === null) return;
    hideHover();

    const granBtn = (g, text) => h("button", {
      type: "button",
      class: state.granularity === g ? "active" : "",
      "aria-pressed": String(state.granularity === g),
      onclick: e => guarded(() => setGranularity(g), e.target),
    }, text);
    chartHeader.replaceChildren(h("h2", { class: "chart-title" },
      t("calls.per"),
      h("span", { class: "gran-toggle", role: "group" },
        granBtn("day", t("calls.granularity.day")),
        granBtn("hour", t("calls.granularity.hour")))));

    const names = new Map();
    for (const s of entry.rows) {
      const k = s.group.split("\x1f")[1];
      if (!names.has(k) || (!names.get(k) && s.key_name)) names.set(k, s.key_name);
    }
    const seen = new Set(keyOrder);
    const addedKeys = [...names.keys()].filter(k => !seen.has(k))
      .sort((a, b) => (names.get(a) || "").localeCompare(names.get(b) || "") || a.localeCompare(b));
    keyOrder = keyOrder.concat(addedKeys);
    const keys = keyOrder.filter(k => names.has(k));

    const hasHistory = keys.length > 0 || (earliestAt > 0 && earliestAt < chartWindow.rangeFrom);
    if (!hasHistory) {
      activeChart = null;
      chartBox.hidden = true;
      chartEmpty.hidden = false;
      chartLegend.replaceChildren();
      return;
    }

    const oldViewWidth = chartScroll.clientWidth || CHART_BASE_PLOT;
    const oldScrollLeft = chartScroll.scrollLeft;
    const oldWasAtRight = oldScrollLeft + oldViewWidth >= chartScroll.scrollWidth - 2;

    chartBox.hidden = false;
    chartEmpty.hidden = true;
    const viewWidth = Math.max(Math.floor(chartScroll.clientWidth) || CHART_BASE_PLOT, 320);
    lastObservedWidth = Math.floor(chartScroll.clientWidth);

    const buckets = buildBuckets(entry.from, chartWindow.to, chartWindow.tzMin, state.granularity, entry.rows);
    const rangeStartBucket = formatBucket(chartWindow.rangeFrom + chartWindow.tzMin * 60e3, state.granularity);
    const rangeStartIndex = buckets.indexOf(rangeStartBucket);
    const rangeBuckets = rangeStartIndex >= 0 ? buckets.length - rangeStartIndex : buckets.length;

    const cell = new Map(entry.rows.map(s => [s.group, s]));
    const valueOf = (bucket, key) => {
      const s = cell.get(bucket + "\x1f" + key);
      if (!s) return 0;
      return state.metric === "cost" ? s.cost_usd : s.input + s.output;
    };
    const label = state.metric === "cost" ? fmt.usd : fmt.compact;
    const bars = stackedBars({
      buckets, series: keys, valueOf, label, granularity: state.granularity,
      viewWidth, rangeBuckets, rangeStartIndex,
    });

    activeChart = { ...bars, buckets, keys, names, valueOf, label };
    chartYWrap.replaceChildren(bars.yAxis);
    chartScroll.replaceChildren(bars.svg);
    chartScroll.classList.toggle("pannable", bars.scrollable);
    chartLegend.replaceChildren(...keys.map((k, i) =>
      h("span", {}, h("i", { style: `background:${PALETTE[i % PALETTE.length]}` }), keyName(names.get(k), k))));

    suppressScroll = true;
    if (prependFromCount > 0) {
      const addedPx = (buckets.length - prependFromCount) * bars.slot;
      chartScroll.scrollLeft = prevScrollLeft + addedPx;
      if (drag) drag.startScroll += addedPx;
    } else if (preserveScroll && !oldWasAtRight) {
      chartScroll.scrollLeft = oldScrollLeft;
    } else if (bars.scrollable) {
      chartScroll.scrollLeft = chartScroll.scrollWidth;
    } else {
      chartScroll.scrollLeft = 0;
    }
    suppressScroll = false;
    bars.updateScale(chartScroll.scrollLeft, viewWidth);
  }

  function renderByKey(sums) {
    byKey.replaceChildren(h("h2", {}, t("calls.per_key")), table([
      { title: t("common.key"), cell: s => keyName(s.key_name, s.group) },
      { title: t("common.requests"), num: true, cell: s => stack(fmt.int(s.requests), s.errors ? h("span", { class: "bad" }, t("calls.failed", { count: s.errors })) : null) },
      { title: t("calls.tokens"), num: true, cell: s => tokensCell(s) },
      { title: t("calls.cost"), num: true, hint: t("calls.cost.hint"), cell: s => stack(
          [fmt.usd(s.cost_usd), s.unpriced ? term("*", t("calls.unpriced", { count: s.unpriced })) : ""],
          keyQuota(s.group)) },
    ], sums));
  }

  // anchorBadge shows whether the client returned a valid encrypted_content
  // anchor when the request carried prior assistant turns.
  function anchorBadge(status) {
    const glyphs = { ok: ["+", "ok"], stale: ["~", "warn"], invalid: ["!", "bad"], missing: ["?", "bad"] };
    const glyph = glyphs[status];
    if (!glyph) return "";
    return [" ", h("span", { class: glyph[1], title: lookup("anchor", status) || status }, glyph[0])];
  }

  function modeLine(r) {
    if (!r.mode) return isSystemKey(r.key_hash) ? "—" : null;
    if (r.mode === "rewind") {
      return [term("warm", lookup("mode", "warm")), " · ", term("rewind", lookup("mode", "rewind"))];
    }
    return [term(r.mode, lookup("mode", r.mode)), r.replay_reason ? [" · ", term(r.replay_reason, lookup("replay", r.replay_reason))] : ""];
  }

  function statusBadge(r) {
    if (r.status === "ok") return term(r.finish || "ok", lookup("status", r.finish || "ok"));
    return h("span", { class: r.status === "cancelled" ? "cancelled" : "bad", title: joined(lookup("status", r.status), r.error) }, r.status);
  }

  const timeCell = r => stack(
    h("span", { class: "nowrap" }, fmt.time(r.at)),
    r.ttft_ms === null ? fmt.ms(r.duration_ms) : t("calls.time.first_output", { total: fmt.ms(r.duration_ms), first: fmt.ms(r.ttft_ms) }));

  const whoCell = r => stack(
    h("span", {},
      isSystemKey(r.key_hash)
        ? h("span", { class: "muted", title: r.key_hash }, systemKeyLabel(r.key, r.key_hash))
        : h("span", { title: r.key_hash }, r.key || shortHash(r.key_hash)),
      r.session ? [" · ", h("span", { class: "mono muted", title: r.session }, shortHash(r.session))] : null),
    [r.account ? term(r.account, r.account_id) : t("calls.no_account"), " · ", r.api || "—", r.stream ? term(" ⇢", t("calls.stream.hint")) : "", anchorBadge(r.anchor)]);

  const modelCell = r => stack(
    [h("span", { title: r.slug }, r.model), r.effort ? " · " + r.effort : ""],
    modeLine(r));

  let rows = [];
  let hasMoreRows = false;
  let loadingMoreRows = false;
  let tableHasUpstream = false;
  let requestsTbody = null;
  let currentColCount = 0;
  const expandedSerial = new Set();

  const moreButton = h("button", {
    style: "margin-top:8px",
    hidden: true,
    onclick: e => guarded(() => loadRows(true), e.target),
  }, t("calls.load_more"));

  let moreObserver = null;
  if (typeof IntersectionObserver !== "undefined") {
    moreObserver = new IntersectionObserver(entries => {
      if (entries.some(e => e.isIntersecting) && hasMoreRows && !loadingMoreRows) {
        guarded(() => loadRows(true));
      }
    }, { rootMargin: "320px" });
  }

  function syncMoreTrigger() {
    moreButton.hidden = !hasMoreRows;
    moreButton.disabled = loadingMoreRows;
    if (!moreObserver) return;
    moreObserver.unobserve(moreButton);
    if (hasMoreRows && !loadingMoreRows && moreButton.isConnected) {
      moreObserver.observe(moreButton);
    }
  }

  function serialExpansion(r, colCount) {
    const children = r.serial;
    if (!children || !children.length || !expandedSerial.has(r.id)) return null;
    return h("tr", { class: "serial-expand" },
      h("td", { colspan: colCount },
        h("table", { class: "serial-table" },
          h("tbody", {}, children.map((c, idx) =>
            h("tr", { class: "serial-child" },
              h("td", { class: "serial-step mono muted" }, `#${idx + 1}`),
              h("td", {}, timeCell(c)),
              h("td", {}, whoCell(c)),
              h("td", {}, modelCell(c)),
              h("td", {}, statusBadge(c)),
              h("td", { class: "serial-spacer" })))))));
  }

  function requestColumns(anyUpstream) {
    return [
      { title: t("common.time"), cell: timeCell },
      { title: t("calls.who"), cell: whoCell },
      { title: t("calls.model_mode"), cell: modelCell },
      { title: t("calls.status"), cell: r => {
          const count = r.serial ? r.serial.length : 0;
          if (!count) return statusBadge(r);
          const open = expandedSerial.has(r.id);
          return stack(statusBadge(r),
            h("button", {
              type: "button",
              class: "link serial-toggle",
              "aria-expanded": String(open),
              title: t("calls.serial.fold.hint"),
              onclick: e => {
                const nowOpen = !expandedSerial.has(r.id);
                if (nowOpen) expandedSerial.add(r.id);
                else expandedSerial.delete(r.id);
                const btn = e.currentTarget;
                btn.setAttribute("aria-expanded", String(nowOpen));
                if (btn.firstChild) btn.firstChild.nodeValue = `${nowOpen ? "▾" : "▸"} `;
                const tr = btn.closest("tr");
                const next = tr ? tr.nextElementSibling : null;
                if (next && next.classList.contains("serial-expand")) next.remove();
                if (nowOpen && tr) {
                  const exp = serialExpansion(r, currentColCount);
                  if (exp) tr.after(exp);
                }
              },
            }, `${open ? "▾" : "▸"} `, t("calls.serial.fold", { count })));
        } },
      { title: t("calls.tokens"), num: true, cell: r => tokensCell(r) },
      { title: t("calls.cost"), num: true, hint: t("calls.cost.hint"), cell: r => !r.input && !r.output ? h("span", { class: "muted" }, "—") : stack(fmt.usd(r.cost_usd),
          quotaCell(r)) },
      // Only while some request has captured calls; the column is empty otherwise.
      ...(anyUpstream ? [{ title: t("upstream.column"), cell: r => r.upstream > 0
        ? h("a", { href: "#upstream/" + r.id }, t("upstream.open", { count: r.upstream })) : null }] : []),
    ];
  }

  function buildRequestRowNodes(columns, batch) {
    const cellClass = c => [c.num && "num", c.fit && "fit", c.actions && "actions-cell", c.cls].filter(Boolean).join(" ");
    const nodes = [];
    for (const row of batch) {
      nodes.push(h("tr", {}, columns.map(c => h("td", { class: cellClass(c) }, c.cell(row)))));
      const exp = serialExpansion(row, columns.length);
      if (exp) nodes.push(exp);
    }
    return nodes;
  }

  function renderRows() {
    tableHasUpstream = rows.some(r => r.upstream > 0);
    const cols = requestColumns(tableHasUpstream);
    currentColCount = cols.length;
    const tbl = table(cols, rows, null, serialExpansion);
    requestsTbody = rows.length ? tbl.querySelector("tbody") : null;
    list.replaceChildren(h("div", {},
      h("h2", {}, t("calls.requests")),
      tbl,
      moreButton,
      h("p", { class: "muted" }, t("calls.requests.note"))));
    syncMoreTrigger();
  }

  async function loadRows(more) {
    if (more && (!hasMoreRows || loadingMoreRows)) return;
    const seq = reloadSeq;
    const rangeFrom = chartWindow.rangeFrom || Math.floor(since());
    const before = more && rows.length ? { before: String(rows[rows.length - 1].id) } : {};
    if (more) {
      loadingMoreRows = true;
      syncMoreTrigger();
    }
    try {
      const page = await api("GET", "requests?" + query({ limit: "100", ...before }, rangeFrom));
      if (seq !== reloadSeq) return;
      const wasEmpty = rows.length === 0;
      rows = more ? rows.concat(page) : page;
      hasMoreRows = page.length === 100;
      const nextHasUpstream = tableHasUpstream || page.some(r => r.upstream > 0);
      if (!more || wasEmpty || !requestsTbody || nextHasUpstream !== tableHasUpstream) {
        renderRows();
      } else if (page.length) {
        const cols = requestColumns(tableHasUpstream);
        requestsTbody.append(...buildRequestRowNodes(cols, page));
      }
    } finally {
      if (seq === reloadSeq) {
        loadingMoreRows = false;
        syncMoreTrigger();
      }
    }
  }

  async function reload(rangeFrom = Math.floor(since()), withFilters = false) {
    const seq = ++reloadSeq;
    granularitySeq++;
    loadingMoreRows = false;
    const tzMin = -new Date().getTimezoneOffset();
    const tz = String(tzMin);
    const granularity = state.granularity;
    const by = granularity === "hour" ? "hour_key" : "day_key";
    const extra = preloadDays[granularity][state.range] * MS_DAY;
    const queryChartFrom = withFilters
      ? (extra > 0 ? alignBucketMs(rangeFrom - extra, tzMin, granularity) : rangeFrom)
      : initialChartFrom(rangeFrom, tzMin, granularity);
    const snapshotFilters = { key: state.key, model: state.model, account: state.account };

    const [filterValues, keySums, bucketSums, quotaReport, firstPage] = await Promise.all([
      withFilters ? api("GET", "usage/filters?" + new URLSearchParams({ since: String(rangeFrom) })) : Promise.resolve(null),
      api("GET", "usage?" + query({ by: "key", tz }, rangeFrom)),
      api("GET", "usage?" + query({ by, tz }, queryChartFrom)),
      api("GET", "usage/quota?" + query({}, rangeFrom)),
      api("GET", "requests?" + query({ limit: "100" }, rangeFrom)),
    ]);
    if (seq !== reloadSeq) return;
    if (filterValues !== null) applyFilterValues(filterValues);

    const chartFrom = initialChartFrom(rangeFrom, tzMin, granularity);
    chartWindow = { rangeFrom, to: Date.now(), tzMin, filters: snapshotFilters };
    keyOrder = [];
    seriesCache = { day: null, hour: null, [granularity]: { from: chartFrom, rows: bucketSums, loading: false } };
    quota = quotaReport;
    expandedSerial.clear();
    rows = firstPage;
    hasMoreRows = firstPage.length === 100;

    renderTotals(keySums);
    renderChart();
    renderByKey(keySums);
    renderRows();
  }

  function reloadWithFilters() {
    return reload(Math.floor(since()), true);
  }

  guarded(reloadWithFilters);
  return () => {
    reloadSeq++;
    if (resizeObserver) resizeObserver.disconnect();
    if (moreObserver) moreObserver.disconnect();
  };
}

views.calls = container => {
  container.append(h("h1", {}, t("calls.title")));
  return usagePanel(container);
};

// ---- upstream calls --------------------------------------------------

// The kinds of block the upstream view folds, in toolbar order.
const BLOCK_KINDS = ["meta", "system", "tools", "user", "model", "thought", "signature", "call", "result", "other"];
// Kinds that start folded: long, and mostly the same in every call of a session.
const FOLDED_KINDS = ["meta", "system", "tools", "signature"];
const PREVIEW_CHARS = 100;
const PREVIEW_SCAN_CHARS = 512;

const blockKindLabels = () => ({
  meta: t("upstream.kind.meta"), system: t("upstream.kind.system"), tools: t("upstream.kind.tools"), user: t("upstream.kind.user"),
  model: t("upstream.kind.model"), thought: t("upstream.kind.thought"), signature: t("upstream.kind.signature"), call: t("upstream.kind.call"), result: t("upstream.kind.result"),
  other: t("upstream.kind.other"),
});

const prettyJSON = value => JSON.stringify(value, null, 2);
const preview = text => text.slice(0, PREVIEW_SCAN_CHARS).replace(/\s+/g, " ").trim().slice(0, PREVIEW_CHARS);

// block is a foldable piece of the conversation; the toolbar folds blocks by kind.
// Folded blocks defer stringification and <pre> DOM construction until opened.
function block(kind, title, previewText, content, { startOpen = !FOLDED_KINDS.includes(kind) } = {}) {
  const node = h("details", { class: "blk blk-" + kind, "data-kind": kind, open: startOpen },
    h("summary", {}, h("span", { class: "blk-title" }, title), previewText ? h("span", { class: "muted" }, " " + previewText) : null));
  let materialized = false;
  const materialize = () => {
    if (materialized) return;
    materialized = true;
    const text = typeof content === "function" ? content() : content;
    node.append(h("pre", { class: "blk-text" }, text));
  };
  node._materialize = materialize;
  if (startOpen) {
    materialize();
  } else {
    node.addEventListener("toggle", () => { if (node.open) materialize(); });
  }
  return node;
}

// contentBlock shows what a part holds: text, a thought, a tool call or
// result, or something else (an image, say) as JSON.
function contentBlock(role, part, labels) {
  if (typeof part.text === "string") {
    const kind = part.thought === true ? "thought" : role === "user" ? "user" : "model";
    return block(kind, labels[kind], preview(part.text), part.text);
  }
  if (part.functionCall) return block("call", `${labels.call}: ${part.functionCall.name}`, "", () => prettyJSON(part.functionCall));
  if (part.functionResponse) return block("result", `${labels.result}: ${part.functionResponse.name}`, "", () => prettyJSON(part.functionResponse));
  if (part.inlineData) {
    const { data, ...rest } = part.inlineData;
    return block("other", labels.other, t("upstream.inline_data", { type: rest.mimeType || "?", size: fmt.bytes(data ? data.length : 0) }), () => prettyJSON(rest));
  }
  return block("other", labels.other, "", () => prettyJSON(part));
}

// partBlocks lays out one part of a message: its content, then the thought
// signature it carries, if any, as a block of its own.
function partBlocks(role, part, labels) {
  const { thoughtSignature, ...content } = part;
  const blocks = [contentBlock(role, content, labels)];
  if (thoughtSignature) {
    const summary = t("upstream.signature_length", { length: thoughtSignature.length }) + " " + preview(thoughtSignature);
    blocks.push(block("signature", labels.signature, summary, thoughtSignature));
  }
  return blocks;
}

function toolBlocks(tools, labels) {
  return tools.flatMap(tool => (tool.functionDeclarations || [null]).map(decl => decl
    ? block("tools", decl.name, preview(decl.description || ""), () => prettyJSON(decl))
    : block("tools", labels.tools, "", () => prettyJSON(tool))));
}

// requestBlocks lays out the call's request as agy sent it.
function requestBlocks(body, labels) {
  const { request = {}, ...envelope } = body;
  const { contents = [], tools = [], systemInstruction, ...settings } = request;
  const blocks = [block("meta", labels.meta, "", () => prettyJSON({ ...envelope, request: settings }))];
  for (const part of (systemInstruction && systemInstruction.parts) || []) {
    blocks.push(block("system", labels.system, preview(part.text || ""), () => part.text || prettyJSON(part)));
  }
  blocks.push(...toolBlocks(tools, labels));
  for (const message of contents) {
    for (const part of message.parts || []) blocks.push(...partBlocks(message.role, part, labels));
  }
  return blocks;
}

function responseBlocks(response, truncated, labels) {
  const blocks = response.parts.flatMap(part => partBlocks("model", part, labels));
  const meta = {};
  if (response.finish_reason) meta.finishReason = response.finish_reason;
  if (response.usage) meta.usageMetadata = response.usage;
  if (Object.keys(meta).length) blocks.push(block("meta", t("upstream.response_meta"), "", () => prettyJSON(meta)));
  if (response.text) blocks.push(block("other", labels.other, preview(response.text), response.text));
  const notices = [];
  if (truncated) notices.push(h("p", { class: "bad" }, t("upstream.truncated")));
  if (response.skipped) notices.push(h("p", { class: "muted" }, t("upstream.skipped", { count: response.skipped })));
  return [...notices, ...blocks];
}

// foldToolbar has, for each kind present in root, buttons that fold or
// unfold all its blocks, and the same for all blocks.
function foldToolbar(root, labels) {
  const setOpen = (selector, open) => {
    for (const d of root.querySelectorAll(selector)) {
      if (open && d._materialize) d._materialize();
      d.open = open;
    }
  };
  const buttons = (label, selector, count) => h("span", { class: "fold-group" },
    label + (count === undefined ? "" : ` (${count})`),
    h("button", { type: "button", onclick: () => setOpen(selector, false) }, t("upstream.collapse")),
    h("button", { type: "button", onclick: () => setOpen(selector, true) }, t("upstream.expand")));
  const counts = new Map();
  for (const child of root.children) {
    const kind = child.getAttribute && child.getAttribute("data-kind");
    if (kind) counts.set(kind, (counts.get(kind) || 0) + 1);
  }
  const kinds = BLOCK_KINDS.filter(kind => counts.has(kind));
  return h("div", { class: "fold-bar" }, buttons(t("upstream.all"), "details.blk"),
    kinds.map(kind => buttons(labels[kind], `details[data-kind="${kind}"]`, counts.get(kind))));
}

function renderCapturedCall(detail, call) {
  const labels = blockKindLabels();
  const content = h("div", { class: "blk-list" });
  const request = call.request ? requestBlocks(call.request, labels) : [block("other", labels.other, "", call.request_text)];
  content.append(h("h3", {}, t("upstream.request"), " ", h("span", { class: "muted" }, fmt.bytes(call.request_bytes))), ...request,
    h("h3", {}, t("upstream.response"), " ", h("span", { class: "muted" }, joined(String(call.status), fmt.bytes(call.response_bytes)))),
    ...responseBlocks(call.response, call.response_truncated, labels));
  detail.replaceChildren(foldToolbar(content, labels), content);
}

views.upstream = (container, requestId) => {
  const info = h("div", { class: "card" });
  const detail = h("div", {});
  container.append(h("h1", {}, t("upstream.title")), h("p", {}, h("a", { href: "#calls" }, t("upstream.back"))), info, detail);

  let callCtl = new AbortController();
  async function showCall(id) {
    if (callCtl) callCtl.abort();
    const ctl = new AbortController();
    callCtl = ctl;
    const call = await api("GET", "upstream-calls/" + id, undefined, { signal: ctl.signal });
    if (callCtl !== ctl) return;
    renderCapturedCall(detail, call);
  }

  guarded(async () => {
    const calls = await api("GET", `requests/${encodeURIComponent(requestId)}/upstream`, undefined, { signal: callCtl.signal });
    if (!calls.length) {
      info.replaceChildren(h("p", { class: "muted" }, t("upstream.none")));
      return;
    }
    const sessions = [...new Set(calls.map(c => `${c.account}/${c.session}`))];
    const select = h("select", { onchange: e => guarded(() => showCall(e.target.value)) },
      calls.map(c => h("option", { value: c.id }, joined(`#${c.seq}`, c.model, String(c.status), fmt.time(c.at)))));
    select.value = calls[calls.length - 1].id;
    info.replaceChildren(
      h("div", { class: "row" }, h("label", {}, t("upstream.call"), select),
        h("div", {}, h("div", { class: "muted" }, t("upstream.sessions")), sessions.map(s => h("div", { class: "mono" }, s)))));
    await showCall(select.value);
  });

  return () => { if (callCtl) callCtl.abort(); };
};

views.flagged = (container, rawFingerprint) => {
  const fingerprint = decodeURIComponent(rawFingerprint || "");
  const info = h("div", { class: "card" });
  const detail = h("div", {});
  container.append(h("h1", {}, t("flagged.title")), h("p", {}, h("a", { href: "#settings/flagged" }, t("flagged.back"))), info, detail);

  const ctl = new AbortController();
  async function loadInfo() {
    const p = await api("GET", "flagged-prompts/" + encodeURIComponent(fingerprint), undefined, { signal: ctl.signal });
    info.replaceChildren(flaggedTable([p], loadInfo, {
      detailMode: true,
      onDeleted: () => { location.hash = "#settings/flagged"; },
    }));
    return p;
  }

  guarded(async () => {
    const p = await loadInfo();
    if (p.call) {
      renderCapturedCall(detail, p.call);
      return;
    }
    const labels = blockKindLabels();
    const sys = block("system", labels.system, preview(p.text || ""), p.text || "", { startOpen: true });
    const content = h("div", { class: "blk-list" }, h("p", { class: "muted" }, t("flagged.legacy_only")), sys);
    detail.replaceChildren(foldToolbar(content, labels), content);
  });

  return () => ctl.abort();
};

views.user = (container, initialData) => {
  const keyCard = h("div", { class: "card" });
  container.append(h("h1", {}, t("calls.title")), keyCard);

  function renderKey(data) {
    keyCard.replaceChildren(table(keyColumns(data.groups), [data.key], k => k.revoked_at ? "revoked" : ""));
  }

  renderKey(initialData);
  return usagePanel(container, { userMode: true, onRefresh: async () => renderKey(await api("GET", "key")) });
};

// ---- logs ------------------------------------------------------------

const MAX_LOG_LINES = 5000;

views.logs = container => {
  const state = { level: "info", component: "", account: "", q: "", live: true };
  const box = h("div", { class: "logs" });
  const count = h("span", { class: "muted" });
  let source = null;
  let abortCtl = null;
  let epoch = 0;
  let lines = 0;
  let hasOlder = false;
  let loadingOlder = false;

  const filterInput = (field, placeholder) => h("input", { placeholder, value: state[field],
    onchange: e => { state[field] = e.target.value.trim(); restart(); } });
  const level = h("select", { onchange: e => { state.level = e.target.value; restart(); } },
    ["debug", "info", "warn", "error"].map(l => h("option", { value: l, selected: l === state.level }, l + "+")));
  const component = h("select", { onchange: e => { state.component = e.target.value; restart(); } },
    h("option", { value: "" }, t("logs.all_components")),
    ["gateway", "pool", "bridge", "usage", "control", "admin"].map(c => h("option", { value: c }, c)));
  const live = h("input", { type: "checkbox", checked: state.live, onchange: e => { state.live = e.target.checked; restart(); } });

  container.append(h("h1", {}, t("logs.title")),
    h("div", { class: "card row" },
      h("label", {}, t("logs.level"), level),
      h("label", {}, t("logs.component"), component),
      h("label", {}, t("common.account"), filterInput("account", t("logs.any"))),
      h("label", { class: "grow" }, t("logs.search"), filterInput("q", t("logs.search.placeholder"))),
      h("label", { style: "flex-direction:row;align-items:center" }, live, t("logs.follow")),
      h("button", { onclick: () => { box.replaceChildren(); lines = 0; hasOlder = false; count.textContent = ""; } }, t("logs.clear")),
      count),
    box);

  const params = () => {
    const q = new URLSearchParams({ level: state.level });
    for (const f of ["component", "account", "q"]) if (state[f]) q.set(f, state[f]);
    return q;
  };

  function formatEntry(e) {
    const fields = e.attrs.filter(a => a.key !== "component").map(a => `${a.key}=${/\s/.test(a.value) ? JSON.stringify(a.value) : a.value}`).join(" ");
    const node = h("div", { class: e.level }, `${fmt.clock(e.time)} ${e.level.padEnd(5)} ${e.attrs.find(a => a.key === "component")?.value || "-"} ${e.message} ${fields}`);
    node._seq = e.seq;
    return node;
  }

  function append(entries) {
    if (!entries.length) {
      count.textContent = t("logs.lines", { count: lines });
      return;
    }
    const atBottom = box.scrollTop + box.clientHeight >= box.scrollHeight - 20;
    const nodes = entries.map(formatEntry);
    box.append(...nodes);
    lines += nodes.length;
    if (atBottom && lines > MAX_LOG_LINES) {
      while (lines > MAX_LOG_LINES) {
        box.firstChild.remove();
        lines--;
      }
      hasOlder = true;
    }
    count.textContent = t("logs.lines", { count: lines });
    if (atBottom) box.scrollTop = box.scrollHeight;
  }

  async function loadOlder() {
    const topSeq = box.firstChild && box.firstChild._seq;
    if (!hasOlder || loadingOlder || !topSeq || !abortCtl) return;
    const myEpoch = epoch;
    const signal = abortCtl.signal;
    loadingOlder = true;
    try {
      const q = params();
      q.set("before", String(topSeq));
      q.set("limit", String(LOG_PAGE_SIZE));
      const older = await api("GET", "logs?" + q.toString(), undefined, { signal });
      if (myEpoch !== epoch) return;
      hasOlder = older.length === LOG_PAGE_SIZE;
      if (older.length) {
        const prevHeight = box.scrollHeight;
        const prevTop = box.scrollTop;
        const nodes = older.map(formatEntry);
        box.prepend(...nodes);
        lines += nodes.length;
        box.scrollTop = prevTop + (box.scrollHeight - prevHeight);
        count.textContent = t("logs.lines", { count: lines });
      }
    } finally {
      if (myEpoch === epoch) loadingOlder = false;
    }
    if (myEpoch === epoch && hasOlder && box.isConnected && box.scrollTop < LOG_SCROLL_MARGIN) {
      guarded(loadOlder);
    }
  }

  box.addEventListener("scroll", () => {
    if (box.scrollTop < LOG_SCROLL_MARGIN) guarded(loadOlder);
  });

  function stop() {
    epoch++;
    if (abortCtl) { abortCtl.abort(); abortCtl = null; }
    if (source) { source.close(); source = null; }
  }

  async function restart() {
    stop();
    const myEpoch = epoch;
    const ctl = new AbortController();
    abortCtl = ctl;
    box.replaceChildren();
    lines = 0;
    hasOlder = false;
    loadingOlder = false;
    await guarded(async () => {
      const q = params();
      q.set("limit", String(LOG_PAGE_SIZE));
      const initial = await api("GET", "logs?" + q.toString(), undefined, { signal: ctl.signal });
      if (myEpoch !== epoch) return;
      hasOlder = initial.length === LOG_PAGE_SIZE;
      append(initial);
      box.scrollTop = box.scrollHeight;
    });
    if (myEpoch !== epoch) return;
    if (hasOlder && box.isConnected && box.scrollTop < LOG_SCROLL_MARGIN) {
      guarded(loadOlder);
    }
    if (!state.live) return;
    // EventSource sends the session cookie; GET needs no CSRF token.
    source = new EventSource("/admin/api/logs/stream?" + params().toString());
    source.onmessage = msg => append([JSON.parse(msg.data)]);
    source.onerror = () => { count.textContent = t("logs.interrupted"); };
  }

  restart();
  return stop;
};
