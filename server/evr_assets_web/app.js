// Guild Assets: the asset website atlas serves at /evr/assets/ (server: evr_assets_site.go).
"use strict";

const $ = (s, el = document) => el.querySelector(s);
const $$ = (s, el = document) => [...el.querySelectorAll(s)];
const CHUNK = 192 * 1024; // the server's chunk limit
const state = { me: null, guild: null, data: null, tab: "cosmetics", kind: "decal", rarity: "superb", files: {}, owners: null, stock: null, stockShown: 120 };

const ERRORS = {
  oauth_not_configured: "Discord sign-in is not set up on this server yet (DISCORD_CLIENT_SECRET / EVR_ASSETS_REDIRECT_URI).",
  state: "The sign-in expired or was opened in another tab. Try again.",
  discord: "Discord did not confirm the sign-in. Try again.",
  no_account: "That Discord account has no Echo VR account on this server yet. Link it in game first.",
};

function el(tag, attrs = {}, ...kids) {
  const e = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs)) {
    if (v === undefined || v === null || v === false) continue;
    if (k === "class") e.className = v;
    else if (k === "text") e.textContent = v;
    else if (k.startsWith("on")) e.addEventListener(k.slice(2), v);
    else if (k === "style") e.style.cssText = v;
    else e.setAttribute(k, v === true ? "" : v);
  }
  for (const k of kids.flat()) if (k !== null && k !== undefined && k !== false) e.append(k instanceof Node ? k : document.createTextNode(k));
  return e;
}

function toast(msg, error = false) {
  const t = el("div", { class: "toast" + (error ? " error" : ""), text: msg });
  $("#toasts").append(t);
  setTimeout(() => t.remove(), error ? 7000 : 4000);
}

async function api(path, opts = {}) {
  const init = { method: opts.method || "GET", headers: {}, credentials: "same-origin" };
  if (init.method !== "GET") init.headers["X-EVR-Assets"] = "1";
  if (opts.json !== undefined) {
    init.headers["Content-Type"] = "application/json";
    init.body = JSON.stringify(opts.json);
  } else if (opts.body) init.body = opts.body;
  const r = await fetch("api/" + path, init);
  if (r.status === 204) return null;
  let body = null;
  try { body = await r.json(); } catch { /* not JSON */ }
  if (!r.ok && !(opts.allow || []).includes(r.status)) throw new Error((body && body.error) || `${r.status} ${r.statusText}`);
  return opts.allow ? { status: r.status, body } : body;
}

// ---- SHA-256 (WebCrypto when available, else a small fallback for plain-http LAN tests) ----
async function sha256Hex(buf) {
  if (window.crypto && crypto.subtle) {
    const d = await crypto.subtle.digest("SHA-256", buf);
    return [...new Uint8Array(d)].map((b) => b.toString(16).padStart(2, "0")).join("");
  }
  return sha256Fallback(new Uint8Array(buf));
}
function sha256Fallback(m) {
  const K = new Uint32Array([0x428a2f98,0x71374491,0xb5c0fbcf,0xe9b5dba5,0x3956c25b,0x59f111f1,0x923f82a4,0xab1c5ed5,0xd807aa98,0x12835b01,0x243185be,0x550c7dc3,0x72be5d74,0x80deb1fe,0x9bdc06a7,0xc19bf174,0xe49b69c1,0xefbe4786,0x0fc19dc6,0x240ca1cc,0x2de92c6f,0x4a7484aa,0x5cb0a9dc,0x76f988da,0x983e5152,0xa831c66d,0xb00327c8,0xbf597fc7,0xc6e00bf3,0xd5a79147,0x06ca6351,0x14292967,0x27b70a85,0x2e1b2138,0x4d2c6dfc,0x53380d13,0x650a7354,0x766a0abb,0x81c2c92e,0x92722c85,0xa2bfe8a1,0xa81a664b,0xc24b8b70,0xc76c51a3,0xd192e819,0xd6990624,0xf40e3585,0x106aa070,0x19a4c116,0x1e376c08,0x2748774c,0x34b0bcb5,0x391c0cb3,0x4ed8aa4a,0x5b9cca4f,0x682e6ff3,0x748f82ee,0x78a5636f,0x84c87814,0x8cc70208,0x90befffa,0xa4506ceb,0xbef9a3f7,0xc67178f2]);
  const H = new Uint32Array([0x6a09e667,0xbb67ae85,0x3c6ef372,0xa54ff53a,0x510e527f,0x9b05688c,0x1f83d9ab,0x5be0cd19]);
  const len = m.length, total = ((len + 9 + 63) >> 6) << 6, p = new Uint8Array(total);
  p.set(m); p[len] = 0x80;
  const dv = new DataView(p.buffer);
  dv.setUint32(total - 4, (len * 8) >>> 0); dv.setUint32(total - 8, Math.floor(len / 0x20000000));
  const w = new Uint32Array(64), r = (x, n) => (x >>> n) | (x << (32 - n));
  for (let o = 0; o < total; o += 64) {
    for (let i = 0; i < 16; i++) w[i] = dv.getUint32(o + i * 4);
    for (let i = 16; i < 64; i++) {
      const s0 = r(w[i - 15], 7) ^ r(w[i - 15], 18) ^ (w[i - 15] >>> 3), s1 = r(w[i - 2], 17) ^ r(w[i - 2], 19) ^ (w[i - 2] >>> 10);
      w[i] = (w[i - 16] + s0 + w[i - 7] + s1) >>> 0;
    }
    let [a, b, c, d, e, f, g, h] = H;
    for (let i = 0; i < 64; i++) {
      const t1 = (h + (r(e, 6) ^ r(e, 11) ^ r(e, 25)) + ((e & f) ^ (~e & g)) + K[i] + w[i]) >>> 0;
      const t2 = ((r(a, 2) ^ r(a, 13) ^ r(a, 22)) + ((a & b) ^ (a & c) ^ (b & c))) >>> 0;
      h = g; g = f; f = e; e = (d + t1) >>> 0; d = c; c = b; b = a; a = (t1 + t2) >>> 0;
    }
    H[0] += a; H[1] += b; H[2] += c; H[3] += d; H[4] += e; H[5] += f; H[6] += g; H[7] += h;
  }
  return [...H].map((x) => x.toString(16).padStart(8, "0")).join("");
}

// Uploads a file in chunks; resumes where the server says. Returns its sha256.
async function upload(file, onProgress) {
  const buf = await file.arrayBuffer();
  const sha = await sha256Hex(buf);
  let offset = 0;
  while (offset < buf.byteLength) {
    const end = Math.min(offset + CHUNK, buf.byteLength);
    const q = `guilds/${state.guild.group_id}/upload?sha256=${sha}&size=${buf.byteLength}&offset=${offset}`;
    const r = await api(q, { method: "POST", body: buf.slice(offset, end), allow: [409] });
    if (r.body.complete) { onProgress && onProgress(1); return sha; }
    offset = r.body.received;
    onProgress && onProgress(offset / buf.byteLength);
  }
  return sha;
}

// ---- boot ----
async function boot() {
  const err = new URLSearchParams(location.search).get("error");
  if (err) { $("#banner").textContent = ERRORS[err] || "Sign-in failed."; $("#banner").hidden = false; history.replaceState(null, "", location.pathname); }
  let me;
  try { me = await api("me"); } catch { $("#signin").hidden = false; return; }
  state.me = me;
  $("#who").hidden = false;
  $("#who-name").textContent = me.user.name || "Signed in";
  $("#who-avatar").src = me.user.avatar_url || "icon.svg";
  $("#app").hidden = false;
  renderGuilds();
  setupForms();
  if (!me.guilds.length) { $("#no-guilds").hidden = false; return; }
  const saved = localStorageGet("guild");
  selectGuild(me.guilds.find((g) => g.group_id === saved) || me.guilds[0]);
}

function localStorageGet(k) { try { return localStorage.getItem("evr-assets-" + k); } catch { return null; } }
function localStorageSet(k, v) { try { localStorage.setItem("evr-assets-" + k, v); } catch { /* private mode */ } }

function initials(name) { return (name || "?").split(/\s+/).map((w) => w[0]).join("").slice(0, 2).toUpperCase(); }

function renderGuilds() {
  const nav = $("#guilds");
  nav.replaceChildren(...state.me.guilds.map((g) => el("button", {
    class: "guild-pill", title: g.name, "aria-label": g.name, "data-id": g.group_id, onclick: () => selectGuild(g),
  }, g.icon_url ? el("img", { src: g.icon_url, alt: "" }) : initials(g.name))));
}

const WHY = { asset_manager: "You hold the Asset Manager role", owner: "You own this guild", auditor: "You are an auditor of this guild", global_operator: "Global operator" };

async function selectGuild(g) {
  state.guild = g;
  localStorageSet("guild", g.group_id);
  $$(".guild-pill").forEach((b) => b.setAttribute("aria-current", String(b.dataset.id === g.group_id)));
  $("#guild").hidden = false;
  $("#guild-name").textContent = g.name;
  $("#guild-why").textContent = WHY[g.why] || "";
  $("#guild-icon").src = g.icon_url || "icon.svg";
  await reload();
}

async function reload() {
  try {
    state.data = await api(`guilds/${state.guild.group_id}/assets`);
  } catch (e) { toast(e.message, true); return; }
  renderCosmetics();
  renderPoster();
  renderCatalog();
  if (state.tab === "index") loadIndex();
  loadStock();
}

// ---- all cosmetics (the game's stock catalogue) ----
const KIND_LABEL = { decal: "Decal", decalback: "Decal back", decalborder: "Decal border", pattern: "Pattern", tag: "Tag", heraldry: "Heraldry", tint: "Tint", emissive: "Emissive", emote: "Emote", booster: "Booster", bracer: "Bracer", chassis: "Chassis", banner: "Banner", medal: "Medal", title: "Title", pip: "PIP", goal: "Goal FX" };
const RARITY_ORDER = ["default", "common", "fine", "superb", "epic", "legendary", "mythic", "story"];

async function loadStock() {
  try { state.stock = await api(`guilds/${state.guild.group_id}/stock`); } catch (e) { state.stock = null; toast(e.message, true); return; }
  const kinds = [...new Set(state.stock.items.map((i) => i.kind))].sort();
  const keep = (sel, opts, label) => { const v = sel.value; sel.replaceChildren(el("option", { value: "", text: label }), ...opts.map(([k, t]) => el("option", { value: k, text: t }))); sel.value = opts.some(([k]) => k === v) ? v : ""; };
  keep($("#stock-kind"), kinds.map((k) => [k, KIND_LABEL[k] || k]), "All kinds");
  const rar = RARITY_ORDER.filter((r) => state.stock.items.some((i) => i.rarity === r));
  keep($("#stock-rarity"), rar.map((r) => [r, r[0].toUpperCase() + r.slice(1)]), "All rarities");
  renderStock();
}

function stockMatches() {
  const f = ($("#stock-filter").value || "").toLowerCase(), kind = $("#stock-kind").value, rar = $("#stock-rarity").value, giv = $("#stock-givable").checked;
  return state.stock.items.filter((i) => (!kind || i.kind === kind) && (!rar || i.rarity === rar) && (!giv || i.grantable) &&
    (!f || i.display_name.toLowerCase().includes(f) || i.name.includes(f)));
}

function stockCard(i) {
  const grants = (state.stock.grants && state.stock.grants[i.name]) || [];
  const target = { title: i.display_name, stock_name: i.name, guild_grants: grants, grants_url: `guilds/${state.guild.group_id}/stock/${encodeURIComponent(i.name)}/grants` };
  const art = el("div", { class: "art icon" }, i.icon ? el("img", { class: "main", src: `stock/icons/${i.icon}.png`, alt: i.display_name, loading: "lazy" }) : el("span", { class: "muted small", text: "no icon" }));
  return el("article", { class: "card asset stock-card" }, art, el("div", { class: "body" },
    el("div", { class: "title", text: i.display_name }),
    i.description ? el("div", { class: "desc", text: i.description }) : null,
    el("div", { class: "chips" }, el("span", { class: "chip", text: KIND_LABEL[i.kind] || i.kind }), el("span", { class: `chip rarity r-${i.rarity}`, text: i.rarity })),
    el("div", { class: "meta", text: i.name }),
    el("div", { class: "actions" }, i.grantable
      ? el("button", { class: "btn ghost small", text: `Owners (${grants.length})`, onclick: () => openOwners(target) })
      : el("span", { class: "muted small", text: i.why ? i.why[0].toUpperCase() + i.why.slice(1) : "" }))));
}

function renderStock(reset = true) {
  const box = $("#stock");
  if (!state.stock) return;
  if (!state.stock.available) { box.replaceChildren(el("div", { class: "empty-card", text: "The stock catalogue hasn't been exported on this server yet." })); $("#stock-more").hidden = true; return; }
  if (reset) state.stockShown = 120;
  const list = stockMatches();
  $("#stock-count").textContent = `${list.length} of ${state.stock.items.length}`;
  box.replaceChildren(...list.slice(0, state.stockShown).map(stockCard));
  if (!list.length) box.append(el("div", { class: "empty-card", text: "Nothing matches." }));
  $("#stock-more").hidden = list.length <= state.stockShown;
}

function showTab(tab) {
  state.tab = tab;
  $$(".tabs [role=tab]").forEach((b) => b.setAttribute("aria-selected", String(b.dataset.tab === tab)));
  $$(".tab").forEach((s) => (s.hidden = s.id !== "tab-" + tab));
  if (tab === "index") loadIndex();
}

// ---- cards ----
function fmtBytes(n) { return n > 1 << 20 ? (n / (1 << 20)).toFixed(1) + " MiB" : n > 1024 ? Math.round(n / 1024) + " KiB" : n + " B"; }
function rgbCss(c) { return `rgb(${c.map((v) => Math.round(v * 255)).join(",")})`; }

function assetCard(a, mode) {
  const item = a.item;
  const art = el("div", { class: "art" + (a.kind === "poster" ? " poster" : "") });
  if (item && item.colors && item.colors.length) {
    const stops = item.colors.map(rgbCss).join(", ");
    art.append(el("div", { class: "swatch", style: `background: linear-gradient(135deg, ${item.colors.length > 1 ? stops : stops + "," + stops})` }));
    art.append(el("img", { class: "thumb", src: a.preview_url, alt: "Thumbnail" }));
  } else {
    art.append(el("img", { class: "main", src: a.image_url || a.preview_url, alt: a.title, loading: "lazy" }));
    if (a.image_url && a.preview_url !== a.image_url) art.append(el("img", { class: "thumb", src: a.preview_url, alt: "Thumbnail" }));
  }
  const chips = el("div", { class: "chips" },
    item ? el("span", { class: "chip", text: item.kind }) : el("span", { class: "chip", text: a.kind }),
    item ? el("span", { class: `chip rarity r-${item.rarity}`, text: item.rarity }) : null,
    a.shared && mode === "own" ? el("span", { class: "chip shared", text: "shared" }) : null,
    item && item.everyone ? el("span", { class: "chip added", text: "everyone has it" }) : null,
    mode === "catalog" && a.added ? el("span", { class: "chip added", text: "added" }) : null,
  );
  const actions = el("div", { class: "actions" });
  if (mode === "own") {
    if (item && !item.everyone) actions.append(el("button", { class: "btn ghost small", text: `Owners (${a.guild_grants.length})`, onclick: () => openOwners(a) }));
    if (item) actions.append(el("button", { class: "btn ghost small", text: item.everyone ? "Only given players" : "Give everyone", onclick: () => toggleEveryone(a) }));
    actions.append(el("button", { class: "btn ghost small", text: a.shared ? "Unshare" : "Share", onclick: () => toggleShare(a) }));
    actions.append(el("button", { class: "btn danger small", text: "Delete", onclick: () => removeAsset(a) }));
  } else {
    if (item && a.added) actions.append(el("button", { class: "btn ghost small", text: `Owners (${a.guild_grants.length})`, onclick: () => openOwners(a) }));
    actions.append(a.added
      ? el("button", { class: "btn ghost small", text: "Remove", onclick: () => setAdded(a, false) })
      : el("button", { class: "btn primary small", text: "Add to guild", onclick: () => setAdded(a, true) }));
  }
  const conv = a.conversion ? Object.entries(a.conversion).filter(([k]) => !k.startsWith("thumbnail")).map(([k, v]) => `${k}: ${v}`).join(" · ") : "";
  return el("article", { class: "card asset" }, art, el("div", { class: "body" },
    el("div", { class: "title", text: a.title }),
    mode === "catalog" ? el("div", { class: "muted small", text: "from " + a.owner_guild }) : null,
    a.description ? el("div", { class: "desc", text: a.description }) : null,
    chips,
    item ? el("div", { class: "meta", text: item.internal_name }) : null,
    el("div", { class: "meta", text: [conv, fmtBytes(a.bytes)].filter(Boolean).join(" · ") }),
    actions));
}

function renderCosmetics() {
  const own = state.data.own.filter((a) => a.kind === "cosmetic");
  const added = state.data.catalog.filter((a) => a.kind === "cosmetic" && a.added);
  const box = $("#cosmetics");
  box.replaceChildren(...own.map((a) => assetCard(a, "own")), ...added.map((a) => assetCard(a, "catalog")));
  if (!own.length && !added.length) box.append(el("div", { class: "empty-card" }, "No cosmetics yet. ", el("button", { class: "btn primary small", text: "Make the first one", onclick: openCosmetic })));
}

function renderPoster() {
  const p = state.data.own.find((a) => a.kind === "poster") || state.data.catalog.find((a) => a.kind === "poster" && a.added);
  const frame = $("#poster-current");
  if (p) {
    frame.replaceChildren(el("img", { src: p.image_url || p.preview_url, alt: p.title }));
    $("#poster-meta").textContent = `${p.title}${p.own ? "" : " (from " + p.owner_guild + ")"} · ${p.conversion ? p.conversion.pc : ""} · updated ${new Date(p.updated_at).toLocaleString()}`;
  } else {
    frame.replaceChildren(el("span", { class: "muted", text: "Stock poster (no guild poster yet)" }));
    $("#poster-meta").textContent = "";
  }
}

function renderCatalog() {
  const f = ($("#catalog-filter").value || "").toLowerCase();
  const list = state.data.catalog.filter((a) => !f || a.title.toLowerCase().includes(f) || a.owner_guild.toLowerCase().includes(f));
  const box = $("#catalog");
  box.replaceChildren(...list.map((a) => assetCard(a, "catalog")));
  if (!list.length) box.append(el("div", { class: "empty-card", text: f ? "Nothing matches." : "No other guild has shared anything yet." }));
}

async function toggleShare(a) {
  try { await api(`guilds/${state.guild.group_id}/assets/${a.asset_id}/share`, { method: "POST", json: { shared: !a.shared } }); toast(a.shared ? "No longer shared" : "Shared with every guild"); await reload(); }
  catch (e) { toast(e.message, true); }
}
async function toggleEveryone(a) {
  const on = !a.item.everyone;
  try { await api(`guilds/${state.guild.group_id}/assets/${a.asset_id}/everyone`, { method: "POST", json: { everyone: on } }); toast(on ? `Everyone has "${a.title}" now` : "Only players you give it to have it"); await reload(); }
  catch (e) { toast(e.message, true); }
}
async function removeAsset(a) {
  if (!confirm(`Delete "${a.title}"? Players lose it at their next index refresh.`)) return;
  try { await api(`guilds/${state.guild.group_id}/assets/${a.asset_id}`, { method: "DELETE" }); toast("Deleted"); await reload(); }
  catch (e) { toast(e.message, true); }
}
async function setAdded(a, added) {
  try { await api(`guilds/${state.guild.group_id}/catalog/${a.asset_id}`, { method: "POST", json: { added } }); toast(added ? `Added "${a.title}" to ${state.guild.name}` : "Removed"); await reload(); }
  catch (e) { toast(e.message, true); }
}

// ---- index ----
const PART = { "4a4c32c49300b8a0": "descriptor", beac1969cb7b8861: "payload", e2efe7289d5985b8: "descriptor", "489bb35d53ca50e9": "payload", "857950dab19ceafb": "item spec" };
async function loadIndex() {
  try {
    const r = await api(`guilds/${state.guild.group_id}/index`);
    const idx = r.index;
    $("#index-summary").replaceChildren(
      el("div", { class: "stat " + (r.signature_ok ? "ok" : "bad") }, el("b", { text: r.signature_ok ? "Valid" : "INVALID" }), el("span", { text: "ATLAS signature" })),
      el("div", { class: "stat" }, el("b", { text: String(idx.serial) }), el("span", { text: "serial" })),
      el("div", { class: "stat" }, el("b", { text: String((idx.entries || []).length) }), el("span", { text: "entries" })),
      el("div", { class: "stat" }, el("b", { text: new Date(idx.expires * 1000).toLocaleString() }), el("span", { text: "expires" })),
      el("div", { class: "stat" }, el("b", { class: "mono", text: r.public_key.slice(0, 16) + "…" }), el("span", { text: "public key" })),
    );
    $("#index-table tbody").replaceChildren(...(idx.entries || []).map((e) => el("tr", {},
      el("td", { text: e.title }), el("td", { text: e.kind }), el("td", { text: e.platform || "all" }),
      el("td", { text: PART[e.type] || e.type }), el("td", { class: "mono", text: e.name }), el("td", { class: "num", text: fmtBytes(e.size) }))));
  } catch (e) { toast(e.message, true); }
}

// ---- forms ----
function setupForms() {
  $$(".tabs [role=tab]").forEach((b) => b.addEventListener("click", () => showTab(b.dataset.tab)));
  $("#logout").addEventListener("click", async () => { await fetch("auth/logout", { method: "POST" }); location.reload(); });
  $("#new-cosmetic").addEventListener("click", openCosmetic);
  $("#catalog-filter").addEventListener("input", renderCatalog);
  $("#stock-filter").addEventListener("input", debounce(() => renderStock(), 150));
  ["#stock-kind", "#stock-rarity", "#stock-givable"].forEach((s) => $(s).addEventListener("change", () => renderStock()));
  $("#stock-more").addEventListener("click", () => { state.stockShown += 120; renderStock(false); });
  $("#index-refresh").addEventListener("click", loadIndex);
  $$("dialog [data-close]").forEach((b) => b.addEventListener("click", () => b.closest("dialog").close()));
  for (const [drop, input, key] of [["#art-drop", "#art-file", "art"], ["#thumb-drop", "#thumb-file", "thumb"], ["#poster-drop", "#poster-file", "poster"]]) wireDrop($(drop), $(input), key);

  $("#kind-picker").replaceChildren(...state.me.kinds.map((k) => el("button", {
    type: "button", role: "radio", "aria-checked": String(k.kind === state.kind), "data-kind": k.kind, text: k.label, onclick: () => setKind(k.kind),
  })));
  $("#rarity-picker").replaceChildren(...state.me.rarities.map((r) => el("button", {
    type: "button", role: "radio", class: "r-" + r, "aria-checked": String(r === state.rarity), "data-r": r, text: r,
    onclick: () => { state.rarity = r; $$("#rarity-picker button").forEach((b) => b.setAttribute("aria-checked", String(b.dataset.r === r))); },
  })));
  $("#add-color").addEventListener("click", () => addColor("#4fd8e6"));
  for (const id of ["c-name", "c-desc"]) $("#" + id).addEventListener("input", updateCounts);
  $("#cosmetic-form").addEventListener("submit", submitCosmetic);
  $("#poster-form").addEventListener("submit", submitPoster);
  $("#owners-search").addEventListener("input", debounce(searchOwners, 300));
}

function updateCounts() {
  $$(".count").forEach((c) => { const i = $("#" + c.dataset.for); c.textContent = `${new TextEncoder().encode(i.value).length}/63`; });
}

function wireDrop(drop, input, key) {
  const set = (file) => {
    if (!file) return;
    if (file.type && file.type !== "image/png") { toast("Use a PNG file", true); return; }
    state.files[key] = file;
    const img = $(".drop-preview", drop);
    img.src = URL.createObjectURL(file);
    img.hidden = false;
    drop.classList.add("filled");
  };
  input.addEventListener("change", () => set(input.files[0]));
  drop.addEventListener("dragover", (e) => { e.preventDefault(); drop.classList.add("over"); });
  drop.addEventListener("dragleave", () => drop.classList.remove("over"));
  drop.addEventListener("drop", (e) => { e.preventDefault(); drop.classList.remove("over"); set(e.dataTransfer.files[0]); });
}

function clearDrop(key, drop) {
  delete state.files[key];
  const img = $(".drop-preview", drop);
  img.hidden = true; img.removeAttribute("src");
  drop.classList.remove("filled");
  $("input", drop).value = "";
}

function kindInfo() { return state.me.kinds.find((k) => k.kind === state.kind); }

function setKind(kind) {
  state.kind = kind;
  const k = kindInfo();
  $$("#kind-picker button").forEach((b) => b.setAttribute("aria-checked", String(b.dataset.kind === kind)));
  $("#art-block").hidden = !k.art;
  $("#colors-block").hidden = k.art;
  $("#thumb-hint").textContent = k.art ? "" : "(optional: drawn from the colours like the game's own)";
  $("#art-hint").textContent = k.art_hint ? `(${k.art_hint})` : "";
  $("#colors-legend").textContent = k.kind === "tint" ? "Primary and secondary colour" : `Gradient colours (${k.min_colors}-${k.max_colors})`;
  const colors = $("#colors");
  if (!k.art) {
    while (colors.children.length > k.max_colors) colors.lastChild.remove();
    const defaults = ["#4fd8e6", "#3a7bff", "#ff5d8f", "#ffb547"];
    while (colors.children.length < k.min_colors) addColor(defaults[colors.children.length % defaults.length]);
  }
  syncColorButtons();
}

function addColor(hex) {
  const k = kindInfo();
  if ($("#colors").children.length >= k.max_colors) return;
  const row = el("div", { class: "color" }, el("input", { type: "color", value: hex, "aria-label": "Colour" }),
    el("button", { type: "button", "aria-label": "Remove colour", text: "×", onclick: () => { row.remove(); syncColorButtons(); } }));
  $("#colors").append(row);
  syncColorButtons();
}
function syncColorButtons() {
  const k = kindInfo(), n = $("#colors").children.length;
  $("#add-color").hidden = k.art || n >= k.max_colors;
  $$("#colors .color button").forEach((b) => (b.hidden = n <= k.min_colors));
}

function openCosmetic() {
  $("#cosmetic-form").reset();
  clearDrop("art", $("#art-drop")); clearDrop("thumb", $("#thumb-drop"));
  $("#colors").replaceChildren();
  $("#cosmetic-error").hidden = true;
  setKind(state.kind);
  updateCounts();
  $("#cosmetic-dialog").showModal();
}

function hexToRgb(h) { return [1, 3, 5].map((i) => Math.round((parseInt(h.slice(i, i + 2), 16) / 255) * 1000) / 1000); }

function progress(form, frac) {
  const p = $(".progress", form);
  p.hidden = frac === null;
  if (frac !== null) $("div", p).style.width = Math.round(frac * 100) + "%";
}

async function submitCosmetic(e) {
  e.preventDefault();
  const form = $("#cosmetic-form"), btn = $("#cosmetic-submit"), err = $("#cosmetic-error");
  const k = kindInfo();
  err.hidden = true;
  if (k.art && !state.files.art) { err.textContent = "Add the item's PNG."; err.hidden = false; return; }
  if (k.art && !state.files.thumb) { err.textContent = "Add a thumbnail PNG."; err.hidden = false; return; }
  btn.disabled = true;
  try {
    const parts = [k.art ? "art" : null, state.files.thumb ? "thumb" : null].filter(Boolean);
    const shas = {};
    for (let i = 0; i < parts.length; i++) shas[parts[i]] = await upload(state.files[parts[i]], (f) => progress(form, (i + f) / (parts.length + 0.5)));
    progress(form, parts.length / (parts.length + 0.5));
    const body = {
      kind: state.kind, name: $("#c-name").value, description: $("#c-desc").value, rarity: state.rarity, shared: $("#c-shared").checked, everyone: $("#c-everyone").checked,
      image_sha256: shas.art || "", thumbnail_sha256: shas.thumb || "",
      colors: k.art ? [] : $$("#colors input").map((i) => hexToRgb(i.value)),
    };
    const a = await api(`guilds/${state.guild.group_id}/cosmetics`, { method: "POST", json: body });
    progress(form, 1);
    $("#cosmetic-dialog").close();
    toast(`"${a.title}" converted (${a.conversion.pc}) and signed into ${state.guild.name}'s index`);
    await reload();
  } catch (ex) { err.textContent = ex.message; err.hidden = false; }
  finally { btn.disabled = false; progress(form, null); }
}

async function submitPoster(e) {
  e.preventDefault();
  const form = $("#poster-form"), btn = $("button[type=submit]", form);
  if (!state.files.poster) { toast("Choose a PNG first", true); return; }
  btn.disabled = true;
  try {
    const sha = await upload(state.files.poster, (f) => progress(form, f * 0.8));
    const a = await api(`guilds/${state.guild.group_id}/poster`, { method: "POST", json: { image_sha256: sha, title: $("#poster-title").value, description: $("#poster-desc").value, shared: $("#poster-shared").checked } });
    progress(form, 1);
    toast(`Poster converted (${a.conversion.pc}) and signed`);
    form.reset(); clearDrop("poster", $("#poster-drop"));
    await reload();
  } catch (ex) { toast(ex.message, true); }
  finally { btn.disabled = false; progress(form, null); }
}

// ---- owners ----
function debounce(fn, ms) { let t; return (...a) => { clearTimeout(t); t = setTimeout(() => fn(...a), ms); }; }

function personRow(p, owned, asset) {
  return el("li", {}, el("img", { src: p.avatar_url || "icon.svg", alt: "" }), el("span", { class: "grow", text: p.name || p.discord_id }),
    p.user_id
      ? el("button", { class: "btn small " + (owned ? "danger" : "primary"), text: owned ? "Remove" : "Give", onclick: () => setOwner(asset, p, !owned) })
      : el("span", { class: "muted small", text: "no account" }));
}

function renderOwners() {
  const a = state.owners;
  $("#owners-item").textContent = a.title;
  $("#owners-list").replaceChildren(...(a.guild_grants.length ? a.guild_grants.map((g) => personRow({ user_id: g.user_id, discord_id: g.discord_id, name: g.name }, true, a)) : [el("li", { class: "muted", text: "Nobody yet." })]));
}

function openOwners(a) {
  state.owners = a;
  $("#owners-search").value = "";
  $("#owners-results").replaceChildren();
  renderOwners();
  $("#owners-dialog").showModal();
}

async function searchOwners() {
  const q = $("#owners-search").value.trim();
  if (!q) { $("#owners-results").replaceChildren(); return; }
  try {
    const r = await api(`guilds/${state.guild.group_id}/members?q=${encodeURIComponent(q)}`);
    const owned = new Set(state.owners.guild_grants.map((g) => g.user_id));
    $("#owners-results").replaceChildren(...(r.members.length ? r.members.map((m) => personRow(m, owned.has(m.user_id), state.owners)) : [el("li", { class: "muted", text: "No members match." })]));
  } catch (e) { toast(e.message, true); }
}

async function setOwner(a, p, owned) {
  try {
    const r = await api(a.grants_url || `guilds/${state.guild.group_id}/assets/${a.asset_id}/grants`, { method: "POST", json: { user_id: p.user_id, discord_id: p.discord_id, name: p.name, owned } });
    a.guild_grants = r.grants;
    if (a.stock_name && state.stock) { state.stock.grants = state.stock.grants || {}; state.stock.grants[a.stock_name] = r.grants; renderStock(false); }
    renderOwners();
    searchOwners();
    toast(owned ? `${p.name} now owns "${a.title}"` : `Removed from ${p.name}`);
    reload();
  } catch (e) { toast(e.message, true); }
}

boot();
