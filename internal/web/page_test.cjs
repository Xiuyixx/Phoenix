const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const vm = require("node:vm");
const { test } = require("node:test");

const source = fs.readFileSync(path.join(__dirname, "page.js"), "utf8");
// Load the actual pure functions without starting the DOM or polling timers.
function context(names, globals) {
  const code = names.map((name) => {
    const match = source.match(new RegExp("  function " + name + "\\([^]*?\\n  }"));
    assert.ok(match, name);
    return match[0];
  }).join("\n");
  const ctx = vm.createContext(globals || {});
  vm.runInContext(code, ctx);
  return ctx;
}

// Simulates a CPA v8 config write against the stored config: the PATCH
// deep-merges objects and replaces lists and scalars, then each deletion
// path is removed. Omitting a field or sending null removes nothing.
function applyConfigWrite(stored, patch, deletions) {
  const merge = (dst, src) => {
    for (const [key, value] of Object.entries(src)) {
      const both = (v) => v && typeof v === "object" && !Array.isArray(v);
      if (both(value) && both(dst[key])) merge(dst[key], value);
      else dst[key] = value;
    }
  };
  merge(stored, JSON.parse(JSON.stringify(patch)));
  for (const path of deletions || []) {
    let node = stored;
    for (const part of path.slice(0, -1)) node = node && node[part];
    if (node) delete node[path[path.length - 1]];
  }
}

test("a save counts as applied only by its own config token or a later one", () => {
  const ctx = context(["tokenApplied", "checkApplied"], { status: { config: { bark_url: "已设置" } } });
  const tokens = ["a1", "b2", "c3"];
  assert.equal(ctx.tokenApplied(tokens, "b2", "a1"), false);
  assert.equal(ctx.tokenApplied(tokens, "b2", "b2"), true);
  assert.equal(ctx.tokenApplied(tokens, "b2", "c3"), true);
  assert.equal(ctx.tokenApplied(tokens, "b2", ""), false);
  assert.equal(ctx.tokenApplied(tokens, "b2", undefined), false);
  // A token saved elsewhere, or a redacted value in the status, proves nothing.
  assert.equal(ctx.tokenApplied(tokens, "b2", "other"), false);
  assert.equal(ctx.tokenApplied(tokens, "zz", "c3"), false);

  const settled = [];
  ctx.savedTokens = tokens;
  const wait = (token) => {
    const w = { token, done: (v) => { settled.push([token, v]); ctx.applyWaits = ctx.applyWaits.filter((x) => x !== w); } };
    return w;
  };
  ctx.applyWaits = [wait("b2"), wait("c3")];
  ctx.status.config_applied_token = "b2";
  ctx.checkApplied();
  assert.deepEqual(settled, [["b2", true]]);
  assert.equal(ctx.applyWaits.length, 1);
  ctx.status.config_applied_token = "c3";
  ctx.checkApplied();
  assert.deepEqual(settled.at(-1), ["c3", true]);
  assert.equal(ctx.applyWaits.length, 0);
  assert.doesNotMatch(source, /function sameConfig|mcp_key_set/);
});

test("config tokens are 16 hexadecimal digits", () => {
  const ctx = context(["newConfigToken"], { crypto: require("node:crypto").webcrypto, Uint8Array });
  const a = ctx.newConfigToken(), b = ctx.newConfigToken();
  assert.match(a, /^[0-9a-f]{16}$/);
  assert.notEqual(a, b);
});

test("account names preserve trailing note lines and clearing removes the whole note", () => {
  const ctx = context(["accountNote"]);
  assert.equal(ctx.accountNote("old\r\nsecond\r\nthird", "new"), "new\nsecond\nthird");
  assert.equal(ctx.accountNote("old\nsecond", ""), "");
  assert.equal(ctx.accountNote("", "new"), "new");
});

test("drag targets use layout midpoints rather than animated rectangles", () => {
  const ctx = context(["accountDropIndex"]);
  const rows = [0, 100, 200].map((offsetTop) => ({
    offsetTop, offsetHeight: 80,
    getBoundingClientRect: () => { throw new Error("animated geometry must not be read"); },
  }));
  assert.equal(ctx.accountDropIndex(rows, 49, 10), 0);
  assert.equal(ctx.accountDropIndex(rows, 51, 10), 1);
  assert.equal(ctx.accountDropIndex(rows, 150, 10), 1);
  assert.equal(ctx.accountDropIndex(rows, 151, 10), 2);
  assert.equal(ctx.accountDropIndex(rows, 999, 10), 3);
});

test("queued inline weights merge changes and an empty field removes only its own override", async () => {
  const states = [], writes = [];
  const ctx = context(["saveAccountField", "accountFieldHost", "accountNote", "fmtWeight"], {
    rawConfig: {}, saveQueue: Promise.resolve(), history: null,
    saveHost: () => ({}), saveEntry: (_, input) => ({ input }),
    translate: (key) => key, setSaveState: (...args) => states.push(args),
    claimState: () => () => {}, showApplied: () => {},
    patchConfig: async (patch, deletions) => { writes.push([plain(patch), plain(deletions || [])]); applyConfigWrite(ctx.rawConfig, patch, deletions); return "token"; },
    loadConfig: async () => {}, renderAccounts: () => {},
  });
  const input = (value) => ({ value, parentNode: { firstChild: {} }, accountSaved: "", accountEdit: 1, accountDirty: true, validity: { badInput: false }, hasAttribute: () => false, getAttribute: () => "weight" });
  const a = input("2.5"), b = input("7");
  ctx.saveAccountField(a, { account: { name: "a" } });
  ctx.saveAccountField(b, { account: { name: "b" } });
  await ctx.saveQueue;
  assert.deepEqual(plain(ctx.rawConfig.account_weights), { a: 2.5, b: 7 });
  a.value = ""; a.accountEdit++;
  ctx.saveAccountField(a, { account: { name: "a" } });
  await ctx.saveQueue;
  assert.deepEqual(plain(ctx.rawConfig.account_weights), { b: 7 });
  // A set merges its one account key; clearing deletes that key, since a
  // deep-merging PATCH cannot remove it by omission or null.
  assert.deepEqual(writes[0], [{ account_weights: { a: 2.5 } }, []]);
  assert.deepEqual(writes[1], [{ account_weights: { b: 7 } }, []]);
  assert.deepEqual(writes[2], [{}, [["account_weights", "a"]]]);
  for (const bad of ["0", "-1", "Infinity", "NaN"]) {
    ctx.saveAccountField(input(bad), { account: { name: "a" } });
  }
  const invalidEmpty = input(""); invalidEmpty.validity.badInput = true;
  ctx.saveAccountField(invalidEmpty, { account: { name: "a" } });
  await ctx.saveQueue;
  assert.equal(writes.length, 3);
  assert.equal(states.length, 5);
});

test("an earlier account name save does not overwrite a newer unsaved edit", async () => {
  const ctx = context(["saveAccountField", "accountFieldHost", "accountNote", "fmtWeight"], {
    saveQueue: Promise.resolve(), history: null, saveHost: () => ({}), saveEntry: (_, input) => ({ input }),
    claimState: () => () => {}, translate: (key) => key, renderAccounts: () => {},
    saveAccountName: async () => {},
  });
  const input = { value: "first", parentNode: { firstChild: {} }, accountSaved: "old", accountEdit: 1, accountDirty: true, getAttribute: () => "name" };
  ctx.saveAccountField(input, { account: { name: "a", note: "old\nrest" } });
  input.value = "new unsaved draft"; input.accountEdit++;
  await ctx.saveQueue;
  assert.equal(input.value, "new unsaved draft");
  assert.equal(input.accountDirty, true);
  assert.equal(input.accountPending, 0);
});

// Minimal DOM doubles exercise the actual state aggregation and save queue.
function saveNode(tagName, attrs = {}) {
  return {
    tagName, id: attrs.id || "", name: attrs.name || "", children: [], attrs: { ...attrs },
    value: "", validity: { badInput: false }, accountSaved: "", accountEdit: 1, accountDirty: true,
    get textContent() { return (this.text || "") + this.children.map(n => n.textContent).join(""); },
    set textContent(value) { this.text = value; this.children = []; },
    getAttribute(name) { return this.attrs[name] ?? null; },
    hasAttribute(name) { return name in this.attrs; },
    setAttribute(name, value) { this.attrs[name] = value; },
    removeAttribute(name) { delete this.attrs[name]; },
    appendChild(node) { this.children.push(node); return node; },
    querySelector(selector) { return selector === ".save-state" ? this.children[0] : null; },
    closest() { return null; },
  };
}

const saveFunctions = ["saveHost", "saveControls", "saveItemKey", "saveEntry", "renderSaveState",
  "updateSaveEntry", "setSaveState", "claimState", "editSaveState"];
function stateContext(names = [], globals = {}) {
  return context([...saveFunctions, ...names], {
    saveSerial: 0,
    translate: (key, ...args) => {
      if (key === "save_field_failed") return "✕ " + args[0] + " save failed";
      if (key === "save_failure_reason") return ": " + args[0];
      if (key === "save_failed_compact") return "✕ Save failed";
      if (key === "save_more_failed") return " (" + args[0] + " more failed)";
      return key;
    },
    saveText: text => text,
    saveItemLabel: input => input.id === "account-order-state" ? "Order" : input.getAttribute("data-account-field") || input.name,
    el: (tag, attrs) => saveNode(tag.toUpperCase(), attrs),
    clear: node => { node.textContent = ""; },
    maskedNodes: text => [{ textContent: text }],
    ...globals,
  });
}

function accountSaveContext(fail) {
  const heading = saveNode("H2", { id: "account-order-state" });
  const section = { tagName: "SECTION", querySelector: selector => { assert.equal(selector, ".card-title"); return heading; } };
  const row = { account: { name: "a", note: "old" }, getAttribute: () => "a" };
  const ctx = stateContext(["saveAccountField", "accountFieldHost", "accountNote", "fmtWeight", "saveAccountOrder"], {
    fail, rawConfig: {}, saveQueue: Promise.resolve(), history: null, pendingOrder: null,
    $: () => heading, toast: () => {},
    showApplied: say => { say("waiting", "waiting"); say("saved", "applied"); },
    saveAccountName: async () => { if (ctx.fail === "name" || ctx.fail === "unauthorized") throw new Error(ctx.fail); },
    patchConfig: async (patch, deletions) => {
      const weightWrite = patch.account_weights || (deletions || []).some((p) => p[0] === "account_weights");
      if (ctx.fail === "weight" && weightWrite || ctx.fail === "order" && patch.account_order) throw new Error("failed");
      applyConfigWrite(ctx.rawConfig, patch, deletions);
      return "token";
    },
    loadConfig: async () => {}, sortAccounts: () => {}, renderAccounts: () => {},
  });
  const field = (kind, value) => {
    const input = saveNode("INPUT", { "data-account-field": kind });
    input.value = value;
    input.closest = selector => selector === ".account-setting" ? row : selector === ".settings-section" ? section : null;
    return input;
  };
  return { ctx, heading, row, field, name: field("name", "unsaved name"), weight: field("weight", "2.5") };
}

test("a failed name save stays in the heading after successful weight and order saves", async () => {
  const { ctx, heading, row, name, weight } = accountSaveContext("name");
  ctx.saveAccountField(name, row);
  ctx.saveAccountField(weight, row);
  ctx.saveAccountOrder(["a"]);
  await ctx.saveQueue;
  assert.equal(heading.children.length, 1);
  assert.equal(heading.children[0].getAttribute("data-state"), "failed");
  assert.match(heading.textContent, /name save failed/);
  assert.equal(name.getAttribute("aria-invalid"), "true");
  assert.equal(weight.hasAttribute("aria-invalid"), false);
  assert.equal(name.value, "unsaved name");
  assert.equal(name.accountDirty, true);
  assert.equal(name.accountPending, 0);
  assert.equal(weight.accountDirty, false);
  ctx.fail = null;
  ctx.saveAccountField(name, row);
  await ctx.saveQueue;
  assert.equal(name.hasAttribute("aria-invalid"), false);
  assert.equal(heading.children[0].getAttribute("data-state"), "saved");
  assert.doesNotMatch(heading.textContent, /failed/);
});

test("weight and order failures survive a successful name save", async () => {
  for (const fail of ["weight", "order"]) {
    const { ctx, heading, row, name, weight } = accountSaveContext(fail);
    if (fail === "weight") ctx.saveAccountField(weight, row);
    else ctx.saveAccountOrder(["a"]);
    ctx.saveAccountField(name, row);
    await ctx.saveQueue;
    assert.equal(heading.children[0].getAttribute("data-state"), "failed");
    assert.match(heading.textContent, fail === "weight" ? /weight save failed/ : /Order save failed/);
    if (fail === "weight") {
      assert.equal(weight.getAttribute("aria-invalid"), "true");
      assert.equal(weight.value, "2.5");
      assert.equal(weight.accountDirty, true);
    }
  }
});

test("reverting a failed account field to its saved value still retries and clears the failure", async () => {
  const { ctx, heading, row, weight } = accountSaveContext("weight");
  ctx.saveAccountField(weight, row);
  await ctx.saveQueue;
  assert.equal(weight.getAttribute("aria-invalid"), "true");
  ctx.fail = null;
  weight.value = weight.accountSaved;
  ctx.saveAccountField(weight, row);
  await ctx.saveQueue;
  assert.equal(weight.hasAttribute("aria-invalid"), false);
  assert.equal(heading.children[0].getAttribute("data-state"), "saved");
  assert.equal(ctx.rawConfig.account_weights, undefined);
});

test("multiple failures show the latest reason and count, with every failed control marked", async () => {
  const { ctx, heading, row, name, weight } = accountSaveContext("unauthorized");
  ctx.saveAccountField(name, row);
  await ctx.saveQueue;
  weight.value = "0";
  ctx.saveAccountField(weight, row);
  assert.match(heading.textContent, /weight save failed: weight_invalid \(1 more failed\)/);
  assert.equal(name.getAttribute("aria-invalid"), "true");
  assert.equal(weight.getAttribute("aria-invalid"), "true");
  ctx.editSaveState(heading, name);
  assert.match(heading.textContent, /1 more failed/);
  ctx.fail = null;
  ctx.saveAccountField(name, row);
  await ctx.saveQueue;
  assert.equal(name.hasAttribute("aria-invalid"), false);
  assert.equal(weight.getAttribute("aria-invalid"), "true");
  assert.doesNotMatch(heading.textContent, /more failed/);
  weight.value = "3";
  ctx.saveAccountField(weight, row);
  await ctx.saveQueue;
  assert.equal(weight.hasAttribute("aria-invalid"), false);
  assert.equal(heading.children[0].getAttribute("data-state"), "saved");
});

test("all settings resolve to section headings or their own advanced legends", () => {
  const ctx = stateContext();
  for (const advanced of [false, true]) {
    for (const name of ["bark_url", "ignition.start_hour", "providers.codex.monitor", "remember_chart_filters", "mcp_enabled"]) {
      const heading = saveNode(advanced ? "LEGEND" : "H2");
      const group = { tagName: advanced ? "FIELDSET" : "SECTION", querySelector: selector => {
        assert.equal(selector, advanced ? "legend" : ".card-title"); return heading;
      } };
      const input = saveNode("INPUT", { name });
      input.closest = selector => selector === (advanced ? "fieldset" : ".settings-section") ? group : null;
      assert.equal(ctx.saveHost(input), heading);
      ctx.setSaveState(heading, "failed", "reason", input);
      assert.equal(heading.children.length, 1);
      assert.equal(heading.children[0].attrs.class, "save-state");
      assert.equal(input.children.length, 0);
      assert.equal(input.getAttribute("aria-invalid"), "true");
    }
  }
  const html = fs.readFileSync(path.join(__dirname, "page.html"), "utf8");
  assert.match(html, /<form id="settings">\s*<section[^>]+>\s*<h2[^>]+id="account-order-state"/);
  assert.doesNotMatch(html, /data-save-in/);
});

test("ordinary settings keep A's failure through B's save and reject stale replies after editing", () => {
  const ctx = stateContext(), heading = saveNode("H2");
  const a = saveNode("INPUT", { name: "a" }), b = saveNode("INPUT", { name: "b" });
  const sayA = ctx.claimState(heading, a);
  sayA("failed", "A failed");
  const sayB = ctx.claimState(heading, b);
  sayB("saved", "B saved");
  assert.match(heading.textContent, /a save failed: A failed/);
  assert.equal(a.getAttribute("aria-invalid"), "true");
  ctx.editSaveState(heading, a);
  assert.equal(sayA("saved", "late reply"), false);
  assert.match(heading.textContent, /A failed/);
  const retry = ctx.claimState(heading, a);
  assert.match(heading.textContent, /A failed/);
  retry("waiting", "saved, waiting");
  assert.equal(a.hasAttribute("aria-invalid"), false);
  retry("saved", "applied");
  assert.equal(heading.textContent, "applied");
});

test("an older confirmation cannot replace a more recent save's progress", () => {
  const ctx = stateContext(), heading = saveNode("H2");
  const a = saveNode("INPUT", { name: "a" }), b = saveNode("INPUT", { name: "b" });
  const sayA = ctx.claimState(heading, a), sayB = ctx.claimState(heading, b);
  sayB("waiting", "B waiting");
  sayA("saved", "A applied");
  assert.equal(heading.textContent, "B waiting");
});

test("account cards keep only identity in the heading and place actions after the footer plan", () => {
  const cards = saveNode("DIV");
  const element = (tag, attrs = {}, children = []) => {
    const node = saveNode(tag.toUpperCase(), attrs);
    if (attrs.text) node.textContent = attrs.text;
    children.filter(Boolean).forEach(child => node.appendChild(child));
    return node;
  };
  const ctx = context(["renderAccounts", "hiddenGroups", "groupHidden", "accountUnread", "agyQuotaHint"], {
    accountDrag: null, accountsBehind: false, SENSITIVE: "account-sensitive",
    status: { accounts: [
      { name: "a", provider: "codex", title: "GPT#first", email: "first@example.com", plan: "Pro", groups: [] },
      { name: "b", provider: "codex", title: "GPT#second", email: "second@example.com", groups: [] },
    ] },
    rawConfig: {}, masked: false, renderAccountSettings: () => {}, accountWeight: () => 2, providerList: () => [], providerTitle: id => id,
    fmtWeight: String, parseTime: () => null, $: () => cards,
    clear: node => { node.textContent = ""; }, el: element,
    translate: (key, value) => value === undefined ? key : key + ": " + value,
    maskedNodes: text => [element("span", { class: "account-sensitive", text })],
    snapshotButton: label => element("button", { class: "snapshot no-snapshot", "aria-label": label }),
  });
  ctx.renderAccounts();
  assert.equal(cards.children.length, 2);
  cards.children.forEach((card, i) => {
    const heading = card.children[0], footer = card.children.at(-1);
    assert.equal(heading.children.length, 2);
    assert.ok(heading.children.every(node => node.tagName === "SPAN"));
    assert.match(heading.children[0].attrs.class, /type-badge/);
    assert.match(heading.children[1].attrs.class, /account-email account-sensitive/);
    assert.match(heading.children[0].children.at(-1).attrs.class, /account-weight/);
    assert.equal(footer.attrs.class, "account-head cell-note");
    assert.equal(footer.children[0].textContent, i ? "" : "plan: Pro");
    assert.equal(footer.children[1].textContent, "refresh");
    assert.equal(footer.children[2].attrs["aria-label"], "snapshot_card");
    footer.children.slice(1).forEach(button => {
      assert.equal(button.tagName, "BUTTON");
      assert.match(button.attrs.class, /no-snapshot/);
    });
  });
  assert.match(source, /copy.querySelectorAll\("\.no-snapshot,/);
});

function settingsSaveContext(radio = false) {
  const a = saveNode("INPUT", { name: radio ? "recovery_notify.five_hour" : "ignition.start_hour" });
  const b = saveNode("INPUT", { name: radio ? "recovery_notify.five_hour" : "ignition.end_hour" });
  const inputs = [a, b], applied = [], refilled = [];
  inputs.forEach((input, i) => { input.type = "number"; input.value = String(i ? 22 : 7); input.checkValidity = () => true; });
  if (radio) inputs.forEach((input, i) => {
    input.type = "radio"; input.value = i ? "all" : "off"; input.checked = !i;
    input.closest = selector => selector === ".thresholds, .mode-switch" ? { querySelectorAll: () => inputs } : null;
  });
  const ctx = context(["saveField", "captureIntent", "buildPatch", "refillSaved", "noteEdit", "inputTop", "topKey", "setPath", "saveControls"], {
    $: () => ({ elements: inputs }), THRESHOLDS: [], saveQueue: Promise.resolve(),
    rawConfig: { ignition: {} }, status: { config: {} },
    saveHost: () => ({}), claimState: () => () => true,
    patchConfig: async (patch, deletions) => { applyConfigWrite(ctx.rawConfig, patch, deletions); return "token"; },
    loadConfig: async () => {},
    showApplied: () => new Promise(resolve => applied.push(resolve)),
    fillSettings: keys => refilled.push(plain(keys)), renderIgnitionOff: () => {},
  });
  const edit = (input, value) => { input.value = value; input.settingsDirty = true; ctx.noteEdit(input); };
  return { ctx, a, b, applied, refilled, edit };
}

test("consecutive saves within one top-level key clear both submitted drafts independently", async () => {
  const { ctx, a, b, applied, refilled, edit } = settingsSaveContext();
  edit(a, "8"); ctx.saveField({ target: a });
  edit(b, "23"); ctx.saveField({ target: b });
  await ctx.saveQueue;
  assert.equal(applied.length, 2);
  applied[0](true); await Promise.resolve();
  assert.equal(a.settingsDirty, false);
  assert.equal(b.settingsDirty, true);
  applied[1](true); await Promise.resolve();
  assert.equal(a.settingsDirty, false);
  assert.equal(b.settingsDirty, false);
  assert.equal(refilled.length, 2);
});

test("confirmation preserves newer drafts and independently failed controls of the same key", async () => {
  const { ctx, a, b, applied, edit } = settingsSaveContext();
  edit(a, "8"); ctx.saveField({ target: a });
  edit(b, "23"); ctx.saveField({ target: b });
  await ctx.saveQueue;
  edit(a, "9");
  applied[0](true); applied[1](true); await Promise.resolve();
  assert.equal(a.settingsDirty, true);
  assert.equal(a.value, "9");
  assert.equal(b.settingsDirty, false);
  b.settingsDirty = true;
  b.setAttribute("aria-invalid", "true");
  edit(a, "10"); ctx.saveField({ target: a });
  await ctx.saveQueue;
  applied[2](true); await Promise.resolve();
  assert.equal(a.settingsDirty, false);
  assert.equal(b.settingsDirty, true);
  assert.equal(b.getAttribute("aria-invalid"), "true");
});

test("a radio selection owns the generations and submitted state of the whole group", async () => {
  const { ctx, a, b, applied } = settingsSaveContext(true);
  a.settingsDirty = true; ctx.noteEdit(a); ctx.saveField({ target: a });
  a.checked = false; b.checked = true;
  b.settingsDirty = true; ctx.noteEdit(b); ctx.saveField({ target: b });
  await ctx.saveQueue;
  applied[0](true); await Promise.resolve();
  assert.equal(a.settingsDirty, true);
  assert.equal(b.settingsDirty, true);
  applied[1](true); await Promise.resolve();
  assert.equal(a.settingsDirty, false);
  assert.equal(b.settingsDirty, false);
  assert.equal(a.checked, false);
  assert.equal(b.checked, true);
});

test("fields skipped by patch construction keep their drafts after confirmation", () => {
  const { ctx, a, b, edit } = settingsSaveContext();
  edit(a, ""); edit(b, "23");
  const intent = ctx.captureIntent(["ignition"]);
  ctx.buildPatch("ignition", intent);
  assert.equal(intent.submitted.includes(a), false);
  ctx.refillSaved(intent);
  assert.equal(a.settingsDirty, true);
  assert.equal(b.settingsDirty, false);
});

test("recreated account inputs inherit drafts and failures and receive later save results", async () => {
  const { ctx, heading, row, field, name } = accountSaveContext("name");
  ctx.saveAccountField(name, row); await ctx.saveQueue;
  const replacement = field("name", "server value");
  ctx.saveEntry(heading, replacement);
  const entry = heading.saveEntries.get("a:name");
  assert.equal(entry.input, replacement);
  assert.equal(entry.controls[0], replacement);
  assert.equal(replacement.value, "unsaved name");
  assert.equal(replacement.getAttribute("aria-invalid"), "true");
  ctx.saveAccountField(replacement, row); await ctx.saveQueue;
  assert.equal(replacement.getAttribute("aria-invalid"), "true");
  ctx.fail = null;
  ctx.saveAccountField(replacement, row); await ctx.saveQueue;
  assert.equal(replacement.hasAttribute("aria-invalid"), false);
  assert.equal(replacement.accountDirty, false);
});

test("pending account saves settle against the current binding after the row is recreated", async () => {
  const { ctx, heading, row, field, name } = accountSaveContext();
  let finish;
  ctx.saveAccountName = () => new Promise(resolve => { finish = resolve; });
  ctx.saveAccountField(name, row);
  await Promise.resolve();
  const replacement = field("name", "server value");
  ctx.saveEntry(heading, replacement);
  assert.equal(replacement.accountPending, 1);
  finish(); await ctx.saveQueue;
  assert.equal(replacement.value, "unsaved name");
  assert.equal(replacement.accountPending, 0);
  assert.equal(replacement.accountDirty, false);
});

test("failed states separate the compact summary, field summary, reason and count", () => {
  const ctx = stateContext(), heading = saveNode("H2");
  ctx.setSaveState(heading, "failed", "first reason", saveNode("INPUT", { name: "first" }));
  ctx.setSaveState(heading, "failed", "second reason", saveNode("INPUT", { name: "long field name" }));
  const parts = Object.fromEntries(heading.children[0].children.map(n => [n.attrs["data-save-part"], n.textContent]));
  assert.equal(parts.compact, "✕ Save failed: second reason");
  assert.equal(parts.summary, "✕ long field name save failed");
  assert.equal(parts.reason, ": second reason");
  assert.equal(parts.count, " (1 more failed)");
  const css = fs.readFileSync(path.join(__dirname, "page.css"), "utf8");
  assert.match(css, /@media \(max-width: 640px\)/);
  assert.match(css, /\.save-state\[data-state="failed"\] > \[data-save-part="summary"\], \.save-state > \[data-save-part="reason"\] { display: none; }/);
});

test("saved messages and dynamic failure reasons follow language changes", () => {
  const code = source.slice(source.indexOf("  var I18N ="), source.indexOf("\n  function translate("));
  assert.match(code, /save_field_failed/);
  const globals = vm.createContext({});
  vm.runInContext(code, globals);
  globals.translate = (key, value) => globals.I18N.en[key].replace("{0}", value);
  const ctx = context(["saveText"], globals);
  assert.equal(ctx.saveText(globals.I18N.zh.save_applied), globals.I18N.en.save_applied);
  assert.equal(ctx.saveText(globals.I18N.zh.weight_invalid), globals.I18N.en.weight_invalid);
  assert.equal(ctx.saveText(globals.I18N.zh.mcp_error.replace("{0}", "bind failed")), globals.I18N.en.mcp_error.replace("{0}", "bind failed"));
  assert.equal(ctx.saveText("HTTP 500 upstream error"), "HTTP 500 upstream error");
});

const HOUR = 3600, DAY = 86400, WEEK = 7 * DAY;
function pace() { return context(["paceSegments", "paceAt", "pooledPace"], { RESET_DRIFT: 60 }); }
// Arrays from the VM context have another prototype.
const plain = (value) => JSON.parse(JSON.stringify(value));

test("an early reset cuts the even pace where the new reset appears", () => {
  const ctx = pace();
  const t0 = 1000 * DAY, x1 = t0 + 5 * DAY, early = t0 + 3 * DAY, x2 = early + WEEK;
  const segs = ctx.paceSegments([[t0 - 3 * DAY, x1], [early, x2]], WEEK, x2, early + DAY);
  assert.equal(segs.length, 2);
  // The old line starts where its window began and stops at the early reset
  // at the share an even pace leaves there, not at 0%.
  assert.deepEqual(plain(segs[0]), [x1 - WEEK, early, x1, false]);
  assert.ok(Math.abs(ctx.paceAt(segs, WEEK, early - 1) - 100 * 2 / 7) < 0.01);
  // From the early reset on, the new window runs from 100% over a full week.
  assert.ok(Math.abs(ctx.paceAt(segs, WEEK, early) - 100) < 1e-9);
  assert.ok(Math.abs(ctx.paceAt(segs, WEEK, early + DAY) - 100 * 6 / 7) < 1e-9);
  assert.equal(ctx.paceAt(segs, WEEK, x2 + 1), null);
});

test("reset times that drift by seconds keep one continuous line", () => {
  const ctx = pace();
  const x = 2000 * DAY, t0 = x - 4 * HOUR, t1 = x - 3 * HOUR;
  const segs = ctx.paceSegments([[t0, x], [t1, x + 2]], 5 * HOUR, x + 30, t1 + 600);
  // The status reset within RESET_DRIFT of the history adds no segment.
  assert.equal(segs.length, 2);
  const before = ctx.paceAt(segs, 5 * HOUR, t1 - 1e-6), after = ctx.paceAt(segs, 5 * HOUR, t1);
  assert.ok(Math.abs(before - after) < 0.05, before + " " + after);
  assert.ok(Math.abs(after - 60) < 0.05);
});

test("no even pace while the reset is unknown, and a new status reset applies from now", () => {
  const ctx = pace();
  const L = 5 * HOUR, x = 3000 * DAY, now = x + 2 * HOUR;
  const segs = ctx.paceSegments([[x - 4 * HOUR, x], [x - HOUR, 0]], L, x + 4 * HOUR, now);
  assert.equal(ctx.paceAt(segs, L, x - 2 * HOUR) > 0, true);
  assert.equal(ctx.paceAt(segs, L, x - 30 * 60), null);
  // From the moment the reset is unknown, not only after it.
  assert.equal(ctx.paceAt(segs, L, x - HOUR), null);
  assert.ok(ctx.paceAt(segs, L, x - HOUR - 1) > 0);
  assert.equal(ctx.paceAt(segs, L, now - 60), null);
  assert.ok(Math.abs(ctx.paceAt(segs, L, now) - 40) < 1e-9);
  assert.ok(Math.abs(ctx.paceAt(segs, L, x + 3 * HOUR) - 20) < 1e-9);
  assert.deepEqual(plain(ctx.paceSegments([], L, 0, now)), []);
  assert.deepEqual(plain(ctx.paceSegments(undefined, L, null, now)), []);
  assert.deepEqual(plain(ctx.paceSegments([[now - HOUR, now + HOUR]], 0, null, now)), []);
});

test("a total has an even pace only while every account has one", () => {
  const ctx = pace();
  const L = WEEK, now = 4000 * DAY;
  const a = { weight: 1, segments: ctx.paceSegments([[now - 2 * DAY, now + 5 * DAY]], L, null, now) };
  const b = { weight: 3, segments: ctx.paceSegments([[now - DAY, now + 6 * DAY]], L, null, now) };
  assert.ok(Math.abs(ctx.pooledPace([a, b], L, now) - (100 * 5 / 7 + 3 * 100 * 6 / 7) / 4) < 1e-9);
  // Before b's line starts, the total is left empty rather than a's alone.
  assert.equal(ctx.pooledPace([a, b], L, now - 1.5 * DAY), null);
  assert.equal(ctx.pooledPace([], L, now), null);
});

test("normal saves use the backend URL defaults and generate a key when enabling MCP", () => {
  let inputs = [];
  const ctx = context(["topKey", "setPath", "buildPatch", "mcpKey"], {
    rawConfig: {}, status: { config: {} },
    $: () => ({ elements: inputs }),
    newMcpKey: () => "phxmcp_generated",
  });
  function patch(name, value, type) {
    inputs = [{ name, value, type: type || "text", checked: value, getAttribute: () => null }];
    return JSON.parse(JSON.stringify(ctx.buildPatch(name)));
  }
  assert.deepEqual(patch("cpa_base_url", " http://127.0.0.1:8317/// "), { cpa_base_url: "http://127.0.0.1:8317" });
  assert.deepEqual(patch("cpa_base_url", ""), { cpa_base_url: "http://127.0.0.1:8317" });
  assert.deepEqual(patch("mcp_listen", ""), { mcp_listen: "127.0.0.1:8318" });
  assert.deepEqual(patch("bark_url", "https://api.day.app/test/"), { bark_url: "https://api.day.app/test" });
  ctx.rawConfig.mcp_key = "  ";
  assert.deepEqual(patch("mcp_enabled", true, "checkbox"), { mcp_enabled: true, mcp_key: "phxmcp_generated" });
});

test("reset reminder hours accept commas and spaces and save sorted without duplicates", () => {
  const ctx = context(["parseHours", "parseValue", "formatValue"], {
    REMINDER_HOURS: { five_hour: { min: 0.5, max: 4.5, invalid: "hours_invalid_5h" }, seven_day: { min: 1, max: 167, invalid: "hours_invalid_7d" } },
    REMINDER_HOURS_MAX: 3,
    translate: (key) => key,
  });
  const parse = (text, name) => plain(ctx.parseValue("hours", text, "reset_reminder_hours." + name));
  const fails = (text, name, key) => assert.throws(() => ctx.parseValue("hours", text, "reset_reminder_hours." + name), { message: key });
  assert.deepEqual(parse("10, 24", "seven_day"), [24, 10]);
  assert.deepEqual(parse(" 1，0.5 2 ", "five_hour"), [2, 1, 0.5]);
  assert.deepEqual(parse("24,24, 24.0", "seven_day"), [24]);
  assert.deepEqual(parse("4.5,.5", "five_hour"), [4.5, 0.5]);
  fails("", "five_hour", "hours_empty");
  fails(" , ，", "seven_day", "hours_empty");
  fails("5", "five_hour", "hours_invalid_5h");
  fails("0.4", "five_hour", "hours_invalid_5h");
  fails("168", "seven_day", "hours_invalid_7d");
  fails("1h", "seven_day", "hours_invalid_7d");
  fails("-2", "seven_day", "hours_invalid_7d");
  fails("1e2", "seven_day", "hours_invalid_7d");
  fails("1, 2, 3, 4", "seven_day", "hours_too_many");
  assert.equal(ctx.formatValue("hours", [24, 10]), "24, 10");
  assert.equal(ctx.formatValue("hours", undefined), "");
});

test("reset reminder hours save both windows, keeping the effective value of one that does not parse", () => {
  let inputs = [];
  const ctx = context(["topKey", "setPath", "getPath", "buildPatch", "parseHours", "parseValue"], {
    rawConfig: {}, status: { config: { reset_reminder_hours: { five_hour: [1], seven_day: [24] } } },
    $: () => ({ elements: inputs }),
    REMINDER_HOURS: { five_hour: { min: 0.5, max: 4.5, invalid: "hours_invalid_5h" }, seven_day: { min: 1, max: 167, invalid: "hours_invalid_7d" } },
    REMINDER_HOURS_MAX: 3,
    translate: (key) => key,
  });
  const field = (name, value) => ({ name: "reset_reminder_hours." + name, value, type: "text", getAttribute: (a) => a === "data-format" ? "hours" : null });
  inputs = [field("five_hour", "1"), field("seven_day", "10 24")];
  assert.deepEqual(plain(ctx.buildPatch("reset_reminder_hours")), { reset_reminder_hours: { five_hour: [1], seven_day: [24, 10] } });
  inputs = [field("five_hour", "x"), field("seven_day", "48")];
  assert.deepEqual(plain(ctx.buildPatch("reset_reminder_hours")), { reset_reminder_hours: { five_hour: [1], seven_day: [48] } });
  ctx.rawConfig.reset_reminder_hours = { five_hour: [2], seven_day: [24] };
  assert.deepEqual(plain(ctx.buildPatch("reset_reminder_hours")), { reset_reminder_hours: { five_hour: [2], seven_day: [48] } });
});

test("threshold validation accepts equal levels and rejects reversed levels", () => {
  const elements = {};
  const ctx = context(["thresholdsInOrder"], {
    THRESHOLDS: ["notice_threshold", "low_threshold", "critical_threshold"],
    $: () => ({ elements }),
  });
  function valid(values) {
    ctx.THRESHOLDS.forEach((name, i) => { elements[name] = { value: String(values[i]) }; });
    return ctx.thresholdsInOrder();
  }
  assert.equal(valid([20, 20, 10]), true);
  assert.equal(valid([0, 0, 0]), true);
  assert.equal(valid([10, 20, 10]), false);
});

test("five color levels use raw percentages before display rounding", () => {
  const ctx = context(["quotaThresholds", "quotaLevel"], { LEVEL_EPSILON: 1e-6, status: { config: { notice_threshold: 50, low_threshold: 20 } } });
  assert.equal(ctx.quotaLevel(100), "full");
  assert.equal(ctx.quotaLevel(99.6), "high");
  assert.equal(ctx.quotaLevel(50), "medium");
  assert.equal(ctx.quotaLevel(20), "low");
  assert.equal(ctx.quotaLevel(0), "empty");
});

test("window translations have no duplicate definitions", () => {
  assert.equal((source.match(/window_5h:/g) || []).length, 2);
  assert.equal((source.match(/window_7d:/g) || []).length, 2);
  assert.match(source, /window_5h: "5-hour window"/);
});

test("a queued save keeps the value the user chose, whatever the field shows later", () => {
  const input = { name: "mcp_enabled", value: "on", type: "checkbox", checked: false, getAttribute: () => null };
  const ctx = context(["topKey", "setPath", "buildPatch", "mcpKey"], {
    rawConfig: { mcp_key: "phxmcp_x" }, status: { config: {} },
    $: () => ({ elements: [input] }),
    newMcpKey: () => "phxmcp_generated",
  });
  // The user turned MCP off; a late confirmation of an earlier save then
  // refilled the switch as on.
  const intent = { inputs: [input], states: [{ value: "on", checked: false }] };
  input.checked = true;
  assert.deepEqual(plain(ctx.buildPatch("mcp_enabled", intent)), { mcp_enabled: false });
  assert.deepEqual(plain(ctx.buildPatch("mcp_enabled")), { mcp_enabled: true });
});

test("the confirmation deadline ends a wait even when no status arrives", async () => {
  const ctx = context(["tokenApplied", "whenApplied", "checkApplied"], {
    APPLY_TIMEOUT: 40, setTimeout, clearTimeout, Promise,
    savedTokens: ["a1", "b2"], applyWaits: [], status: { config_applied_token: "old" },
    // The status requests hang: nothing calls checkApplied.
    pollApplied: () => {},
  });
  const started = Date.now();
  assert.equal(await ctx.whenApplied("a1"), false);
  assert.ok(Date.now() - started < 1000);
  assert.equal(ctx.applyWaits.length, 0);
  // The token reported after the deadline settles nothing.
  ctx.status.config_applied_token = "a1";
  ctx.checkApplied();
  assert.equal(ctx.applyWaits.length, 0);

  ctx.status.config_applied_token = "old";
  const pending = ctx.whenApplied("b2");
  assert.equal(ctx.applyWaits.length, 1);
  ctx.status.config_applied_token = "b2";
  ctx.checkApplied();
  assert.equal(await pending, true);
  assert.equal(ctx.applyWaits.length, 0);
  assert.equal(await ctx.whenApplied("a1"), true);
});

test("a current window whose reset became unknown ends the even pace now", () => {
  const ctx = pace();
  const L = WEEK, now = 5000 * DAY, x = now + 3 * DAY;
  const history = [[now - 2 * DAY, x]];
  // Reset unknown in the status: the line stops now, including the future.
  let segs = ctx.paceSegments(history, L, 0, now);
  assert.ok(ctx.paceAt(segs, L, now - 1) > 0);
  assert.equal(ctx.paceAt(segs, L, now), null);
  assert.equal(ctx.paceAt(segs, L, now + HOUR), null);
  assert.equal(ctx.paceAt(segs, L, x - 1), null);
  // Without the window in the status, the history holds.
  segs = ctx.paceSegments(history, L, null, now);
  assert.ok(ctx.paceAt(segs, L, now + HOUR) > 0);
  segs = ctx.paceSegments(history, L, undefined, now);
  assert.ok(ctx.paceAt(segs, L, now + HOUR) > 0);
  // Already unknown in the history: nothing more to add.
  assert.deepEqual(plain(ctx.paceSegments([[now - DAY, 0]], L, 0, now)), []);
  // A total breaks with the account whose reset became unknown.
  const a = { weight: 1, segments: ctx.paceSegments(history, L, 0, now) };
  const b = { weight: 1, segments: ctx.paceSegments([[now - DAY, now + 6 * DAY]], L, now + 6 * DAY, now) };
  assert.ok(ctx.pooledPace([a, b], L, now - 1) > 0);
  assert.equal(ctx.pooledPace([a, b], L, now), null);
  assert.equal(ctx.pooledPace([a, b], L, now + HOUR), null);
});

// ---- 第三方重置与账号实测 ----

const resetObservations = ["resetFits", "attachObservations", "groupHidden", "hiddenGroups", "loadObservations"];

function resetContext() {
  const ctx = context([...resetObservations, "resetRows", "resetOrder", "resetTime", "resetStamp", "parseTime", "offsetSeconds", "shifted", "fmtDateTime", "fmtCountdown", "translate", "nextResetPage", "loadResetPage"], {
    lang: "zh", status: { utc_offset_seconds: 8 * 3600 }, pad: n => String(n).padStart(2, "0"), updateResets() {},
    masked: false, accountAlias: i => "#" + (i + 1), observations: { items: [] }, historyGen: 0,
  });
  vm.runInContext(pageVar("I18N"), ctx);
  return ctx;
}

test("重置排期按时间置顶，窗口结束后仍等站点确认，历史按时间倒序", () => {
  const ctx = resetContext();
  const start = "2026-12-31T08:00:00Z", end = "2027-01-01T08:00:00Z";
  const feed = { source: "codex", pages: [{ items: [
    { id: "old", state: "completed", start: "2025-12-31T08:00:00Z" },
    { id: "new", state: "completed", announced: "2026-12-29T08:00:00Z" },
    { id: "later", state: "pending", start: end, end, deadline: true },
    { id: "soon", state: "pending", start, end },
  ] }] };
  const now = Date.parse(start) - 3600000;
  const rows = ctx.resetRows(feed, now).sort(ctx.resetOrder);
  assert.deepEqual(plain(rows.map(r => r.item.id)), ["soon", "later", "new", "old"]);
  assert.deepEqual(plain(ctx.resetTime(rows[0], now)), { label: "预计 12/31 16:00 ～ 2027/01/01 16:00", note: "距窗口开始 1h 00m" });
  assert.equal(ctx.resetTime(rows[0], Date.parse(end) - 1).note, "距窗口结束 <1m");
  assert.equal(ctx.resetTime(rows[1], now).label, "2027/01/01 16:00 前");
  assert.equal(ctx.resetTime(rows[2], now).label, "—", "只有公告时不能用发布时间填入重置时间");
  assert.equal(ctx.resetTime(rows[3], now).label, "2025/12/31 16:00");
  assert.deepEqual(plain(ctx.resetRows(feed, Date.parse(end)).map(r => r.state)), ["completed", "completed", "elapsed", "elapsed"]);
  ctx.lang = "en";
  ctx.status.utc_offset_seconds = 0;
  assert.equal(ctx.resetTime(rows[1], now).label, "By 2027/01/01 08:00");
});

test("重置跨页按站内信号和排期去重，不合并不同模型的排期，也不占历史条数", () => {
  const ctx = resetContext();
  const first = { id: "a", state: "pending", schedule: "gemini", preview: "2026-12-30T08:00:00Z" };
  const feed = { source: "agy", due: 2000, pages: [
    { items: [first, { ...first, id: "b", preview: "2026-12-31T08:00:00Z" }, { id: "x", state: "completed" }] },
    { items: [{ id: "x", state: "completed", version: 2 }, { ...first, id: "c", schedule: "other" }], more: true }
  ] };
  const rows = ctx.resetRows(feed, 1000);
  assert.deepEqual(plain(rows.map(r => r.item.id)), ["b", "x", "c"]);
  assert.equal(rows[1].item.version, 2);
  assert.equal(ctx.nextResetPage(feed, rows, 1, 1000), 0);
  assert.equal(ctx.nextResetPage(feed, rows, 5, 1000), 3);
  feed.pages[1].more = false;
  assert.equal(ctx.nextResetPage(feed, rows, 5, 1000), 0);
  assert.equal(ctx.nextResetPage(feed, rows, 5, 2000), 1);
});

test("更新重置首屏时保留未变化的历史，首屏变化后重新分页，读取失败保留原有记录", async () => {
  const ctx = resetContext();
  const feed = { source: "codex", pages: [] };
  let first = "a";
  ctx.api = async (_, path) => ({ items: [{ id: path.endsWith("1") ? first : "b" }], more: true, fresh_for: 20 });
  ctx.API = "api";
  await ctx.loadResetPage(feed, 1);
  assert.ok(feed.due > Date.now() && feed.due <= Date.now() + 20000);
  await ctx.loadResetPage(feed, 2);
  await ctx.loadResetPage(feed, 1);
  assert.equal(feed.pages.length, 2);
  first = "c";
  await ctx.loadResetPage(feed, 1);
  assert.equal(feed.pages.length, 1);
  ctx.api = async () => { throw new Error("timeout"); };
  await ctx.loadResetPage(feed, 1);
  assert.equal(feed.failed, true);
  assert.equal(feed.loading, false);
  assert.equal(feed.pages[0].items[0].id, "c");
  assert.deepEqual(plain(feed.previous.map(p => p.items[0].id)), ["a", "b"]);
});

function resetView(feed) {
  const nodes = {};
  const ctx = context([...resetObservations, "updateResets", "resetRows", "resetOrder", "resetMessage", "nextResetPage", "parseTime"], {
    document: {}, historyGen: 0,
    observations: { items: [], due: Infinity, generation: 0 },
    resetFeeds: [feed], resetLimit: 15, resetFilter: "all", resetDrawn: "", lang: "zh", status: {}, masked: false,
    offsetSeconds: () => 0, shifted: d => d, translate: key => key, el: (tag, attrs, children) => ({ tag, attrs, children }),
    $: id => nodes[id] ||= { appendChild(v) { this.nodes.push(v); }, setAttribute(k, v) { this[k] = v; }, querySelectorAll: () => [] },
    clear: el => { el.nodes = []; }, appendReset: (body, row) => body.appendChild(row.item.id),
  });
  return { ctx, nodes };
}

test("重读已展开的重置历史时不逐页收缩，再次轮询保留重试按钮", () => {
  const pages = ids => ids.map((id, i) => ({ items: [{ id, state: "completed" }], more: i === 0 }));
  const feed = { source: "agy", site: "Agy Reset", pages: pages(["c"]), previous: pages(["a", "b"]), due: Infinity, loading: true };
  const { ctx, nodes } = resetView(feed);
  ctx.updateResets();
  assert.deepEqual(nodes["reset-rows"].nodes, ["a", "b"]);
  assert.equal(nodes["reset-more"].hidden, false);
  assert.equal(nodes["reset-more"]["aria-disabled"], "true");
  Object.assign(feed, { loading: false, failed: true, retry: Infinity });
  ctx.updateResets();
  const error = nodes["reset-message"].nodes[0];
  assert.equal(error.children[1].tag, "button");
  ctx.updateResets();
  assert.equal(nodes["reset-message"].nodes[0], error);
  ctx.resetMessage([feed], true, false);
  assert.equal(nodes["reset-message"].nodes[0], error, "另一站点加载时保留重试按钮");
  assert.equal(error.hidden, false);
  assert.deepEqual(nodes["reset-rows"].nodes, ["a", "b"]);
  Object.assign(feed, { failed: false, pages: pages(["c", "d"]) });
  ctx.updateResets();
  assert.deepEqual(nodes["reset-rows"].nodes, ["c", "d"]);
  assert.equal(feed.previous, null);
  assert.equal(error.hidden, true);
});

test("站点首屏未读到或翻页失败时暂不判定为仅有实测", () => {
  const feed = { source: "codex", pages: [], loading: true };
  const { ctx, nodes } = resetView(feed);
  ctx.status.accounts = [{ provider: "codex", groups: [{ key: "g", windows: [{}] }] }];
  ctx.observations.items = [{ group: "g", kind: "7d", at: 1000 }];
  ctx.appendReset = (body, row) => body.appendChild(row.comparing);
  ctx.updateResets();
  assert.deepEqual(nodes["reset-rows"].nodes, [true]);
  Object.assign(feed, { pages: [{ items: [], more: true }], due: Infinity, loading: false, failed: true, retry: Infinity });
  ctx.updateResets();
  assert.deepEqual(nodes["reset-rows"].nodes, [true]);
  feed.failed = feed.pages[0].more = false;
  ctx.updateResets();
  assert.deepEqual(nodes["reset-rows"].nodes, [false]);
});

test("额度组变化立即重读实测，请求未完成时忽略旧响应再补读", async () => {
  const { ctx } = resetView({ source: "codex", pages: [{ items: [] }], due: Infinity });
  const pending = [];
  ctx.API = "api";
  ctx.api = () => new Promise(resolve => pending.push(resolve));
  ctx.updateResets();
  assert.equal(pending.length, 0);
  ctx.historyGen++;
  ctx.updateResets();
  assert.equal(pending.length, 1);
  ctx.historyGen++;
  ctx.updateResets();
  assert.equal(pending.length, 1);
  pending[0]([{ group: "old" }]);
  await new Promise(resolve => setImmediate(resolve));
  assert.equal(ctx.observations.items.length, 0);
  assert.equal(pending.length, 2);
  pending[1]([{ group: "new" }]);
  await new Promise(resolve => setImmediate(resolve));
  assert.equal(ctx.observations.items[0].group, "new");
  assert.equal(ctx.observations.loading, false);
});

test("额度组变化丢弃图表缓存并升序号，无变化不动", () => {
  const ctx = context(["noteGroups", "groupStates", "bareGroups", "hiddenGroups", "groupHidden"], {
    status: { accounts: [{ provider: "codex", groups: [{ key: "g", source_label: "GPT", windows: [{}] }] }] },
    historyCache: { a: 1 }, historyPending: { a: 1 }, historyGen: 0, lastGroups: null,
  });
  assert.equal(ctx.noteGroups(), false, "首次状态只记录");
  assert.equal(ctx.noteGroups(), false);
  assert.equal(ctx.historyGen, 0);
  ctx.status.accounts[0].groups[0].windows = [];
  assert.equal(ctx.noteGroups(), true, "组失去窗口");
  assert.equal(ctx.historyGen, 1);
  assert.deepEqual(plain(ctx.historyCache), {});
  assert.deepEqual(plain(ctx.historyPending), {});
  ctx.status.accounts = [];
  assert.equal(ctx.noteGroups(), true, "账号删除");
  assert.equal(ctx.historyGen, 2);
});

test("多账号按首次实测对照公告，未公布的提前重置单列，打码后不显示邮箱", () => {
  const ctx = resetContext();
  ctx.status.accounts = ["a", "b"].map(key => ({ provider: "codex", email: key + "@example.org", groups: [{ key, source_label: "GPT", windows: [{}] }] }));
  const at = Date.parse("2026-12-29T07:35:00+08:00") / 1000;
  const items = [
    { group: "a", kind: "7d", at }, { group: "b", kind: "7d", at: at + 300 },
    { group: "a", kind: "7d", at: at + 17 * 3600 }, { group: "b", kind: "5h", at: at + 17 * 3600 + 60 },
    { group: "deleted", kind: "7d", at: at + 86400 },
  ];
  const feed = { source: "codex", product: "Codex", pages: [{ items: [
    { id: "public", state: "completed", start: "2026-12-29T07:48:00+08:00", plans: ["all"] },
  ] }] };
  function rows() { return ctx.attachObservations(feed, ctx.resetRows(feed, Date.now()), items).sort(ctx.resetOrder); }
  const [local, matched] = rows();
  assert.equal(local.state, "local");
  assert.equal(local.readings.length, 2);
  assert.equal(local.at, (at + 17 * 3600) * 1000);
  assert.equal(matched.readings[0].at, at * 1000);
  assert.equal(matched.at, (at + 13 * 60) * 1000);
  assert.equal(matched.readings[1].name, "b@example.org");
  ctx.masked = true;
  assert.equal(rows()[0].readings[1].name, "#2");
  assert.doesNotMatch(JSON.stringify(rows()), /@example/);
  ctx.status.config = { hidden_groups: ["codex|GPT"] };
  assert.equal(rows().length, 1);
  assert.equal(rows()[0].readings.length, 0);
});

test("不跨服务、套餐、模型、窗口合并实测，也不匹配重置卡和未完成排期", () => {
  const ctx = resetContext(), gemini = { key: "g", source_label: "Gemini", windows: [{}] };
  const account = { provider: "antigravity", plan: "Pro", groups: [gemini] };
  ctx.status.accounts = [account];
  const item = { state: "completed", announced: "2026-12-28T21:11:06Z", models: ["gemini"], plans: ["pro"], windows: ["weekly"] };
  assert.equal(ctx.resetFits(item, account, gemini, "7d"), true);
  assert.equal(ctx.resetFits(item, account, gemini, "5h"), false);
  for (const patch of [{ state: "pending" }, { state: "elapsed" }, { banked: true }, { models: ["claude"] }, { plans: ["plus"] }]) {
    assert.equal(ctx.resetFits({ ...item, ...patch }, account, gemini, "7d"), false);
  }
  const items = [{ group: "g", kind: "7d", at: 1000 }];
  assert.equal(ctx.attachObservations({ source: "codex" }, [], items).length, 0);
  assert.equal(ctx.attachObservations({ source: "agy" }, [], items).length, 1);
  gemini.windows = [];
  assert.equal(ctx.attachObservations({ source: "agy" }, [], items).length, 0, "没有窗口、不读额度的组不对照");
});

test("第三方模型匹配 Claude / GPT，Team 匹配 Business 套餐", () => {
  const ctx = resetContext();
  const item = { state: "completed", announced: "2026-12-28T21:11:06Z", models: ["third_party"] };
  for (const name of ["Gemini", "Claude / GPT"]) {
    assert.equal(ctx.resetFits(item, { provider: "antigravity" }, { source_label: name }, "7d"), name !== "Gemini");
  }
  for (const plan of ["Business", "Business Premium", "Enterprise"]) {
    const team = { ...item, models: [], plans: ["team"] };
    assert.equal(ctx.resetFits(team, { provider: "codex", plan }, {}, "7d"), plan !== "Enterprise");
  }
});

test("实测加载独立于站点，重试失败保留上次数据", async () => {
  const ctx = resetContext();
  ctx.API = "api";
  ctx.api = async () => [{ group: "g", kind: "7d", at: 1 }];
  await ctx.loadObservations();
  ctx.api = async () => { throw new Error("offline"); };
  await ctx.loadObservations();
  assert.equal(ctx.observations.items.length, 1);
  assert.equal(ctx.observations.failed, true);
  assert.equal(ctx.observations.loading, false);
});

test("重置行四列时间分开显示，详情列各账号实测，仅实测行标明状态", () => {
  const ctx = context(["appendReset", "resetTime", "resetStamp", "parseTime", "offsetSeconds", "shifted", "fmtDateTime", "fmtCountdown", "translate"], {
    lang: "zh", status: { utc_offset_seconds: 8 * 3600 }, pad: n => String(n).padStart(2, "0"),
    masked: false, SENSITIVE: "account-sensitive", resetOpen: new Set(),
    el: (tag, attrs, children) => ({ tag, attrs, children: (children || []).filter(Boolean),
      appendChild(v) { this.children.push(v); } }),
    badge: (kind, text) => ({ badge: kind, text }), localized: t => t ? t.zh : "",
    pct: v => v == null ? "—" : Math.round(v) + "%",
  });
  vm.runInContext(pageVar("I18N"), ctx);
  const body = { rows: [], appendChild(v) { this.rows.push(v); } };
  const now = Date.parse("2026-12-30T00:00:00Z");
  ctx.appendReset(body, { key: "codex/x", site: "Did Codex Reset", product: "Codex", state: "completed", pending: false,
    item: { preview: "2026-12-28T00:00:00Z", announced: "2026-12-29T00:00:00Z", start: "2026-12-29T01:00:00Z",
      scope: { zh: "全部" }, confidence: 0.9, text: "原文" },
    readings: [{ at: Date.parse("2026-12-29T00:50:00Z"), name: "a@example.org", scope: "GPT · 7 天额度" }] }, now);
  const cells = body.rows[0].children;
  assert.deepEqual(plain(cells.slice(0, 4).map(c => c.attrs.class)),
    ["reset-when reset-preview", "reset-when reset-announcement", "reset-when reset-time", "reset-when reset-observed"]);
  assert.deepEqual(plain(cells.slice(0, 4).map(c => c.children[0].attrs.text)), ["预告时间", "公告时间", "重置时间", "账号实测"]);
  assert.deepEqual(plain(cells.slice(0, 4).map(c => c.children[1].attrs.text)),
    ["12/28 08:00", "12/29 08:00", "12/29 09:00", "12/29 08:50"]);
  const detail = body.rows[1].children[0];
  assert.equal(detail.attrs.colspan, "9");
  const reading = detail.children.find(c => c.attrs && c.attrs.class === "reset-reading");
  assert.equal(reading.children[2].attrs.text, "a@example.org");
  assert.equal(reading.children[2].attrs.class, "account-sensitive");
  ctx.appendReset(body, { key: "codex/local:1", product: "Codex", state: "local", pending: false, item: {},
    readings: [{ at: now, name: "#1", scope: "GPT · 7 天额度" }] }, now);
  const local = body.rows[2].children;
  assert.deepEqual(plain(local.slice(0, 3).map(c => c.children[1].attrs.text)), ["—", "—", "—"]);
  assert.equal(local[4].children[0].text, "仅账号实测");
  assert.equal(local[6].attrs.text, "GPT · 7 天额度");
});

test("提前重置样本保留实测值，early 与到期重置一起作周期边界", () => {
  const ctx = context(["valueAt", "resetAsOf", "gapValue", "estimateLine"], { RESET_JUMP: 5 });
  for (const percent of [82, 99]) {
    const line = ctx.estimateLine([[1, percent], [300, 100], [600, 100]], [[1, 540000], [300, 605100]], 3150, 900, 600, false, [300]);
    assert.deepEqual(plain(line.filter(p => p[0] === 300).map(p => [p[1], p[5]])), [[percent, 1], [100, 0]],
      "旧周期保持到实测样本，不插入估算 100%");
  }
  const across = ctx.estimateLine([[0, 10], [1000, 80]], [[0, 500]], 100, 100, 1000, false, [300]);
  assert.deepEqual(plain(across.filter(p => p[0] === 300).map(p => [p[1], p[5]])), [[10, 1], [100, 1]]);
  assert.deepEqual(plain(across.filter(p => p[0] === 500).map(p => p[1])), [100]);
  assert.equal(across.find(p => p[0] === 800)[1], 88, "最后一个边界后连到下一个样本");
  assert.deepEqual(plain(across.at(-1).slice(0, 2)), [1000, 80]);
  const moved = ctx.estimateLine([[0, 10], [1000, 80]], [[0, 500], [400, 900]], 100, 100, 1000, false, []);
  assert.deepEqual(plain(moved.filter(p => p[0] === 500).map(p => p[1])), [10], "到期前改期的重置不作边界");
  assert.deepEqual(plain(moved.filter(p => p[0] === 900).map(p => [p[1], p[5]])), [[10, 1], [100, 1]]);
});

// ---- Events ----

// A var statement of page.js, such as the NOTIFY_TRIGGERS table.
function pageVar(name) {
  const match = source.match(new RegExp("\\n  var " + name + " = [^]*?;\\n"));
  assert.ok(match, name);
  return match[0];
}

const EVENT_FUNCTIONS = ["groupLabel", "retryText", "cutText", "errorSummary", "notifyKind", "eventWindow", "sameSubject",
  "eventSeconds", "eventRows", "notifyTitle", "eventView", "eventParts", "eventMasked", "pushMarks", "parseTime"];

// Elements and text nodes as plain objects; translate shows the key and
// its arguments.
function eventContext(globals = {}) {
  const ctx = context(EVENT_FUNCTIONS, {
    status: { accounts: [] }, masked: false, SENSITIVE: "account-sensitive",
    translate: (key, ...args) => args.length ? key + "(" + args.join("|") + ")" : key,
    fmtDateTime: (t) => t ? t.toISOString().slice(5, 16) : "—",
    pct: (v) => v == null || isNaN(v) ? "—" : Math.round(v) + "%",
    el: (tag, attrs = {}, children = []) => ({ tag, ...attrs, children }),
    document: { createTextNode: (text) => ({ text }) },
    maskedNodes: (text, extra) => {
      // Like page.js: each listed name in its own sensitive span.
      let rest = String(text), out = [];
      const names = (extra || []).filter((n) => n && n.trim()).sort((a, b) => b.length - a.length);
      while (rest) {
        let at = -1, hit = "";
        for (const n of names) { const i = rest.indexOf(n); if (i >= 0 && (at < 0 || i < at)) { at = i; hit = n; } }
        if (at < 0) { out.push({ text: rest }); break; }
        if (at) out.push({ text: rest.slice(0, at) });
        out.push({ tag: "span", class: "account-sensitive", text: hit });
        rest = rest.slice(at + hit.length);
      }
      return out;
    },
    ...globals,
  });
  vm.runInContext(["EVENT_TYPES", "NOTIFY_TRIGGERS", "RESET_SITES", "NOTIFY_LAG", "PAUSE_PAIR", "ERROR_CHARS"].map(pageVar).join("\n"), ctx);
  return ctx;
}

const T0 = Date.UTC(2026, 10, 16, 0, 0, 0) / 1000;
function event(kind, at, fields = {}) {
  return { time: new Date((T0 + at) * 1000).toISOString(), kind, level: "info", ...fields };
}

test("a notification joins the row of the event it reports", () => {
  const ctx = eventContext();
  const g = { group: "codex:a", label: "GPT" };
  const events = [
    event("notify", 70, { ...g, params: { title: "✅ GPT · 7d 已恢复", notify_kind: "recovery", windows: "seven-day" } }),
    event("reset", 60, { ...g, params: { window: "seven-day", kind: "7d", label: "7d", remaining: "100.00" } }),
    event("notify_failed", 40, { ...g, level: "warn", params: { title: "⚠️ GPT 点火已暂停", notify_kind: "circuit", error: "bark: 500" } }),
    event("notify", 39, { ...g, params: { title: "⚠️ GPT 点火已暂停", notify_kind: "circuit" } }),
    event("ignite_paused", 30, { ...g, level: "error", params: { until: "2026-11-17T00:00:00Z", error: "boom", summary: "boom" } }),
    // No event before it: a quota alert stays a row of its own.
    event("notify", 20, { ...g, params: { title: "🟡 GPT · 5h 45%", notify_kind: "quota" } }),
    // Too late for the reset of another group.
    event("notify", 10, { group: "codex:b", label: "GPT 2", params: { title: "✅ GPT 2 · 7d 已恢复", notify_kind: "recovery" } }),
  ];
  const built = ctx.eventRows(events, false);
  assert.deepEqual(plain(built.rows.map((r) => r.event.kind + "@" + (r.event.params.title || ""))), [
    "reset@", "ignite_paused@", "notify@🟡 GPT · 5h 45%", "notify@✅ GPT 2 · 7d 已恢复"]);
  assert.deepEqual(plain(built.rows[0].pushes.map((ev) => ev.kind)), ["notify"]);
  assert.deepEqual(plain(built.rows[1].pushes.map((ev) => ev.kind).sort()), ["notify", "notify_failed"]);
  const marks = ctx.pushMarks(built.rows[1].pushes);
  assert.deepEqual(plain(marks.map((m) => m.text)), ["ev_notify", "ev_notify_failed"]);
  assert.match(marks[1].title, /bark: 500/);
  assert.equal(marks[1].class, "event-mark failed");
  // A standalone quota alert has its own badge, without the repeated label.
  const view = ctx.eventView(built.rows[2].event, built.rows[2].notifyKind);
  assert.equal(view.badge, "ev_notify_quota");
  assert.equal(view.detail, "🟡 5h 45%");
  // An unmatched recovery falls back to the plain badge.
  assert.equal(ctx.eventView(built.rows[3].event, built.rows[3].notifyKind).badge, "ev_notify");
});

test("matching needs the same group, the order, the time limit and the windows", () => {
  const ctx = eventContext();
  const g = { group: "k", label: "Gemini" };
  const reset = (at, window) => event("reset", at, { ...g, params: { window, remaining: "100.00" } });
  const recovery = (at, windows) => event("notify", at, { ...g, params: { title: "✅ Gemini · 7d 已恢复", notify_kind: "recovery", windows } });
  // Sent before the event, or more than 70 minutes after it, as retries
  // can be: no match.
  assert.equal(ctx.eventRows([reset(100, "gemini-weekly"), recovery(99, "gemini-weekly")], true).rows.length, 2);
  assert.equal(ctx.eventRows([recovery(4301, "gemini-weekly"), reset(100, "gemini-weekly")], true).rows.length, 2);
  assert.equal(ctx.eventRows([recovery(4300, "gemini-weekly"), reset(100, "gemini-weekly")], true).rows.length, 1);
  // The window must be one the notification names.
  let built = ctx.eventRows([recovery(110, "gemini-weekly"), reset(100, "gemini-5h")], true);
  assert.equal(built.rows.length, 2);
  // A notification for two windows marks both resets.
  built = ctx.eventRows([recovery(110, "gemini-5h,gemini-weekly"), reset(100, "gemini-5h"), reset(100, "gemini-weekly")], true);
  assert.equal(built.rows.length, 2);
  assert.ok(built.rows.every((r) => r.pushes.length === 1));
  // Hidden 5-hour resets take their notifications with them.
  built = ctx.eventRows([recovery(110, "gemini-5h"), reset(100, "gemini-5h"), reset(50, "gemini-weekly")], false);
  assert.deepEqual(plain(built.rows.map((r) => r.event.params.window)), ["gemini-weekly"]);
  assert.equal(built.hidden, 1);
  assert.equal(built.fiveHour, 1);
  // Older notifications have no group: their label decides.
  built = ctx.eventRows([
    event("notify", 20, { label: "Gemini", params: { title: "⚠️ Gemini 额度已恢复，CPA 仍在冷却" } }),
    event("cooldown_stale", 10, { label: "Gemini", params: { until: "2026-11-17T00:00:00Z" } }),
  ], false);
  assert.equal(built.rows.length, 1);
  assert.equal(built.rows[0].event.kind, "cooldown_stale");
});

test("older notifications are told by their titles", () => {
  const ctx = eventContext();
  const kind = (title, kindName = "notify") => ctx.notifyKind({ kind: kindName, params: { title } });
  assert.equal(kind("✅ GPT · 7d 已恢复"), "recovery");
  assert.equal(kind("✅ GPT · 7d recovered"), "recovery");
  assert.equal(kind("⚠️ Gemini 点火已暂停"), "circuit");
  assert.equal(kind("⚠️ Gemini ignition paused"), "circuit");
  assert.equal(kind("🎫 GPT · 套餐 plus → free"), "plan");
  assert.equal(kind("⚠️ GPT 额度已恢复，CPA 仍在冷却"), "cooldown");
  assert.equal(kind("⚠️ GPT quota is back, CPA still cooling down"), "cooldown");
  assert.equal(kind("🟡 GPT · 5h 45%"), "quota");
  assert.equal(kind("🔴 GPT · 5h 5%"), "quota");
  assert.equal(kind("⏰ GPT · 5h 重置提醒"), "reminder");
  // Codex reset signals also start with ✅ but report no reset of an account.
  assert.equal(kind("✅ Codex 全局重置已完成"), "codex_reset");
  assert.equal(kind("✅ Antigravity 全局重置已完成"), "agy_reset");
  assert.equal(kind("✅ Antigravity · Gemini 已恢复"), "recovery");
  assert.equal(kind("🕯️ Phoenix 测试通知"), "");
  // Failed notifications recorded without params.
  assert.equal(ctx.notifyKind({ kind: "notify_failed", detail: "✅ GPT · 7d 已恢复：timeout" }), "recovery");
  assert.equal(ctx.notifyKind({ kind: "notify", params: { title: "x", notify_kind: "suspended" } }), "suspended");
});

test("resets and exhaustion name the window by its short label", () => {
  const ctx = eventContext();
  assert.deepEqual(plain(ctx.eventWindow({ window: "five-hour" })), { kind: "5h", label: "5h" });
  assert.deepEqual(plain(ctx.eventWindow({ window: "gemini-5h" })), { kind: "5h", label: "5h" });
  assert.deepEqual(plain(ctx.eventWindow({ window: "seven-day" })), { kind: "7d", label: "7d" });
  assert.deepEqual(plain(ctx.eventWindow({ window: "3p-weekly" })), { kind: "7d", label: "7d" });
  assert.deepEqual(plain(ctx.eventWindow({ window: "seven-day-opus" })), { kind: "", label: "seven-day-opus" });
  assert.deepEqual(plain(ctx.eventWindow({ window: "seven-day-opus", kind: "", label: "Opus 7d" })), { kind: "", label: "Opus 7d" });
  let view = ctx.eventView(event("reset", 0, { label: "GPT", params: { window: "seven-day", remaining: "100.00", reset: "2026-11-23T00:00:00Z" } }));
  assert.equal(view.badge, "ev_reset");
  assert.equal(view.style, "success");
  assert.equal(view.detail, "ev_window_next(7d|100%|11-23T00:00)");
  view = ctx.eventView(event("exhausted", 0, { label: "GPT", params: { window: "five-hour", kind: "5h", label: "5h", remaining: "0.00", reset: "2026-11-16T05:00:00Z" } }));
  assert.equal(view.badge, "ev_exhausted");
  assert.equal(view.detail, "ev_window_due(5h|0%|11-16T05:00)");
  view = ctx.eventView(event("reset", 0, { label: "GPT", params: { window: "seven-day", remaining: "100.00" } }));
  assert.equal(view.detail, "ev_window_left(7d|100%)");
  // Exhaustion of a 5-hour window always shows.
  const built = ctx.eventRows([event("exhausted", 0, { params: { window: "five-hour", remaining: "0" } })], false);
  assert.equal(built.rows.length, 1);
});

test("error texts shrink to one line and stay masked", () => {
  const ctx = eventContext();
  const google = 'host_call_failed: {\n  "error": {\n    "code": 403,\n    "message": "The caller does not have permission for alice@example.com",\n' +
    '    "status": "PERMISSION_DENIED",\n    "details": [{ "@type": "type.googleapis.com/google.rpc.ErrorInfo", "reason": "TOS_VIOLATION" }]\n  }\n} (HTTP 403)';
  assert.equal(ctx.errorSummary(google), "host_call_failed: HTTP 403 · TOS_VIOLATION · The caller does not have permission for alice@example.com");
  assert.equal(ctx.errorSummary('{"error":{"message":"Rate limit reached","type":"rate_limit_error","code":"rate_limit_exceeded"}} (HTTP 429)'),
    "HTTP 429 · rate_limit_error · Rate limit reached");
  assert.equal(ctx.errorSummary('刷新失败：{"error":"invalid_grant","error_description":"Token has been expired"}'), "刷新失败：invalid_grant · Token has been expired");
  assert.equal(ctx.errorSummary("dial tcp: timeout\nmore lines"), "dial tcp: timeout");
  assert.equal(ctx.errorSummary("{not json\nsecond"), "{not json");
  const long = ctx.errorSummary("x".repeat(400));
  assert.equal(Array.from(long).length, 160);
  assert.ok(long.endsWith("…"));

  const ev = event("ignite_failed", 0, { group: "g", label: "alice", params: { retry_seconds: "300", error: google } });
  const view = ctx.eventView(ev);
  assert.ok(!view.detail.includes("\n"));
  assert.ok(view.detail.includes("TOS_VIOLATION"));
  assert.ok(view.tip.includes('"code": 403'));
  // The summary from the backend wins over the page's own.
  assert.ok(ctx.eventView({ ...ev, params: { ...ev.params, summary: "账号被封禁" } }).detail.includes("账号被封禁"));
  // Masked, neither the label nor the error leaves a plain text node.
  const nodes = ctx.eventMasked(ev, view);
  const plainText = (list) => list.filter((n) => n.class !== "account-sensitive").map((n) => n.text || "").join("");
  assert.equal(plainText(nodes.label), "");
  assert.ok(!plainText(nodes.detail).includes("alice"), plainText(nodes.detail));
  assert.ok(!plainText(nodes.detail).includes("TOS_VIOLATION"));
  // The tooltips of notification marks are left out while masked.
  ctx.masked = true;
  const marks = ctx.pushMarks([event("notify_failed", 0, { params: { title: "⚠️ alice 点火已暂停", error: "x" } })]);
  assert.equal(marks[0].title, null);
});

test("credential events show the reason, a summary and an appeal link", () => {
  const ctx = eventContext();
  const invalid = (params) => ctx.eventView(event("credential_invalid", 0, { level: "error", label: "Gemini", params }));
  let view = invalid({ reason: "suspended", status: "403", code: "TOS_VIOLATION", summary: "账号因违反服务条款被停用", appeal_url: "https://support.example.com/appeal", source: "ignite" });
  assert.equal(view.badge, "ev_credential_suspended");
  assert.equal(view.style, "failure");
  // Found by ignition: the row says ignition is paused.
  assert.equal(view.detail, "ev_ignite_paused_note(账号因违反服务条款被停用)");
  assert.equal(view.link, "https://support.example.com/appeal");
  // The tooltip shows the status, code and summary, and the appeal address.
  assert.equal(view.tip, "HTTP 403 · TOS_VIOLATION · 账号因违反服务条款被停用\nhttps://support.example.com/appeal");
  assert.ok(view.secrets.includes("账号因违反服务条款被停用"));
  view = invalid({ reason: "auth", summary: "", status: "401", appeal_url: "javascript:alert(1)" });
  assert.equal(view.badge, "ev_credential_invalid");
  assert.equal(view.detail, "HTTP 401");
  assert.equal(view.link, "");
  view = invalid({ reason: "rate_limited", summary: "请求过多", until: "2026-11-16T08:00:00Z" });
  assert.equal(view.badge, "ev_credential_rate_limited");
  assert.equal(view.detail, "ev_limited_until(请求过多|11-16T08:00)");
  view = ctx.eventView(event("credential_restored", 0, { label: "Gemini", params: { source: "query" } }));
  assert.equal(view.badge, "ev_credential_restored");
  assert.equal(view.style, "success");
  assert.equal(view.detail, "ev_source_query");
  // A credential notification joins its event.
  const built = ctx.eventRows([
    event("notify", 5, { group: "k", label: "Gemini", params: { title: "⚠️ Gemini", notify_kind: "suspended" } }),
    event("credential_invalid", 0, { group: "k", label: "Gemini", params: { reason: "suspended" } }),
    event("notify", 5, { group: "j", label: "Claude", params: { title: "✅ Claude", notify_kind: "credential_ok" } }),
    event("credential_restored", 0, { group: "j", label: "Claude", params: { source: "query" } }),
  ], false);
  assert.deepEqual(plain(built.rows.map((r) => [r.event.kind, r.pushes.length])), [["credential_invalid", 1], ["credential_restored", 1]]);
});

// ---- Even pace extended back to the cycle start ----

function extension() {
  return context(["paceSegments", "paceAt", "pooledPace", "paceExtensions", "extendedPace"], { RESET_DRIFT: 60, RESET_JUMP: 5 });
}

// Synthetic samples shaped like a 7-day window whose quota came back to
// 100% at rise and whose scheduled reset moved back to an earlier time at
// move: [time, remaining].
function movedReset() {
  const rise = 6000 * DAY, x1 = rise + WEEK + 4 * 60 + 14, x2 = rise + 6 * DAY - 52 * 60, move = rise + 16.5 * HOUR;
  const points = [[rise - 2 * HOUR, 22], [rise - HOUR, 21], [rise, 100], [rise + 6 * HOUR, 91], [move - 2 * HOUR, 65], [move, 21], [move + HOUR, 20]];
  // The history records a change of the reset only beyond 60 s; the
  // reset wavered between x1 and x1 + 1 meanwhile.
  const resets = [[rise - 3 * DAY, x2], [rise, rise + WEEK], [rise + 4 * 60, x1], [move, x2]];
  return { rise, x1, x2, move, points, resets };
}

test("a reset that moves within its cycle extends the new line back to the cycle start", () => {
  const ctx = extension();
  const d = movedReset();
  const segs = ctx.paceSegments(d.resets, WEEK, d.x2, d.move + 2 * HOUR);
  const ext = ctx.paceExtensions(segs, d.points, WEEK);
  assert.deepEqual(plain(ext), [[d.rise, d.move, d.x2]]);
  // The old line stays: just before the move it follows the reset x1.
  assert.ok(Math.abs(ctx.paceAt(segs, WEEK, d.move - 1) - 100 * (d.x1 - d.move + 1) / WEEK) < 1e-6);
  // The extension runs the line of x2 back to the rise.
  const part = { weight: 1, segments: segs, extensions: ext };
  assert.ok(Math.abs(ctx.extendedPace([part], WEEK, d.rise) - 100 * (d.x2 - d.rise) / WEEK) < 1e-9);
  assert.ok(Math.abs(ctx.extendedPace([part], WEEK, d.move) - ctx.paceAt(segs, WEEK, d.move)) < 1e-9);
  // Outside the extension there is none.
  assert.equal(ctx.extendedPace([part], WEEK, d.rise - 1), null);
  assert.equal(ctx.extendedPace([part], WEEK, d.move + 1), null);
});

test("resets that waver by a second extend nothing", () => {
  const ctx = extension();
  const d = movedReset();
  // The same cycle recorded with every one-second change, as a backend
  // without the 60 s tolerance would: x1, x1 + 1, x1, x1 + 1.
  const resets = [[d.rise, d.rise + WEEK], [d.rise + 4 * 60, d.x1], [d.rise + 6 * HOUR, d.x1 + 1], [d.rise + 8 * HOUR, d.x1], [d.rise + 9 * HOUR, d.x1 + 1]];
  const segs = ctx.paceSegments(resets, WEEK, d.x1, d.rise + 10 * HOUR);
  assert.deepEqual(plain(ctx.paceExtensions(segs, d.points, WEEK)), []);
  // The status reset that wavers adds no segment either.
  assert.equal(ctx.paceSegments(resets, WEEK, d.x1 + 1, d.rise + 10 * HOUR).length, segs.length);
  // A line that starts with its cycle, or an early reset, extends nothing.
  const early = d.rise + 2 * DAY;
  assert.deepEqual(plain(ctx.paceExtensions(ctx.paceSegments([[d.rise, d.x1], [early, early + WEEK]], WEEK, null, early + HOUR),
    [[d.rise, 100], [early - HOUR, 40], [early, 100]], WEEK)), []);
  // Without a rise in the samples, the start of the cycle is not known.
  assert.deepEqual(plain(ctx.paceExtensions(ctx.paceSegments([[d.move, d.x2]], WEEK, null, d.move + HOUR), [[d.move, 21]], WEEK)), []);
});

test("a total extends where an account does, with the other accounts' lines", () => {
  const ctx = extension();
  const d = movedReset();
  const segsA = ctx.paceSegments(d.resets, WEEK, d.x2, d.move + HOUR);
  const a = { weight: 1, segments: segsA, extensions: ctx.paceExtensions(segsA, d.points, WEEK) };
  const xb = d.rise + 3 * DAY;
  const segsB = ctx.paceSegments([[xb - WEEK, xb]], WEEK, xb, d.move + HOUR);
  const b = { weight: 3, segments: segsB, extensions: ctx.paceExtensions(segsB, [], WEEK) };
  const t = d.rise + HOUR;
  const want = (100 * (d.x2 - t) / WEEK + 3 * 100 * (xb - t) / WEEK) / 4;
  assert.ok(Math.abs(ctx.extendedPace([a, b], WEEK, t) - want) < 1e-9);
  assert.equal(ctx.extendedPace([b], WEEK, t), null);
});

test("weekly projections use the same rates as MCP and stop at exhaustion or reset", () => {
  const now = 1000 * DAY;
  const ctx = context(["cycleRate", "projection"], { historyWindow: "7d", WINDOW_SECONDS: { "7d": WEEK } });
  for (const { elapsedHours, remaining, perHour } of require("../../testdata/weekly-forecast.json")) {
    const row = { samples: [[now, remaining, 0]], points: [[now, remaining, 0]], weight: 1,
      reset: now + WEEK - elapsedHours * HOUR };
    const ahead = ctx.projection(row, { now, to: row.reset }, { end: now }, HOUR);
    assert.ok(Math.abs(-ctx.cycleRate(row, now) * HOUR - perHour) < 1e-12, `${elapsedHours}h, ${remaining}%`);
    assert.equal(ahead.at(now), remaining);
    const out = now + remaining / perHour * HOUR;
    if (out <= row.reset) {
      assert.ok(Math.abs(ahead.out - out) < 1e-6);
      assert.equal(ahead.left, 0);
    } else {
      assert.equal(ahead.out, null);
      assert.ok(Math.abs(ahead.left - (remaining - perHour * (168 - elapsedHours))) < 1e-9);
    }
  }
});

test("weekly rates use each account's latest reading and reset before pooling", () => {
  const now = 1000 * DAY;
  const ctx = context(["cycleRate"], { historyWindow: "7d", WINDOW_SECONDS: { "7d": WEEK } });
  const fast = { samples: [[now, 70, 0]], weight: 2, reset: now + WEEK - 12 * HOUR };
  // A rise of less than RESET_JUMP leaves the previous low in the floor,
  // but the latest reading is full, so this cycle has used nothing.
  const idle = { samples: [[now - 600, 96, 0], [now, 100, 0]], weight: 1, reset: now + WEEK - 300 };
  assert.equal(Math.abs(ctx.cycleRate(idle, now)), 0);
  const old = { samples: [[now - 600, 50, 0]], weight: 1, reset: idle.reset };
  assert.equal(ctx.cycleRate(old, now), null);
  const total = { children: [fast, idle, old] };
  assert.ok(Math.abs(-ctx.cycleRate(total, now) * HOUR - (2 / 3) * (40 / 28.8)) < 1e-12);
});

test("the detail heading moves left of the plot only where it fits", () => {
  const ctx = context(["placeDetailHead"], { SIDE_GAP: 46 });
  const wrap = () => {
    const classes = new Set(), style = {};
    return { classList: { add: (c) => classes.add(c), remove: (c) => classes.delete(c) }, style: { setProperty: (k, v) => { style[k] = v; } }, classes, css: style };
  };
  const box = { clientWidth: 1000, offsetHeight: 206 };
  let w = wrap();
  ctx.placeDetailHead(w, { offsetHeight: 180 }, box, { labelW: 190, width: 1000 });
  assert.ok(w.classes.has("side"));
  assert.equal(w.css["--detail-side"], "144px");
  // Too narrow: the blank of a chart below 640 pixels.
  w = wrap();
  ctx.placeDetailHead(w, { offsetHeight: 100 }, { clientWidth: 600, offsetHeight: 206 }, { labelW: 120, width: 600 });
  assert.ok(!w.classes.has("side"));
  // Too tall, such as a long name over several lines.
  w = wrap();
  ctx.placeDetailHead(w, { offsetHeight: 240 }, box, { labelW: 190, width: 1000 });
  assert.ok(!w.classes.has("side"));
});

test("manual ignition failures show no retry, and credential pauses no end time", () => {
  const ctx = eventContext();
  const json = '{"error":{"code":401,"message":"token expired","status":"UNAUTHENTICATED"}}';
  let view = ctx.eventView(event("ignite_failed", 0, { label: "GPT", params: { manual: "1", error: json, summary: "凭证已失效" } }));
  assert.equal(view.detail, "凭证已失效");
  assert.equal(view.tip, json);
  view = ctx.eventView(event("ignite_failed", 0, { label: "GPT", params: { manual: "1", error: json } }));
  assert.equal(view.detail, "HTTP 401 · UNAUTHENTICATED · token expired");
  assert.ok(view.secrets.includes(json));
  // Automatic failures keep the retry; older manual failures without params
  // keep their stored text.
  assert.match(ctx.eventView(event("ignite_failed", 0, { label: "GPT", params: { retry_seconds: "300", error: "x" } })).detail, /^ev_retry\(/);
  assert.equal(ctx.eventView(event("ignite_failed", 0, { label: "GPT", detail: "点火失败：x" })).detail, "点火失败：x");

  const paused = (params) => ctx.eventView(event("ignite_paused", 0, { level: "error", label: "Gemini", params }));
  assert.equal(paused({ reason: "auth", error: json, summary: "凭证已失效" }).detail, "ev_paused_auth(凭证已失效)");
  view = paused({ reason: "suspended", error: json });
  assert.equal(view.detail, "ev_paused_suspended(HTTP 401 · UNAUTHENTICATED · token expired)");
  assert.equal(view.tip, "ev_paused_suspended(" + json + ")");
  assert.equal(paused({ reason: "rate_limited", until: "2026-11-17T00:00:00Z", error: "x", summary: "请求过多" }).detail, "ev_paused(11-17T00:00|请求过多)");
  assert.equal(paused({ until: "2026-11-17T00:00:00Z", error: "boom" }).detail, "ev_paused(11-17T00:00|boom)");
  // Without an end time or a known reason, no "until —".
  assert.equal(paused({ error: "boom" }).detail, "boom");
});

test("global-reset ignition events name the trigger and show no retry", () => {
  const ctx = eventContext();
  let view = ctx.eventView(event("ignite", 0, { label: "Gemini", params: { agy_reset: "1", model: "gemini-3.8-flash-high", reset: "2026-11-17T00:00:00Z" } }));
  assert.equal(view.detail, "ev_agy_reset_trigger · ev_ignited(gemini-3.8-flash-high|11-17T00:00)");
  view = ctx.eventView(event("ignite_failed", 0, { label: "Gemini", params: { agy_reset: "1", model: "gemini-3.8-flash-high", error: "boom", summary: "上游不可用" } }));
  assert.equal(view.detail, "ev_agy_reset_trigger · gemini-3.8-flash-high · 上游不可用");
  assert.equal(view.tip, "ev_agy_reset_trigger · gemini-3.8-flash-high · boom");
  view = ctx.eventView(event("ignite_paused", 0, { level: "error", label: "Gemini", params: { agy_reset: "1", model: "gemini-3.8-flash-high", reason: "auth", error: "x", summary: "凭证已失效" } }));
  assert.equal(view.detail, "ev_agy_reset_trigger · gemini-3.8-flash-high · ev_paused_auth(凭证已失效)");
  // The settings switch and its texts exist in both languages.
  const html = fs.readFileSync(path.join(__dirname, "page.html"), "utf8");
  assert.match(html, /name="ignition\.agy_reset" type="checkbox"/);
  const texts = vm.createContext({});
  vm.runInContext(pageVar("I18N"), texts);
  for (const lang of ["zh", "en"]) {
    const dict = vm.runInContext("I18N." + lang, texts);
    for (const key of ["ignition_agy_reset", "ignition_agy_reset_hint", "agy_reset_updates_hint", "ev_agy_reset_trigger"]) {
      assert.ok(typeof dict[key] === "string" && dict[key].length > 0, lang + "." + key);
    }
  }
});

test("a credential problem shares its row with the ignition pause and the notifications", () => {
  const ctx = eventContext();
  const g = { group: "claude:k", label: "Claude" };
  const until = "2026-11-16T23:00:00Z";
  const events = [
    event("notify", 1800, { ...g, params: { title: "⏳ Claude 被限流", notify_kind: "rate_limited" } }),
    event("notify_failed", 30, { ...g, level: "warn", params: { title: "⚠️ Claude 点火已暂停", notify_kind: "circuit", error: "Bark: 500" } }),
    event("credential_invalid", 0, { ...g, level: "error", params: { reason: "rate_limited", status: "429", summary: "请求过多", until, source: "ignite" } }),
    event("ignite_paused", 0, { ...g, level: "error", params: { until, error: '{"error":{"code":429,"message":"Number of requests has exceeded your rate limit"}}', summary: "请求过多" } }),
    // Another group's pause stays its own row.
    event("ignite_paused", 10, { group: "gemini:k", label: "Gemini", level: "error", params: { until, error: "x" } }),
  ];
  const built = ctx.eventRows(events, false);
  assert.deepEqual(plain(built.rows.map((r) => r.event.kind + ":" + r.event.label)), ["credential_invalid:Claude", "ignite_paused:Gemini"]);
  const row = built.rows[0];
  assert.equal(row.paused.kind, "ignite_paused");
  // The rate limit notification half an hour later and the circuit
  // notification of the pause both join it.
  assert.deepEqual(plain(row.pushes.map((ev) => ev.params.notify_kind).sort()), ["circuit", "rate_limited"]);
  const view = ctx.eventView(row.event, row.notifyKind, row.paused);
  assert.equal(view.badge, "ev_credential_rate_limited");
  assert.equal(view.detail, "ev_ignite_paused_until(请求过多|11-16T23:00)");
  // The tooltip adds the full error of the pause on a line of its own.
  assert.equal(view.tip, 'HTTP 429 · 请求过多\n{"error":{"code":429,"message":"Number of requests has exceeded your rate limit"}}');
  // A pause more than PAUSE_PAIR seconds away is a row of its own.
  assert.equal(ctx.eventRows([events[2], { ...events[3], time: new Date((T0 - 61) * 1000).toISOString() }], false).rows.length, 2);
  // Found by a query, without a pause: the rate limit alone.
  assert.equal(ctx.eventView(event("credential_invalid", 0, { ...g, params: { reason: "rate_limited", summary: "请求过多", until, source: "query" } })).detail,
    "ev_limited_until(请求过多|11-16T23:00)");
  // An account suspended at ignition: one row too.
  const suspended = ctx.eventRows([
    event("credential_invalid", 0, { ...g, params: { reason: "suspended", summary: "停用", source: "ignite" } }),
    event("ignite_paused", 0, { ...g, params: { reason: "suspended", error: "x", summary: "停用" } }),
  ], false);
  assert.equal(suspended.rows.length, 1);
  const merged = ctx.eventView(suspended.rows[0].event, undefined, suspended.rows[0].paused);
  assert.equal(merged.detail, "ev_ignite_paused_note(停用)");
  // With an appeal address, the pause's error follows it; a pause without
  // an error adds nothing.
  const appeal = { reason: "suspended", status: "403", summary: "停用", appeal_url: "https://appeal.example.com/", source: "ignite" };
  const withPause = (error) => ctx.eventView(event("credential_invalid", 0, { ...g, params: appeal }), undefined,
    event("ignite_paused", 0, { ...g, params: error ? { reason: "suspended", error, summary: "停用" } : { reason: "suspended", summary: "停用" } }));
  assert.equal(withPause("raw").tip, "HTTP 403 · 停用\nhttps://appeal.example.com/\nraw");
  assert.equal(withPause("").tip, "HTTP 403 · 停用\nhttps://appeal.example.com/");
});

test("Did Codex Reset notifications join the event recorded after them", () => {
  const ctx = eventContext();
  const signal = (at) => event("codex_reset", at, { label: "Did Codex Reset", params: { count: "1" } });
  const push = (at, fields = {}) => event("notify", at, { params: { title: "✅ Codex 全局重置已完成", notify_kind: "codex_reset" }, ...fields });
  let built = ctx.eventRows([signal(10), push(5), push(0, { params: { title: "📅 Codex 全局重置已排期" } })], false);
  assert.equal(built.rows.length, 1);
  assert.equal(built.rows[0].event.kind, "codex_reset");
  assert.equal(built.rows[0].pushes.length, 2);
  // More than five minutes apart: the notification stays a row, under the
  // label of Did Codex Reset.
  built = ctx.eventRows([signal(400), push(0)], false);
  assert.equal(built.rows.length, 2);
  const view = ctx.eventView(built.rows[1].event, built.rows[1].notifyKind);
  assert.equal(view.label, "Did Codex Reset");
  assert.equal(view.detail, "✅ Codex 全局重置已完成");
});

test("Agy Reset notifications join their own event, not one of Did Codex Reset", () => {
  const ctx = eventContext();
  const signal = (kind, label, at) => event(kind, at, { label, params: { count: "1" } });
  const push = (kind, title, at) => event("notify", at, { params: { title, notify_kind: kind } });
  const codex = push("codex_reset", "✅ Codex 全局重置已完成", 9);
  const agy = push("agy_reset", "✅ Antigravity 全局重置已完成", 10);
  let built = ctx.eventRows([signal("agy_reset", "Agy Reset", 12), signal("codex_reset", "Did Codex Reset", 11), agy, codex], false);
  assert.deepEqual(built.rows.map((r) => [r.event.kind, r.pushes.length]).map(String), ["agy_reset,1", "codex_reset,1"]);
  // Without an event of its own site the notification stays a row, under
  // the site's label.
  built = ctx.eventRows([signal("codex_reset", "Did Codex Reset", 11), agy], false);
  assert.equal(built.rows.length, 2);
  const row = built.rows.find((r) => r.event.kind === "notify");
  const view = ctx.eventView(row.event, row.notifyKind);
  assert.equal(view.label, "Agy Reset");
  assert.equal(view.detail, "✅ Antigravity 全局重置已完成");
});

test("older failure events without params hide their whole detail when masked", () => {
  const ctx = eventContext();
  const plainText = (list) => list.filter((n) => n.class !== "account-sensitive").map((n) => n.text || "").join("");
  // A manual ignition failure from before params, naming an account that
  // has since been removed: no name list can catch it.
  const old = [
    event("ignite_failed", 0, { group: "claude:k", label: "Claude", level: "warn", detail: "手动点火失败：permission denied for gone@example.com" }),
    event("ignite_paused", 0, { group: "claude:k", label: "Claude", level: "error", detail: "暂停到 11/17：gone@example.com" }),
    event("notify_failed", 0, { group: "claude:k", label: "Claude", level: "warn", detail: "Bark：gone@example.com" }),
    event("error", 0, { level: "error", label: "Claude", detail: "额度查询失败：gone@example.com" }),
  ];
  for (const ev of old) {
    const view = ctx.eventView(ev);
    assert.ok(view.whole, ev.kind);
    const nodes = ctx.eventMasked(ev, view);
    assert.equal(plainText(nodes.detail), "", ev.kind);
    assert.ok(nodes.detail.some((n) => n.text.includes("gone@example.com")), ev.kind);
  }
  // An older success keeps its detail, with only the names hidden.
  const ok = event("ignite", 0, { group: "claude:k", label: "Claude", detail: "claude-haiku · 下次重置 11/17" });
  assert.equal(ctx.eventView(ok).whole, false);
  assert.equal(plainText(ctx.eventMasked(ok).detail), "claude-haiku · 下次重置 11/17");
  // An older success without a stored label hides whole too, even when its
  // group gives a label now: the account may have been renamed since.
  const ctx2 = eventContext({ status: { accounts: [{ groups: [{ key: "claude:k", label: "Claude Now" }] }] } });
  const unlabeled = event("ignite", 0, { group: "claude:k", message: "Claude Old 点火成功（claude-haiku），下次重置 11/17" });
  const view = ctx2.eventView(unlabeled);
  assert.equal(view.label, "Claude Now");
  assert.ok(view.whole);
  const nodes = ctx2.eventMasked(unlabeled, view);
  assert.equal(plainText(nodes.detail), "");
  assert.ok(nodes.detail.some((n) => n.text.includes("Claude Old")));
  // Events with params keep the masking by names and error texts.
  assert.equal(ctx.eventView(event("ignite_failed", 0, { label: "Claude", params: { manual: "1", error: "x", summary: "y" } })).whole, false);
});

function pooledContext() {
  return context(["valueAt", "pooled", "resetAsOf", "gapValue", "estimatedRuns"], { RESET_JUMP: 5 });
}

test("a pooled total estimates an account missing data rather than leaving it out", () => {
  const ctx = pooledContext();
  const now = Math.floor(Date.now() / 1000), H = 3600, limit = 900;
  const t0 = now - 4 * H;
  const every = (from, to, value) => { const out = []; for (let t = from; t <= to; t += 300) out.push([t, value, 0]); return out; };
  // a stays full; b reads 51% until a two-hour gap, then a passive 52%
  // (a header reads a point above the usage API) and 51% again.
  const a = { weight: 1, resets: [[t0, now + 5 * 86400]], points: every(t0, now, 100) };
  const b = { weight: 1, resets: [[t0, now + 2 * 86400]],
    points: every(t0, t0 + H, 51).concat([[t0 + 3 * H, 52, 1]], every(t0 + 3 * H + 300, now, 51)) };
  a.floor = a.points; b.floor = b.points;
  const out = ctx.pooled([a, b], limit, "points");
  const gap = out.filter((p) => p[0] > t0 + H + limit && p[0] < t0 + 3 * H);
  assert.ok(gap.length > 10);
  // Never the 100% of a alone; b holds 51% and the total stays at 75.5%.
  gap.forEach((p) => { assert.equal(p[1], 75.5); assert.equal(p[5], 1); });
  const measured = out.filter((p) => p[0] <= t0 + H + limit || p[0] >= t0 + 3 * H);
  measured.forEach((p) => assert.equal(p[5], 0));
  // With no account fresh there is no point: a gap of the total.
  const both = ctx.pooled([{ weight: 1, resets: [], points: [[t0, 50, 0], [t0 + 2 * H, 40, 0]] },
    { weight: 1, resets: [], points: [[t0, 70, 0], [t0 + 2 * H, 60, 0]] }], limit, "points");
  assert.deepEqual(JSON.parse(JSON.stringify(both.map((p) => p[0]))), [t0, t0 + 2 * H]);

  // A reset within the gap shows at the next sample of a fresh account;
  // the total gets no point of its own there, so a stretch without any
  // fresh account stays a gap.
  const resetB = { weight: 1, resets: [[t0, t0 + H + 1800]], points: [[t0, 20, 0], [t0 + 3 * H, 100, 0]] };
  const fresh = { weight: 1, resets: [], points: every(t0, t0 + 3 * H, 50) };
  const total = ctx.pooled([resetB, fresh], limit, "points");
  assert.deepEqual(JSON.parse(JSON.stringify(total.filter((p) => p[0] === t0 + H + 1800).map((p) => p[1]))), [75]);
  assert.deepEqual(JSON.parse(JSON.stringify(total.filter((p) => p[0] === t0 + H + 1500).map((p) => p[1]))), [35]);
  const lone = ctx.pooled([resetB, { weight: 1, resets: [], points: [[t0, 50, 0], [t0 + 3 * H, 50, 0]] }], limit, "points");
  assert.deepEqual(JSON.parse(JSON.stringify(lone.map((p) => p[0]))), [t0, t0 + 3 * H]);
});

test("an estimate falls between the samples around a gap and returns to full at a reset", () => {
  const ctx = pooledContext();
  const limit = 900, t0 = 1000000;
  const plain = (v) => JSON.parse(JSON.stringify(v));
  // The same cycle: straight from one sample to the next, never above the first.
  const falling = [[t0, 60, 0], [t0 + 4000, 40, 0]];
  assert.deepEqual(plain(ctx.gapValue(falling, [[t0, t0 + 9000]], t0 + 2000, limit)), { value: 50, estimated: true });
  const rising = [[t0, 51, 0], [t0 + 4000, 53, 1]];
  assert.equal(ctx.gapValue(rising, [[t0, t0 + 9000]], t0 + 2000, limit).value, 51);
  // A recent sample is measured.
  assert.deepEqual(plain(ctx.gapValue(falling, [], t0 + 600, limit)), { value: 60, estimated: false });
  assert.equal(ctx.gapValue(falling, [], t0 - 1, limit), null);
  // A reset within the gap: the last value until the reset, then from 100%
  // to the next sample.
  const across = [[t0, 10, 0], [t0 + 4000, 80, 0]];
  const resets = [[t0, t0 + 2000], [t0 + 4000, t0 + 20000]];
  assert.equal(ctx.gapValue(across, resets, t0 + 1999, limit).value, 10);
  assert.equal(ctx.gapValue(across, resets, t0 + 2000, limit).value, 100);
  assert.equal(ctx.gapValue(across, resets, t0 + 3000, limit).value, 90);
  // A rise by a reset of unknown time holds the last value.
  assert.equal(ctx.gapValue(across, [], t0 + 3000, limit).value, 10);
  // After the last sample: the last value until the reset, then 100%.
  assert.equal(ctx.gapValue([[t0, 30, 0]], [[t0, t0 + 2000]], t0 + 1500, limit).value, 30);
  assert.equal(ctx.gapValue([[t0, 30, 0]], [[t0, t0 + 2000]], t0 + 2500, limit).value, 100);
});

test("estimated stretches of a line are split off and share their ends", () => {
  const ctx = pooledContext();
  const plain = (v) => JSON.parse(JSON.stringify(v));
  const pts = [[1, 80, 0, 0, 0, 0], [2, 79, 0, 0, 0, 1], [3, 78, 0, 0, 0, 1], [4, 77, 0, 0, 0, 0], [5, 76, 0, 0, 0, 0]];
  assert.deepEqual(plain(ctx.estimatedRuns(pts).map((r) => [r.estimated, r.pts.map((p) => p[0])])),
    [[true, [1, 2, 3, 4]], [false, [4, 5]]]);
  assert.deepEqual(plain(ctx.estimatedRuns([[1, 50, 0]]).map((r) => [r.estimated, r.pts.length])), [[false, 1]]);
});

// A localStorage with only the calls the page makes.
function fakeStorage(items = {}) {
  return {
    items,
    getItem: (k) => (Object.prototype.hasOwnProperty.call(items, k) ? items[k] : null),
    setItem: (k, v) => { items[k] = String(v); },
    removeItem: (k) => { delete items[k]; },
  };
}

test("expanded groups are kept in this browser while their switch is on", () => {
  const STORE = "phoenix-chart-expanded", FILTERS = "phoenix-chart-filters";
  const elements = { remember_chart_expanded: { name: "remember_chart_expanded", checked: true }, remember_chart_filters: { name: "remember_chart_filters", checked: false } };
  const storage = fakeStorage({ [STORE]: JSON.stringify(["claude|Claude", "codex|gone", 3, ""]), [FILTERS]: "{}" });
  const ctx = context(["rememberChart", "rememberExpanded", "expandedGroups", "storedExpanded", "writeExpanded", "saveGroupExpanded",
    "saveChartExpanded", "restoreChartExpanded", "changeChartSwitch"], {
    $: () => ({ elements }), localStorage: storage, chartExpanded: {}, JSON,
    CHART_STORE: FILTERS, CHART_EXPANDED_STORE: STORE, saveChartFilters: () => {},
  });
  const saved = () => (STORE in storage.items ? JSON.parse(storage.items[STORE]) : null);
  // Restoring expands the saved groups; names that are not strings are dropped.
  ctx.restoreChartExpanded();
  assert.deepEqual(Object.keys(ctx.chartExpanded), ["group:claude|Claude", "group:codex|gone"]);
  // Expanding or collapsing a group changes only its name in the saved
  // list, read again first: what another tab saved meanwhile stays, a group
  // without a row stays, and a group this tab still shows expanded but
  // another tab collapsed is not written back.
  storage.items[STORE] = JSON.stringify(["claude|Claude", "kimi|Kimi"]);
  ctx.chartExpanded["group:xai|Grok"] = true;
  ctx.saveGroupExpanded("group:xai|Grok");
  assert.deepEqual(saved(), ["claude|Claude", "kimi|Kimi", "xai|Grok"]);
  ctx.chartExpanded["group:claude|Claude"] = false;
  ctx.saveGroupExpanded("group:claude|Claude");
  assert.deepEqual(saved(), ["kimi|Kimi", "xai|Grok"]);
  ctx.saveGroupExpanded("codex|one");
  assert.deepEqual(saved(), ["kimi|Kimi", "xai|Grok"], "only totals are kept");
  // Collapsing the last group deletes the record.
  storage.items[STORE] = JSON.stringify(["xai|Grok"]);
  ctx.chartExpanded["group:xai|Grok"] = false;
  ctx.saveGroupExpanded("group:xai|Grok");
  assert.equal(saved(), null);
  // A damaged record is ignored.
  ctx.chartExpanded = {};
  for (const bad of ["{not json", JSON.stringify({ "claude|Claude": true })]) {
    storage.items[STORE] = bad;
    ctx.restoreChartExpanded();
    assert.deepEqual(ctx.chartExpanded, {});
  }

  // Turning the switch off deletes the record and stops saving; turning it
  // on adds the groups expanded now to what is saved.
  storage.items[STORE] = JSON.stringify(["claude|Claude"]);
  elements.remember_chart_expanded.checked = false;
  ctx.changeChartSwitch(elements.remember_chart_expanded);
  assert.equal(saved(), null);
  assert.equal(storage.items[FILTERS], "{}", "the other switch keeps its record");
  ctx.chartExpanded = { "group:claude|Claude": true };
  ctx.saveGroupExpanded("group:claude|Claude");
  ctx.saveChartExpanded();
  assert.equal(saved(), null);
  storage.items[STORE] = JSON.stringify(["kimi|Kimi"]);
  elements.remember_chart_expanded.checked = true;
  ctx.changeChartSwitch(elements.remember_chart_expanded);
  assert.deepEqual(saved(), ["kimi|Kimi", "claude|Claude"]);
  elements.remember_chart_filters.checked = false;
  ctx.changeChartSwitch(elements.remember_chart_filters);
  assert.equal(FILTERS in storage.items, false);
  assert.notEqual(saved(), null);
  // A page that opens with the switch off, turned off in config.yaml or in
  // another browser, deletes the record and expands nothing.
  elements.remember_chart_expanded.checked = false;
  ctx.chartExpanded = {};
  ctx.restoreChartExpanded();
  assert.equal(saved(), null);
  assert.deepEqual(ctx.chartExpanded, {});

  // Totals use "group:" and the provider and label as their row id, a click
  // that expands or collapses one saves it, and opening the page restores
  // both records or deletes those whose switch is off.
  assert.match(source, /id: "group:" \+ id,/);
  assert.match(source, /chartExpanded\[r\.id\] = !chartExpanded\[r\.id\];\s*saveGroupExpanded\(r\.id\);/);
  const restore = context(["restoreChartFilters"], {
    restoreChartExpanded: () => {}, rememberChart: () => false, localStorage: fakeStorage({ [FILTERS]: "{}" }), CHART_STORE: FILTERS,
  });
  restore.restoreChartFilters();
  assert.equal(FILTERS in restore.localStorage.items, false);
  assert.match(source, /function restoreChartFilters\(\) \{\s*restoreChartExpanded\(\);/);
  const html = fs.readFileSync(path.join(__dirname, "page.html"), "utf8");
  assert.match(html, /name="remember_chart_filters"[^]*name="remember_chart_expanded"/);
});

test("the public MCP address accepts only http and https addresses", () => {
  const url = context(["publicUrl"]);
  for (const name of ["PUBLIC_URL_TRIM", "PUBLIC_URL_FORM"]) vm.runInContext(pageVar(name), url);
  const cases = JSON.parse(fs.readFileSync(path.join(__dirname, "testdata", "public_urls.json"), "utf8"));
  assert.ok(cases.length > 30);
  for (const [value, want] of cases) assert.equal(url.publicUrl(value), want, JSON.stringify(value));

  const STORE = "phoenix-mcp-url";
  const storage = fakeStorage();
  const field = { value: "" };
  let renders = 0;
  const base = context(["publicUrl", "storedPublicUrl", "savePublicUrl", "syncPublicUrl", "mcpBaseUrl"], {
    $: (id) => (id === "mcp-public-url" ? field : { elements: { mcp_listen: { value: "0.0.0.0:8318" } } }),
    status: null, MCP_LISTEN: "127.0.0.1:8318", MCP_URL_STORE: STORE, location: { hostname: "nas" },
    localStorage: storage, renderMcp: () => { renders++; },
  });
  for (const name of ["PUBLIC_URL_TRIM", "PUBLIC_URL_FORM"]) vm.runInContext(pageVar(name), base);
  base.savePublicUrl("mcp.example.com/mcp/");
  assert.equal(base.mcpBaseUrl(), "https://mcp.example.com");
  base.savePublicUrl("  ");
  assert.equal(STORE in storage.items, false, "an empty address is deleted");
  assert.equal(base.mcpBaseUrl(), "http://nas:8318");
  base.savePublicUrl("ftp://x.com");
  assert.equal(base.mcpBaseUrl(), "http://nas:8318", "an invalid address falls back to the listen address");
  // /mcp comes off the path only, never off a host named mcp.
  for (const [value, want] of [["mcp", "https://mcp"], ["mcp/", "https://mcp"], ["mcp/mcp", "https://mcp"], ["http://mcp:8318/mcp/", "http://mcp:8318"],
    ["https://x.com/a/mcp//", "https://x.com/a"], ["https://x.com/mcpx", "https://x.com/mcpx"], ["https://x.com/a/", "https://x.com/a"]]) {
    base.savePublicUrl(value);
    assert.equal(base.mcpBaseUrl(), want, value);
  }
  // Saving trims what the check trims, so an address keeps its verdict
  // when the page opens again: U+FEFF is not white space here.
  for (const [value, want] of cases) {
    base.savePublicUrl(value);
    assert.equal(base.publicUrl(base.storedPublicUrl()), want, JSON.stringify(value));
  }
  base.savePublicUrl("\u3000https://x.com\u0085");
  assert.equal(storage.items[STORE], "https://x.com");

  // The configs follow the saved address, not this tab's field, and a change
  // made in another tab updates the field and the configs.
  base.savePublicUrl("https://new.example.com");
  field.value = "https://old.example.com";
  assert.equal(base.mcpBaseUrl(), "https://new.example.com");
  base.syncPublicUrl("phoenix-view");
  assert.equal(field.value, "https://old.example.com");
  assert.equal(renders, 0);
  base.syncPublicUrl(STORE);
  assert.equal(field.value, "https://new.example.com");
  delete storage.items[STORE];
  base.syncPublicUrl(null);
  assert.equal(field.value, "");
  assert.equal(base.mcpBaseUrl(), "http://nas:8318");
  assert.equal(renders, 2);
  assert.match(source.match(/window\.addEventListener\("storage", function \(e\) \{[^]*?\n  \}\);/)[0], /syncPublicUrl\(e\.key\);/);
  // Without localStorage the field is used.
  base.localStorage = { getItem: () => { throw new Error("denied"); } };
  field.value = " mcp.example.com ";
  assert.equal(base.mcpBaseUrl(), "https://mcp.example.com");

  // An invalid address is pointed out next to the field.
  assert.match(source, /\$\("mcp-public-url-error"\)\.hidden = !invalid;/);
  assert.match(fs.readFileSync(path.join(__dirname, "page.html"), "utf8"), /id="mcp-public-url-error"[^>]*data-i18n="mcp_public_url_invalid"[^>]*hidden/);
});

test("the client commands quote the address and the key for the shell, and the JSON is built by JSON.stringify", () => {
  const { execFileSync } = require("node:child_process");
  const ctx = context(["mcpSnippets", "shellQuote"]);
  const url = "https://x.com/'$(touch /tmp/pwned)'`id`/mcp", secret = "k'ey \"$HOME\"";
  const snippets = Object.fromEntries(ctx.mcpSnippets(url, secret));
  assert.equal(ctx.shellQuote("a'b"), "'a'\\''b'");
  // The shell reads each command back as the words it was built from.
  const words = (command) => execFileSync("sh", ["-c", "for w in " + command.replace(/^\S+ /, "") + "; do printf '%s\\n' \"$w\"; done"], { encoding: "utf8" }).trim().split("\n");
  assert.deepEqual(words(snippets.mcp_claude), ["mcp", "add", "--transport", "http", "phoenix", url, "--header", "Authorization: Bearer " + secret]);
  assert.deepEqual(words(snippets.mcp_stdio), ["mcp-remote", url, "--header", "Authorization: Bearer " + secret]);
  assert.deepEqual(JSON.parse(snippets.mcp_json), { mcpServers: { phoenix: { type: "http", url, headers: { Authorization: "Bearer " + secret } } } });
});

test("I18N keys are unique and reset_now stays the countdown state", () => {
  // Extract a language block by brace matching: a later key with the same
  // name would silently win in the object literal, so check the raw text.
  // Braces inside string literals do not count.
  function block(lang) {
    const start = source.indexOf("    " + lang + ": {");
    assert.ok(start >= 0, lang);
    let depth = 0;
    let quote = null;
    for (let i = start; i < source.length; i++) {
      const ch = source[i];
      if (quote) {
        if (ch === "\\") { i++; continue; }
        if (ch === quote) quote = null;
        continue;
      }
      if (ch === '"' || ch === "'") { quote = ch; continue; }
      if (ch === "{") depth++;
      if (ch === "}") {
        depth--;
        if (depth === 0) return source.slice(start, i + 1);
      }
    }
    assert.fail(lang + " block not closed");
  }
  const dict = {};
  for (const lang of ["zh", "en"]) {
    const text = block(lang);
    const body = text.slice(text.indexOf("{"));
    // Strip string literals first: several keys share one line, and
    // colons inside values (e.g. {"code":0}) are not keys.
    const stripped = body.replace(/"(?:\\.|[^"\\])*"/g, '""').replace(/'(?:\\.|[^'\\])*'/g, "''");
    const keys = [...stripped.matchAll(/([A-Za-z0-9_]+)\s*:/g)].map((m) => m[1]);
    assert.equal(new Set(keys).size, keys.length, lang + " has duplicate I18N keys");
    dict[lang] = vm.runInContext("(" + body + ")", vm.createContext({}));
    // The extraction must see every key, or a duplicate on a shared line
    // would slip through unnoticed.
    assert.equal(keys.length, Object.keys(dict[lang]).length, lang + " key extraction is incomplete");
  }
  // reset_now is the countdown state ("already reset"); the reset button
  // has its own key so it cannot shadow it again.
  assert.equal(dict.zh.reset_now, "已重置");
  assert.equal(dict.en.reset_now, "reset");
  assert.equal(dict.zh.reset_action, "立即重置");
  assert.equal(dict.en.reset_action, "Reset now");
  assert.equal(dict.zh.reset_confirm, "立即为 {0} 消耗一张 reset credit 并重置额度？此操作不可撤销。");
  assert.equal(dict.en.reset_confirm, "Consume a reset credit and reset the quota for {0} now? This cannot be undone.");
  const ctx = context(["translate", "fmtCountdown"], { I18N: dict, lang: "zh" });
  assert.equal(ctx.fmtCountdown(0), "已重置");
  assert.equal(ctx.translate("reset_action"), "立即重置");
  ctx.lang = "en";
  assert.equal(ctx.fmtCountdown(0), "reset");
  assert.equal(ctx.translate("reset_action"), "Reset now");
});

test("the reset button asks for confirmation before consuming a credit", () => {
  // The reset button consumes a real, irreversible reset credit, so it
  // must confirm like the ignite button does; a bare runAction call
  // would burn a credit on a single mistap.
  assert.match(source, /resetButton = el\("button"[^]*?confirm\(translate\("reset_confirm", t\.label\)\)[^]*?runAction\(resetButton, API \+ "\/reset"/);
});

test("the manual action buttons keep a gap between them", () => {
  // The reset and ignite buttons sit side by side in the actions cell
  // with no text node between them, so without an explicit gap they
  // touch and are easy to mistap.
  const css = fs.readFileSync(path.join(__dirname, "page.css"), "utf8");
  assert.match(css, /td\.actions \.btn \+ \.btn \{ margin-left: 8px; \}/);
});

test("a recorded ignition error stays visible when nothing is counted", () => {
  // A manual tap records its error without touching the automatic
  // failure count, so the status must show the error on its own instead
  // of reporting the target as normal. The reason itself stays out of
  // the column: it goes to the hover tooltip, or the table turns into a
  // wall of long error text.
  const I18N = {
    zh: { last_failed: "上次点火失败", failures: "失败 {0} 次", normal: "正常", rolling: "窗口未开始", paused_until: "暂停至 {0}" },
    en: { last_failed: "Last ignition failed", failures: "{0} failures", normal: "Normal", rolling: "Window not started", paused_until: "Paused until {0}" },
  };
  const ctx = context(["translate", "parseTime", "fmtDateTime", "targetStatus"], { I18N, lang: "zh" });
  // Objects built inside the VM context carry another prototype, so compare
  // their plain JSON form like the other targetStatus-style tests do.
  assert.deepEqual(plain(ctx.targetStatus({ last_error: "host call failed: overloaded", consecutive_failures: 0 })), { kind: "warning", text: "上次点火失败", hover: "host call failed: overloaded" });
  assert.deepEqual(plain(ctx.targetStatus({ last_error: "host call failed: overloaded", consecutive_failures: 2 })), { kind: "warning", text: "失败 2 次", hover: "host call failed: overloaded" });
  assert.deepEqual(plain(ctx.targetStatus({ consecutive_failures: 0 })), { kind: "success", text: "正常" });
  assert.match(source, /if \(st\.hover && !\(masked && hasSecret\(st\.hover\)\)\) statusCell\.title = st\.hover;/);
});

test("cleared webhook fields and legacy fields become deletion paths, not nulls", () => {
  let inputs = [];
  const ctx = context(["topKey", "setPath", "getPath", "parseValue", "buildPatch"], {
    rawConfig: {
      webhook: { url: "https://example.com/hook", headers: { "X-Test": "1" }, success_json: { code: 0 } },
      timezone_offset_hours: 8,
      notify_recovery: true,
    },
    status: { config: {} },
    $: () => ({ elements: inputs }),
    translate: (key) => key,
  });
  const input = (name, value, format) => ({
    name, value, type: "text", checked: false,
    getAttribute: (attr) => attr === "data-format" ? (format || null) : null,
  });
  // Clearing both formatted fields deletes their stored values; the patch
  // itself carries neither the old values nor nulls, which a deep-merging
  // PATCH would retain.
  inputs = [
    input("webhook.url", "https://example.com/hook"),
    input("webhook.headers", "", "headers"),
    input("webhook.success_json", "", "json"),
  ];
  const deletions = [];
  const patch = JSON.parse(JSON.stringify(ctx.buildPatch("webhook", null, deletions)));
  assert.deepEqual(patch, { webhook: { url: "https://example.com/hook" } });
  assert.deepEqual(plain(deletions), [["webhook", "headers"], ["webhook", "success_json"], ["timezone_offset_hours"]]);
  // Setting them again merges the objects and deletes nothing.
  inputs = [
    input("webhook.url", "https://example.com/hook"),
    input("webhook.headers", "X-Test: 2", "headers"),
    input("webhook.success_json", '{"code":1}', "json"),
  ];
  const deletions2 = [];
  const patch2 = JSON.parse(JSON.stringify(ctx.buildPatch("webhook", null, deletions2)));
  assert.deepEqual(patch2.webhook.headers, { "X-Test": "2" });
  assert.deepEqual(patch2.webhook.success_json, { code: 1 });
  assert.deepEqual(plain(deletions2), [["timezone_offset_hours"]]);
  // The replaced single switch is deleted when its successor saves.
  inputs = [input("recovery_notify.five_hour", "off")];
  inputs[0].type = "radio"; inputs[0].checked = true;
  const deletions3 = [];
  ctx.buildPatch("recovery_notify", null, deletions3);
  assert.deepEqual(plain(deletions3), [["timezone_offset_hours"], ["notify_recovery"]]);
});

test("config and rename writes use the v8 management endpoints", () => {
  assert.match(source, /var CONFIG_API = "\/v8\/management\/config\/plugins\/configs\/phoenix";/);
  assert.match(source, /api\("PATCH", "\/v8\/management\/credentials\/fields"/);
  // CPA retires its built-in /v0/management endpoints; only the plugin's
  // own endpoints may stay under /v0.
  assert.doesNotMatch(source, /\/v0\/management\/(plugins|auth-files)/);
  assert.match(source, /var API = "\/v0\/management\/phoenix";/);
});

test("a single account line estimates its gaps and its tail, but not before the first sample or past an ended window", () => {
  const ctx = context(["valueAt", "resetAsOf", "gapValue", "estimateLine", "lineAt"], { RESET_JUMP: 5 });
  const t0 = 1000000, limit = 900, step = 300;
  // Same cycle: estimated points at step multiples, straight between samples.
  const falling = ctx.estimateLine([[t0, 60, 0], [t0 + 4000, 40, 1]], [[t0, t0 + 9000]], limit, step, t0 + 4000, false);
  const estimated = falling.filter((p) => p[5] === 1);
  assert.ok(estimated.length > 5);
  estimated.forEach((p) => assert.equal(p[0] % step, 0));
  assert.equal(falling[0][5], 0);
  assert.equal(falling.at(-1)[5], 0);
  assert.equal(ctx.lineAt(falling, t0 + 2000)[5], 1);
  assert.ok(Math.abs(ctx.lineAt(falling, t0 + 2000)[1] - 50) < 1);
  assert.equal(ctx.lineAt(falling, t0 - 1), null);
  // Across a reset: held until the reset, full at the reset, then down
  // to the next sample; the reset carries two points so the line breaks.
  const across = ctx.estimateLine([[t0, 10, 0], [t0 + 4000, 80, 0]],
    [[t0, t0 + 2000], [t0 + 4000, t0 + 20000]], limit, step, t0 + 4000, false);
  const atReset = across.filter((p) => p[0] === t0 + 2000);
  assert.deepEqual(plain(atReset.map((p) => [p[1], p[5]])), [[10, 1], [100, 1]]);
  assert.equal(ctx.lineAt(across, t0 + 3000)[1], 90);
  // The tail is estimated up to now, across the reset to full; an ended
  // window gets no tail.
  const tail = ctx.estimateLine([[t0, 30, 0]], [[t0, t0 + 2000]], limit, step, t0 + 5000, false);
  assert.deepEqual(plain(tail.at(-1).slice(0, 2)), [t0 + 5000, 100]);
  assert.equal(tail.at(-1)[5], 1);
  const ended = ctx.estimateLine([[t0, 30, 0]], [[t0, t0 + 2000]], limit, step, t0 + 5000, true);
  assert.equal(ended.length, 1);
  // A short gap is measured, not estimated.
  const dense = ctx.estimateLine([[t0, 60, 0], [t0 + 600, 59, 0]], [], limit, step, t0 + 600, false);
  assert.ok(dense.every((p) => p[5] === 0));
  // The detail line and legend draw estimates solid at 0.7, with no
  // projection or end dot from an estimated latest point.
  assert.match(source, /if \(run\.estimated\) line\["stroke-opacity"\] = 0\.7;/);
  assert.doesNotMatch(source, /run\.estimated\) \{ line\["stroke-dasharray"\]/);
  assert.match(source, /if \(last\[5\]\) return null;/);
  assert.match(source, /!ended && !last\[5\] && lastRun\.end/);
  const css = fs.readFileSync(path.join(__dirname, "page.css"), "utf8");
  assert.match(css, /\.legend \.swatch\.estimated \{[^}]*border-top: 2px solid[^}]*opacity: 0\.7/);
});

test("hidden quota groups leave the cards and the chart, and can be shown again from the settings", () => {
  const ctx = context(["hiddenGroups", "groupHidden", "shownGroupChoices"], {
    status: {
      config: { hidden_groups: ["kimi|Kimi", " antigravity|Claude / GPT "] },
      group_order: ["Claude", "GPT", "Gemini", "Kimi", "Grok", "Fable", "Claude / GPT"],
      accounts: [{ provider: "antigravity", groups: [
        { source_label: "Gemini", windows: [{}] }, { source_label: "Claude / GPT", windows: [{}] },
        { source_label: "", windows: [] },
      ] }],
    },
  });
  const hidden = ctx.hiddenGroups();
  assert.equal(ctx.groupHidden(hidden, "kimi", "Kimi"), true);
  assert.equal(ctx.groupHidden(hidden, "antigravity", "Claude / GPT"), true);
  assert.equal(ctx.groupHidden(hidden, "antigravity", "Gemini"), false);
  assert.equal(ctx.groupHidden(hidden, "codex", ""), false);
  // The settings offer the provider's groups, the seen ones and the
  // hidden ones, without the retired empty group.
  assert.deepEqual(plain(ctx.shownGroupChoices(
    { id: "antigravity", title: "Antigravity", quota_groups: ["Gemini", "Claude / GPT"] },
    ["antigravity|Claude / GPT"])), ["Gemini", "Claude / GPT"]);
  assert.deepEqual(plain(ctx.shownGroupChoices(
    { id: "kimi", title: "Kimi", quota_groups: ["Kimi"] }, ["kimi|Kimi"])), ["Kimi"]);
  // Saving writes the unchecked boxes as hidden_groups.
  assert.match(source, /patch\.hidden_groups = /);
  assert.match(source, /data-shown-group/);
});

test("an unreadable account stays on its card with the reason, and a hidden or retired group shows nothing", () => {
  const cards = saveNode("DIV");
  const element = (tag, attrs = {}, children = []) => {
    const node = saveNode(tag.toUpperCase(), attrs);
    if (attrs.text) node.textContent = attrs.text;
    children.filter(Boolean).forEach(child => node.appendChild(child));
    return node;
  };
  const text = node => (node.textContent || "") + node.children.map(text).join(" ");
  const ctx = context(["renderAccounts", "hiddenGroups", "groupHidden", "accountUnread", "agyQuotaHint"], {
    accountDrag: null, accountsBehind: false, SENSITIVE: "account-sensitive",
    status: { config: { hidden_groups: ["kimi|Kimi"] }, providers: [{ id: "kimi", title: "Kimi", quota_groups: ["Kimi"] }], accounts: [
      { name: "a", provider: "codex", title: "GPT#a", email: "a@example.com", error: "HTTP 500", unread: "unreadable",
        groups: [{ source_label: "GPT", windows: [{}] }, { source_label: "", windows: [] }] },
      { name: "b", provider: "claude", title: "Claude#b", email: "b@example.com", credential_problem: "auth", groups: [] },
      { name: "c", provider: "kimi", title: "Kimi#c", email: "c@example.com",
        groups: [{ source_label: "Kimi", windows: [{}] }] },
    ] },
    rawConfig: {}, masked: false, renderAccountSettings: () => {}, accountWeight: () => 1,
    providerList: () => ctx.status.providers, providerTitle: id => id,
    fmtWeight: String, parseTime: () => null, $: () => cards,
    clear: node => { node.textContent = ""; node.children = []; }, el: element,
    translate: (key, value) => value === undefined ? key : key + ": " + value,
    maskedNodes: t => [element("span", { text: t })],
    quotaRow: () => element("div", { class: "quota-row", text: "50%" }),
    freshness: () => null,
    snapshotButton: label => element("button", { class: "snapshot" }),
  });
  ctx.renderAccounts();
  assert.equal(cards.children.length, 2);
  assert.match(text(cards.children[0]), /unread：HTTP 500/);
  assert.match(text(cards.children[0]), /50%/);
  assert.match(text(cards.children[1]), /unread_sign_in/);
});

test("an Antigravity quota refusal shows one localized hint on the card and on refresh", async () => {
  const raw = "上游 HTTP 403: {\"error\":{\"code\":403,\"message\":\"The caller does not have permission\",\"status\":\"PERMISSION_DENIED\"}}";
  const cards = saveNode("DIV"), toasts = [];
  const element = (tag, attrs = {}, children = []) => {
    const node = saveNode(tag.toUpperCase(), attrs);
    if (attrs.text) node.textContent = attrs.text;
    children.filter(Boolean).forEach(child => node.appendChild(child));
    return node;
  };
  const account = { name: "a", auth_index: "agy1", provider: "antigravity", title: "Antigravity#a",
    email: "a@example.com", error: raw + "；" + raw, unread: "unreadable",
    groups: [{ source_label: "Gemini", windows: [{}] }] };
  const ctx = context(["renderAccounts", "hiddenGroups", "groupHidden", "accountUnread", "agyQuotaHint", "runAction"], {
    accountDrag: null, accountsBehind: false, SENSITIVE: "account-sensitive", API: "api",
    status: { accounts: [account] },
    rawConfig: {}, masked: false, renderAccountSettings: () => {}, accountWeight: () => 1,
    providerList: () => [], providerTitle: () => "Antigravity",
    fmtWeight: String, parseTime: () => null, $: () => cards,
    clear: node => { node.textContent = ""; node.children = []; }, el: element,
    translate: (key, value) => key === "agy_usage_denied" ? "额度查询被拒绝，不代表无法聊天" :
      value === undefined ? key : key + ": " + value,
    maskedNodes: text => [element("span", { text })],
    quotaRow: () => element("div", { class: "quota-row", text: "50%" }),
    freshness: () => null,
    snapshotButton: () => element("button", { class: "snapshot" }),
    api: async () => ({ ok: false, error: raw }), renderStatus: () => {}, loadHistory: () => {},
    toast: text => toasts.push(text),
  });
  const error = () => cards.children[0].children.find(node => node.attrs.class === "error-text");
  ctx.renderAccounts();
  // The refusal repeated in one message shows once; the raw error stays
  // on hover while unmasked.
  assert.equal(error().children[0].textContent, "额度查询被拒绝，不代表无法聊天");
  assert.equal(error().attrs.title, raw + "；" + raw);
  const refresh = cards.children[0].children.at(-1).children[1];
  await refresh.attrs.onclick();
  assert.deepEqual(toasts, ["额度查询被拒绝，不代表无法聊天"]);

  // Masked, the raw error is not on hover either; a suspended account
  // keeps the sign-in wording, and other errors stay as they were.
  ctx.masked = true;
  ctx.renderAccounts();
  assert.equal(error().attrs.title, null);
  account.unread = "sign_in";
  account.credential_problem = "suspended";
  ctx.renderAccounts();
  assert.match(error().children[0].textContent, /unread_sign_in/);
  account.unread = "unreadable";
  account.credential_problem = "";
  account.error = "HTTP 500";
  ctx.renderAccounts();
  assert.equal(error().children[0].textContent, "unread：HTTP 500");
});

test("a card showing one quota group omits its title, several groups keep theirs", () => {
  const cards = saveNode("DIV");
  const element = (tag, attrs = {}, children = []) => {
    const node = saveNode(tag.toUpperCase(), attrs);
    if (attrs.text) node.textContent = attrs.text;
    children.filter(Boolean).forEach(child => node.appendChild(child));
    return node;
  };
  const group = label => ({ source_label: label, windows: [{}] });
  const account = (name, groups) => ({ name, provider: "antigravity", title: "Antigravity#" + name,
    email: name + "@example.com", groups });
  const ctx = context(["renderAccounts", "hiddenGroups", "groupHidden", "accountUnread", "agyQuotaHint"], {
    accountDrag: null, accountsBehind: false, SENSITIVE: "account-sensitive",
    // Fable is hidden, so the third card shows one group of its two.
    status: { config: { hidden_groups: ["antigravity|Fable"] }, providers: [], accounts: [
      account("a", [group("Gemini"), group("Claude / GPT")]),
      account("b", [group("Gemini")]),
      account("c", [group("Gemini"), group("Fable")]),
    ] },
    rawConfig: {}, masked: false, renderAccountSettings: () => {}, accountWeight: () => 1,
    providerList: () => [], providerTitle: () => "Antigravity",
    fmtWeight: String, parseTime: () => null, $: () => cards,
    clear: node => { node.textContent = ""; node.children = []; }, el: element,
    translate: (key, value) => value === undefined ? key : key + ": " + value,
    maskedNodes: t => [element("span", { text: t })],
    quotaRow: g => element("div", { class: "quota-row", text: g.source_label }),
    freshness: () => null,
    snapshotButton: label => element("button", { class: "snapshot" }),
  });
  ctx.renderAccounts();
  const blocks = card => card.children.filter(node => node.attrs.class === "quota-group")
    .map(block => block.children.map(node => [node.attrs.class, node.textContent]));
  // Titles tell several groups apart, counted for each card on its own
  // after hidden groups are dropped; a lone group has no title.
  assert.deepEqual(plain(cards.children.map(blocks)), [
    [[["group-title", "Gemini"], ["quota-row", "Gemini"]],
     [["group-title", "Claude / GPT"], ["quota-row", "Claude / GPT"]]],
    [[["quota-row", "Gemini"]]],
    [[["quota-row", "Gemini"]]],
  ]);
  // The lone group's windows follow the card's head directly.
  assert.equal(cards.children[1].children[1].attrs.class, "quota-group");
});

test("the chart keeps an unreadable account out of the total and drops hidden groups", () => {
  const t0 = 1000000, now = t0 + 7200;
  const series = (group, provider, label, auth, value) => ({
    group, window: "five-hour", window_label: "5h", kind: "5h", label, source_label: label,
    provider, auth_index: auth, points: [[t0, value, 0]], resets: [[t0, now + 3600]],
  });
  const account = (auth, provider, label, extra) => Object.assign({
    auth_index: auth, provider, email: auth + "@example.com", name: auth,
    groups: [{ key: provider + ":" + auth, label, source_label: label,
      windows: [{ id: "five-hour", kind: "5h", short: "5h", remaining: 50, reset: null }] }],
  }, extra || {});
  const ctx = context(["valueAt", "resetAsOf", "gapValue", "estimateLine", "lineAt", "cycleFloor",
    "pooled", "pooledRow", "chartRows", "hiddenGroups", "groupHidden", "accountUnread", "windowKind"], {
    RESET_JUMP: 5, historyWindow: "5h", chartSort: "default",
    status: { config: { hidden_groups: ["kimi|Kimi"] }, group_order: ["GPT", "Kimi"], accounts: [
      account("a", "codex", "GPT"), account("b", "codex", "GPT", { unread: "unreadable", error: "HTTP 500" }),
      account("c", "kimi", "Kimi"),
    ] },
    history: { from: new Date(t0 * 1000).toISOString(), to: new Date(now * 1000).toISOString(), series: [
      series("codex:a", "codex", "GPT", "a", 60), series("codex:b", "codex", "GPT", "b", 20),
      series("kimi:c", "kimi", "Kimi", "c", 90),
    ] },
    accountWeight: () => 1, gapLimit: () => 900, sampleStep: () => 300, parseTime: () => null,
  });
  const rows = ctx.chartRows();
  assert.equal(rows.length, 2);
  assert.ok(!rows[0].children, "the readable account alone is not pooled with the unreadable one");
  assert.equal(rows[0].unread, "");
  assert.equal(rows[1].unread, "unreadable");
  // The readable row estimates its tail to now; the unreadable one does not.
  assert.equal(rows[0].points.at(-1)[0], now);
  assert.equal(rows[0].points.at(-1)[5], 1);
  assert.equal(rows[1].points.at(-1)[0], t0);
  assert.equal(rows[0].samples.length, 1);
});

test("the card foot names the reading source and when it was read", () => {
  const element = (tag, attrs = {}, children = []) => ({ tag, attrs, children, text: attrs.text || "" });
  const words = { source_active: "主动", source_passive: "被动",
    read_active: "主动查询于 {0}", read_passive: "被动读取于 {0}" };
  const ctx = context(["freshness"], {
    el: element, parseTime: v => v ? new Date(v) : null,
    translate: (key, value) => words[key].replace("{0}", value || ""),
    fmtAgo: () => "5 分钟前", fmtDateTime: () => "12:00",
  });
  const active = ctx.freshness({ windows: [
    { source: "passive", observed_at: "2026-12-21T11:50:00Z" },
    { source: "active", observed_at: "2026-12-21T11:55:00Z" },
  ] });
  assert.equal(active.children[0].text, "主动");
  assert.equal(active.children[1].text, "主动查询于 5 分钟前");
  const passive = ctx.freshness({ windows: [{ source: "passive", observed_at: "2026-12-21T11:55:00Z" }] });
  assert.equal(passive.children[0].text, "被动");
  assert.equal(passive.children[1].text, "被动读取于 5 分钟前");
  assert.equal(ctx.freshness({ windows: [] }), null);
});

test("timetable ignition slots run every 5 hours from start to end", () => {
  const ctx = context(["ignitionSlots"]);
  assert.deepEqual([...ctx.ignitionSlots({ start_hour: 7, end_hour: 22 })], [7, 12, 17, 22]);
  assert.deepEqual([...ctx.ignitionSlots({ start_hour: 7, end_hour: 21 })], [7, 12, 17]);
  // An end not after the start is on the next day.
  assert.deepEqual([...ctx.ignitionSlots({ start_hour: 22, end_hour: 7 })], [22, 3]);
  assert.deepEqual([...ctx.ignitionSlots({ start_hour: 7, end_hour: 7 })], [7, 12, 17, 22, 3]);
});

test("a target that skips ignition times for its used-up 5-hour quota says so before its failures", () => {
  const ctx = context(["targetStatus"], { translate: (key, value) => value === undefined ? key : key + ": " + value,
    parseTime: (v) => (v ? new Date(v) : null), fmtDateTime: (d) => d.toISOString() });
  assert.deepEqual(plain(ctx.targetStatus({ blocked_window: "5h", blocked_until: "2026-12-01T05:30:00Z", next_due: "2026-12-01T09:00:00Z",
    consecutive_failures: 1, circuit_until: "2026-12-01T09:00:00Z" })),
  { kind: "muted", text: "blocked_5h", title: "blocked_until: 2026-12-01T05:30:00.000Z" });
});

// ---- Notification channels ----

test("notification channels matrix covers four channels, two scopes, eight types and MCP toggle", () => {
  const html = fs.readFileSync(path.join(__dirname, "page.html"), "utf8");
  const form = html.slice(html.indexOf('<form id="settings">'));
  const section = form.slice(form.indexOf('data-i18n="notify_channels">'), form.indexOf('data-i18n="alert_rules">'));
  assert.match(section, /id="mcp-notify-enabled"[^>]*data-channel="mcp"[^>]*data-channel-field="enabled"/);
  const cols = [...section.matchAll(/<th scope="col" data-channel-col="(\w+)">/g)].map((m) => m[1]);
  assert.deepEqual(cols, ["telegram", "bark", "webhook", "mcp"]);
  const scopes = [...section.matchAll(/data-matrix-kind="scopes" data-matrix-value="(\w+)"/g)].map((m) => m[1]);
  assert.deepEqual(scopes, ["account", "total"]);
  const types = [...section.matchAll(/data-matrix-kind="types" data-matrix-value="(\w+)"/g)].map((m) => m[1]);
  assert.deepEqual(types, ["notice", "low", "critical", "exhausted", "recovery", "reminder", "reset_scheduled", "reset_completed"]);
  const boxes = [...section.matchAll(/<input[^>]*data-channel="(\w+)"[^>]*data-channel-field="(\w+)"(?:[^>]*data-channel-value="(\w+)")?[^>]*>/g)];
  assert.equal(boxes.length, 1 + 4 * (2 + 8));
  // Every channel has every scope and type exactly once.
  for (const ch of cols) {
    assert.equal(boxes.filter((b) => b[1] === ch && b[2] === "scopes").length, 2, ch + " scopes");
    assert.equal(boxes.filter((b) => b[1] === ch && b[2] === "types").length, 8, ch + " types");
  }
  const matrix = section.slice(section.indexOf('<table class="channel-matrix"'), section.indexOf("</table>"));
  // Threshold rows never hardcode percentage numbers in markup.
  assert.doesNotMatch(matrix, /data-matrix-label="(?:notice|low|critical)"[^>]*>[^<]*\d/);
  assert.doesNotMatch(matrix, /credential|ignite|plan|type="radio"/);
  assert.match(matrix, /colspan="5"/);
  const css = fs.readFileSync(path.join(__dirname, "page.css"), "utf8");
  assert.match(css, /@media \(max-width: 640px\)[\s\S]*table\.channel-matrix thead th\[data-channel-col\] \{ width: 60px; \}/);
  assert.match(css, /@media \(max-width: 480px\)[\s\S]*table\.channel-matrix thead th\[data-channel-col\] \{ width: 52px; \}/);
});

test("notification channel translations cover both languages and explain the MCP switches", () => {
  const texts = vm.createContext({});
  vm.runInContext(pageVar("I18N"), texts);
  const zh = vm.runInContext("I18N.zh", texts);
  const en = vm.runInContext("I18N.en", texts);
  const keys = [
    "notify_off", "mcp_notify_enabled", "mcp_notify_hint",
    "notify_matrix_title", "notify_matrix_item", "notify_matrix_scope", "notify_matrix_scope_head",
    "notify_matrix_type", "notify_matrix_type_head", "notify_channel_unset", "notify_channel_off",
    "notify_scope_account", "notify_scope_total",
    "notify_type_notice", "notify_type_notice_at", "notify_type_low", "notify_type_low_at",
    "notify_type_critical", "notify_type_critical_at", "notify_type_exhausted", "notify_type_recovery",
    "notify_type_reminder", "notify_type_reset_scheduled", "notify_type_reset_completed",
    "notify_matrix_hint", "notify_other_hint",
  ];
  for (const key of keys) {
    assert.ok(typeof zh[key] === "string" && zh[key].length > 0, "zh." + key);
    assert.ok(typeof en[key] === "string" && en[key].length > 0, "en." + key);
  }
  assert.match(zh.mcp_notify_hint, /get_notifications.*高级.*相互独立/);
  assert.match(en.mcp_notify_hint, /get_notifications.*Advanced.*independent/);
  assert.match(zh.notify_other_hint, /Telegram、Bark 和 Webhook.*凭证异常.*自动点火.*套餐变化.*MCP 不接收/);
  assert.match(en.notify_other_hint, /Telegram, Bark and Webhook.*credential, ignition, plan-change.*MCP does not/);
  assert.match(zh.notify_matrix_hint, /不受范围限制.*站点重置排期/);
  assert.match(en.notify_matrix_hint, /ignore scope.*Site reset schedule/);
  assert.match(zh.notify_off, /MCP 通知/);
  assert.match(en.notify_off, /MCP notifications/);
});

test("effectiveNotificationChannels applies defaults, inherits missing fields and honors explicit empty arrays", () => {
  const ctx = context(["effectiveNotificationChannels"]);
  for (const name of ["NOTIFY_CHANNELS", "NOTIFY_SCOPES", "NOTIFY_TYPES", "DEFAULT_NOTIFY_CHANNELS"]) {
    vm.runInContext(pageVar(name), ctx);
  }
  const allTypes = ["notice", "low", "critical", "exhausted", "recovery", "reminder", "reset_scheduled", "reset_completed"];
  const push = { scopes: ["account"], types: allTypes };
  assert.deepEqual(plain(ctx.effectiveNotificationChannels(null, null)), {
    telegram: push, bark: push, webhook: push,
    mcp: { enabled: false, scopes: ["total"], types: ["critical", "exhausted", "recovery", "reset_completed"] },
  });
  assert.deepEqual(plain(ctx.effectiveNotificationChannels(undefined, {})), plain(ctx.effectiveNotificationChannels(null, null)));
  // Explicit empty arrays turn scopes/types off instead of inheriting
  // defaults; missing keys inherit from status, then from the defaults.
  const raw = { telegram: { types: [] }, bark: { scopes: [] }, mcp: { enabled: true, types: [] } };
  const st = { bark: { scopes: ["account", "total"], types: ["critical"] }, webhook: { scopes: ["total"] } };
  assert.deepEqual(plain(ctx.effectiveNotificationChannels(st, raw)), {
    telegram: { scopes: ["account"], types: [] },
    bark: { scopes: [], types: ["critical"] },
    webhook: { scopes: ["total"], types: allTypes },
    mcp: { enabled: true, scopes: ["total"], types: [] },
  });
});

function channelSettingsContext(initialRaw, initialStatus) {
  const heading = saveNode("H2");
  const section = { tagName: "SECTION", querySelector: (sel) => sel === ".card-title" ? heading : null };
  const makeBox = (channel, field, value) => {
    const attrs = { "data-channel": channel, "data-channel-field": field };
    if (value !== undefined) attrs["data-channel-value"] = value;
    const box = saveNode("INPUT", attrs);
    box.type = "checkbox";
    box.checked = false;
    box.checkValidity = () => true;
    box.closest = (sel) => sel === ".settings-section" ? section : null;
    return box;
  };
  const boxes = [makeBox("mcp", "enabled")];
  const channels = ["telegram", "bark", "webhook", "mcp"];
  const scopes = ["account", "total"];
  const types = ["notice", "low", "critical", "exhausted", "recovery", "reminder", "reset_scheduled", "reset_completed"];
  for (const ch of channels) {
    for (const s of scopes) boxes.push(makeBox(ch, "scopes", s));
    for (const t of types) boxes.push(makeBox(ch, "types", t));
  }
  const byKey = (ch, field, value) => boxes.find((b) => b.getAttribute("data-channel") === ch &&
    b.getAttribute("data-channel-field") === field && (value === undefined || b.getAttribute("data-channel-value") === value));
  const writes = [], applied = [];
  const ctx = stateContext(["effectiveNotificationChannels", "channelInputs", "fillNotificationChannels", "effectiveConfig",
    "saveField", "captureIntent", "buildPatch", "refillSaved", "noteEdit", "inputTop", "topKey", "setPath", "getPath",
    "saveControls", "saveItemLabel"], {
    $: (id) => id === "settings" ? { elements: boxes } : null,
    THRESHOLDS: [], saveQueue: Promise.resolve(), settingsFilled: false,
    rawConfig: JSON.parse(JSON.stringify(initialRaw || {})),
    status: { config: JSON.parse(JSON.stringify(initialStatus || {})) },
    patchConfig: async (patch, deletions) => {
      if (ctx.failNext) { const err = ctx.failNext; ctx.failNext = null; throw new Error(err); }
      writes.push(plain(patch));
      applyConfigWrite(ctx.rawConfig, patch, deletions);
      return "tok-" + writes.length;
    },
    loadConfig: async () => {},
    showApplied: (say) => new Promise((resolve) => applied.push((ok) => {
      say(ok ? "saved" : "unverified", ok ? "save_applied" : "save_unconfirmed");
      resolve(ok);
    })),
    fillSettings: (keys) => ctx.fillNotificationChannels(ctx.effectiveConfig(), keys),
    renderIgnitionOff: () => {}, renderNotificationChannels: () => {}, renderNotifyOff: () => {},
    translate: (key, ...args) => {
      const map = {
        mcp_notify_enabled: "Enable MCP notifications", notify_matrix_scope: "Scope", notify_matrix_type: "Types",
        save_field_failed: "✕ " + args[0] + " save failed", save_failure_reason: ": " + args[0],
        save_failed_compact: "✕ Save failed", save_more_failed: " (" + args[0] + " more failed)",
      };
      return map[key] || key;
    },
    MCP_LISTEN: "127.0.0.1:8318",
  });
  for (const name of ["NOTIFY_CHANNELS", "NOTIFY_SCOPES", "NOTIFY_TYPES", "CHANNEL_TITLES", "DEFAULT_NOTIFY_CHANNELS"]) {
    vm.runInContext(pageVar(name), ctx);
  }
  ctx.fillNotificationChannels(ctx.effectiveConfig());
  return { ctx, heading, boxes, byKey, writes, applied };
}

test("channel matrix shows defaults for a config without notification_channels and saves only the changed field", async () => {
  const { ctx, byKey, writes, applied } = channelSettingsContext({}, {});
  for (const ch of ["telegram", "bark", "webhook"]) {
    assert.equal(byKey(ch, "scopes", "account").checked, true, ch + " account");
    assert.equal(byKey(ch, "scopes", "total").checked, false, ch + " total");
    for (const t of ["notice", "low", "critical", "exhausted", "recovery", "reminder", "reset_scheduled", "reset_completed"]) {
      assert.equal(byKey(ch, "types", t).checked, true, ch + " " + t);
    }
  }
  assert.equal(byKey("mcp", "enabled").checked, false);
  assert.equal(byKey("mcp", "scopes", "account").checked, false);
  assert.equal(byKey("mcp", "scopes", "total").checked, true);
  for (const t of ["critical", "exhausted", "recovery", "reset_completed"]) {
    assert.equal(byKey("mcp", "types", t).checked, true, "mcp " + t);
  }
  for (const t of ["notice", "low", "reminder", "reset_scheduled"]) {
    assert.equal(byKey("mcp", "types", t).checked, false, "mcp " + t);
  }

  // Adding Total to Telegram writes just that field; the types stay missing
  // in the stored config, so they keep following the default.
  const total = byKey("telegram", "scopes", "total");
  total.checked = true; total.settingsDirty = true; ctx.noteEdit(total);
  ctx.saveField({ target: total });
  await ctx.saveQueue;
  assert.deepEqual(writes[0], { notification_channels: { telegram: { scopes: ["account", "total"] } } });
  applied[0](true);
  await Promise.resolve();
  assert.deepEqual(plain(ctx.rawConfig.notification_channels), { telegram: { scopes: ["account", "total"] } });

  // Unchecking every MCP type writes an explicit empty list.
  for (const t of ["critical", "exhausted", "recovery", "reset_completed"]) byKey("mcp", "types", t).checked = false;
  const crit = byKey("mcp", "types", "critical");
  crit.settingsDirty = true; ctx.noteEdit(crit);
  ctx.saveField({ target: crit });
  await ctx.saveQueue;
  assert.deepEqual(writes[1], {
    notification_channels: { telegram: { scopes: ["account", "total"] }, mcp: { types: [] } },
  });
  applied[1](true);
  await Promise.resolve();
  assert.equal(byKey("mcp", "types", "critical").checked, false);
});

test("saving notification channels preserves other keys, writes explicit empty lists and keeps concurrent edits", async () => {
  const { ctx, byKey, writes, applied } = channelSettingsContext({
    notification_channels: {
      bark: { scopes: ["account"], types: ["critical"], custom_flag: true },
      other_channel: { scopes: ["total"] },
    },
  }, {});
  assert.equal(byKey("bark", "scopes", "account").checked, true);
  assert.equal(byKey("bark", "scopes", "total").checked, false);
  assert.equal(byKey("bark", "types", "critical").checked, true);
  assert.equal(byKey("bark", "types", "notice").checked, false);
  assert.equal(byKey("mcp", "enabled").checked, false);
  assert.equal(byKey("mcp", "scopes", "total").checked, true);
  assert.equal(byKey("mcp", "scopes", "account").checked, false);

  // Turning MCP notifications on neither touches mcp_enabled/mcp_key nor
  // drops other keys.
  const mcpOn = byKey("mcp", "enabled");
  mcpOn.checked = true; mcpOn.settingsDirty = true; ctx.noteEdit(mcpOn);
  ctx.saveField({ target: mcpOn });

  // Unchecking bark's only scope while the first save is queued writes [].
  const barkAcc = byKey("bark", "scopes", "account");
  barkAcc.checked = false; barkAcc.settingsDirty = true; ctx.noteEdit(barkAcc);
  ctx.saveField({ target: barkAcc });

  await ctx.saveQueue;
  assert.equal(writes.length, 2);
  assert.deepEqual(writes[0], {
    notification_channels: {
      bark: { scopes: ["account"], types: ["critical"], custom_flag: true },
      other_channel: { scopes: ["total"] },
      mcp: { enabled: true },
    },
  });
  assert.equal(writes[0].mcp_enabled, undefined);
  assert.equal(writes[0].mcp_key, undefined);
  assert.deepEqual(writes[1], {
    notification_channels: {
      bark: { scopes: [], types: ["critical"], custom_flag: true },
      other_channel: { scopes: ["total"] },
      mcp: { enabled: true },
    },
  });
  applied[0](true); applied[1](true);
  await Promise.resolve(); await Promise.resolve();
  // After confirmation and refill, explicit [] stays unchecked rather than
  // reverting to the default.
  assert.equal(byKey("bark", "scopes", "account").checked, false);
  assert.equal(byKey("bark", "scopes", "total").checked, false);
  assert.equal(byKey("mcp", "enabled").checked, true);

  // Two rapid edits inside the same (channel, field): the first
  // confirmation must not overwrite the second unconfirmed edit.
  const mcpRec = byKey("mcp", "types", "recovery");
  const mcpRes = byKey("mcp", "types", "reset_completed");
  mcpRec.checked = false; mcpRec.settingsDirty = true; ctx.noteEdit(mcpRec);
  ctx.saveField({ target: mcpRec });
  mcpRes.checked = false; mcpRes.settingsDirty = true; ctx.noteEdit(mcpRes);
  ctx.saveField({ target: mcpRes });
  await ctx.saveQueue;
  applied[2](true);
  await Promise.resolve();
  assert.equal(mcpRes.checked, false);
  assert.equal(mcpRes.settingsDirty, true);
  applied[3](true);
  await Promise.resolve();
  assert.equal(mcpRes.checked, false);
  assert.equal(mcpRes.settingsDirty, false);
  assert.deepEqual(writes[3].notification_channels.mcp.types, ["critical", "exhausted"]);
});

test("a failed notification channel field keeps its error while another field saves", async () => {
  const { ctx, heading, byKey, writes, applied } = channelSettingsContext({}, {});
  ctx.failNext = "unknown scope";
  const barkTotal = byKey("bark", "scopes", "total");
  barkTotal.checked = true; barkTotal.settingsDirty = true; ctx.noteEdit(barkTotal);
  ctx.saveField({ target: barkTotal });
  await ctx.saveQueue;
  assert.match(heading.textContent, /Bark · Scope save failed: unknown scope/);
  assert.equal(barkTotal.getAttribute("aria-invalid"), "true");
  assert.equal(byKey("bark", "scopes", "account").getAttribute("aria-invalid"), "true");

  // Saving MCP enabled succeeds without committing the failed bark.scopes
  // change and without clearing its failure.
  const mcpOn = byKey("mcp", "enabled");
  mcpOn.checked = true; mcpOn.settingsDirty = true; ctx.noteEdit(mcpOn);
  ctx.saveField({ target: mcpOn });
  await ctx.saveQueue;
  applied[0](true);
  await Promise.resolve();
  assert.deepEqual(writes[0], { notification_channels: { mcp: { enabled: true } } });
  assert.match(heading.textContent, /Bark · Scope save failed: unknown scope/);
  assert.equal(barkTotal.getAttribute("aria-invalid"), "true");
  assert.equal(mcpOn.getAttribute("aria-invalid"), null);

  // Retrying bark.scopes clears the failure.
  ctx.saveField({ target: barkTotal });
  await ctx.saveQueue;
  applied[1](true);
  await Promise.resolve();
  assert.equal(barkTotal.getAttribute("aria-invalid"), null);
  assert.doesNotMatch(heading.textContent, /save failed/);
});

test("notification channel labels use actual thresholds and reflect active state and notify-off", () => {
  const classListOf = () => ({
    set: new Set(),
    toggle(name, on) { if (on) this.set.add(name); else this.set.delete(name); },
    contains(name) { return this.set.has(name); },
  });
  const makeCell = (attrs = {}) => { const n = saveNode("TD", attrs); n.classList = classListOf(); return n; };
  const labelCells = { notice: makeCell(), low: makeCell(), critical: makeCell() };
  const stateNodes = { telegram: saveNode("SPAN"), bark: saveNode("SPAN"), webhook: saveNode("SPAN"), mcp: saveNode("SPAN") };
  const colCells = { telegram: [makeCell()], bark: [makeCell()], webhook: [makeCell()], mcp: [makeCell()] };
  const notifyOff = saveNode("P");
  const formInputs = {
    notice_threshold: { name: "notice_threshold", value: "" },
    low_threshold: { name: "low_threshold", value: "" },
    critical_threshold: { name: "critical_threshold", value: "" },
    bark_url: { name: "bark_url", value: "" },
    "webhook.url": { name: "webhook.url", value: "" },
    "telegram.enabled": { name: "telegram.enabled", checked: false },
    "telegram.bot_token": { name: "telegram.bot_token", value: "" },
  };
  const mcpToggle = saveNode("INPUT", { "data-channel": "mcp", "data-channel-field": "enabled" });
  mcpToggle.checked = false;
  const telegramNoticeBox = saveNode("INPUT", { "data-channel": "telegram", "data-channel-field": "types", "data-channel-value": "notice" });
  const barkNoticeBox = saveNode("INPUT", { "data-channel": "bark", "data-channel-field": "types", "data-channel-value": "notice" });
  const mcpCriticalBox = saveNode("INPUT", { "data-channel": "mcp", "data-channel-field": "types", "data-channel-value": "critical" });
  const mcpTotalBox = saveNode("INPUT", { "data-channel": "mcp", "data-channel-field": "scopes", "data-channel-value": "total" });
  const elements = Object.assign([mcpToggle, telegramNoticeBox, barkNoticeBox, mcpCriticalBox, mcpTotalBox], formInputs);
  const table = {
    querySelector: (sel) => {
      const m = sel.match(/^\[data-matrix-label='(\w+)'\]$/);
      return m ? labelCells[m[1]] : null;
    },
    querySelectorAll: (sel) => {
      const m = sel.match(/^\[data-channel-col='(\w+)'\]$/);
      return m ? colCells[m[1]] : [];
    },
  };
  const ctx = context(["effectiveNotificationChannels", "channelInputs", "thresholdNumber", "currentThresholds",
    "notifyTypeLabel", "telegramTokenSet", "channelActive", "renderNotificationChannels", "renderNotifyOff", "translate"], {
    lang: "zh", settingsFilled: false, rawConfig: {},
    status: { config: { notice_threshold: 20, low_threshold: 10, critical_threshold: 5 } },
    $: (id) => ({
      settings: { elements }, "channel-matrix": table, "notify-off": notifyOff, "mcp-notify-enabled": mcpToggle,
      "channel-state-telegram": stateNodes.telegram, "channel-state-bark": stateNodes.bark,
      "channel-state-webhook": stateNodes.webhook, "channel-state-mcp": stateNodes.mcp,
    })[id] || null,
  });
  for (const name of ["I18N", "NOTIFY_CHANNELS", "NOTIFY_SCOPES", "NOTIFY_TYPES", "CHANNEL_TITLES", "DEFAULT_NOTIFY_CHANNELS"]) {
    vm.runInContext(pageVar(name), ctx);
  }

  ctx.renderNotificationChannels();
  ctx.renderNotifyOff();
  // Phoenix thresholds, not the upstream 50/20/10.
  assert.equal(labelCells.notice.textContent, "提醒（≤ 20%）");
  assert.equal(labelCells.low.textContent, "偏低（≤ 10%）");
  assert.equal(labelCells.critical.textContent, "告急（≤ 5%）");
  assert.equal(telegramNoticeBox.getAttribute("aria-label"), "Telegram · 提醒（≤ 20%）");
  assert.equal(barkNoticeBox.getAttribute("aria-label"), "Bark · 提醒（≤ 20%）");
  assert.equal(mcpCriticalBox.getAttribute("aria-label"), "MCP · 告急（≤ 5%）");
  assert.equal(mcpTotalBox.getAttribute("aria-label"), "MCP · 合计");
  // All four channels inactive: notify-off shown, state captions visible.
  assert.equal(notifyOff.hidden, false);
  assert.equal(stateNodes.telegram.hidden, false);
  assert.equal(stateNodes.telegram.textContent, "未配置");
  assert.equal(stateNodes.bark.textContent, "未配置");
  assert.equal(stateNodes.mcp.hidden, false);
  assert.equal(stateNodes.mcp.textContent, "未启用");
  assert.equal(colCells.telegram[0].classList.contains("channel-inactive"), true);
  assert.equal(colCells.mcp[0].classList.contains("channel-inactive"), true);

  // Typing new thresholds updates labels live; invalid values fall back.
  ctx.settingsFilled = true;
  formInputs.notice_threshold.value = "45";
  formInputs.low_threshold.value = "999";
  formInputs.critical_threshold.value = "5";
  mcpToggle.checked = true;
  ctx.lang = "en";
  ctx.renderNotificationChannels();
  ctx.renderNotifyOff();
  assert.equal(labelCells.notice.textContent, "Notice (≤ 45%)");
  assert.equal(labelCells.low.textContent, "Low (≤ 10%)");
  assert.equal(labelCells.critical.textContent, "Critical (≤ 5%)");
  assert.equal(mcpTotalBox.getAttribute("aria-label"), "MCP · Total");
  // Enabling MCP notifications hides notify-off and activates MCP alone.
  assert.equal(notifyOff.hidden, true);
  assert.equal(stateNodes.mcp.hidden, true);
  assert.equal(colCells.mcp[0].classList.contains("channel-inactive"), false);
  assert.equal(stateNodes.bark.hidden, false);
  assert.equal(stateNodes.bark.textContent, "Not set");

  // Telegram needs both its switch and a token; a token with the switch
  // off reads "Off", not "Not set".
  formInputs["telegram.enabled"].checked = true;
  ctx.renderNotificationChannels();
  assert.equal(stateNodes.telegram.hidden, false);
  assert.equal(stateNodes.telegram.textContent, "Not set");
  formInputs["telegram.bot_token"].value = "123:abc";
  ctx.renderNotificationChannels();
  assert.equal(stateNodes.telegram.hidden, true);
  assert.equal(colCells.telegram[0].classList.contains("channel-inactive"), false);
  formInputs["telegram.enabled"].checked = false;
  ctx.renderNotificationChannels();
  assert.equal(stateNodes.telegram.hidden, false);
  assert.equal(stateNodes.telegram.textContent, "Off");

  // Without configured or typed thresholds, labels omit percentages
  // instead of hardcoding defaults.
  formInputs.notice_threshold.value = "";
  formInputs.low_threshold.value = "";
  formInputs.critical_threshold.value = "";
  ctx.status = null;
  ctx.renderNotificationChannels();
  assert.equal(labelCells.notice.textContent, "Notice");
  assert.equal(labelCells.low.textContent, "Low");
  assert.equal(labelCells.critical.textContent, "Critical");
});
