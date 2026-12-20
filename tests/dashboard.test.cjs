const { test } = require("node:test");
const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const vm = require("node:vm");

const html = fs.readFileSync(path.join(__dirname, "../internal/api/dashboard.html"), "utf8");
const script = html.match(/<script>([\s\S]*?)<\/script>/)[1];

class Element {
  constructor(tag) { this.tag = tag; }
  children = [];
  events = {};
  attributes = {};
  style = {};
  checked = false;
  disabled = false;
  value = "";
  set textContent(value) { this.children = [String(value)]; }
  get textContent() { return this.children.map(el => typeof el === "string" ? el : el.textContent).join(""); }
  append(...elements) { this.children.push(...elements); }
  replaceChildren(...elements) { this.children = elements; }
  insertCell() { const cell = new Element(); this.append(cell); return cell; }
  insertRow() { return this.insertCell(); }
  setAttribute(key, value) { this.attributes[key] = value; }
  removeAttribute(key) { delete this.attributes[key]; }
  addEventListener(name, callback) { this.events[name] = callback; }
  scrollIntoView() {}
  focus() { this.focused = true; }
  querySelectorAll(selector) {
    const all = this.children.filter(el => el instanceof Element);
    return all.filter(el => selector === "input:checked" ? el.checked : el.attributes["aria-invalid"])
      .concat(all.flatMap(el => el.querySelectorAll(selector)));
  }
  set innerHTML(_) { assert.fail("untrusted fields must be inserted as text"); }
}

function dashboard() {
  const nodes = {};
  const $ = key => nodes[key] ??= new Element();
  const document = { createElement: tag => new Element(tag), querySelector: $ };
  // Only the existing execution renderer uses an escaped HTML string.
  Object.defineProperty($("#execs"), "innerHTML", {writable: true, value: ""});
  $("#jobFields").append(...[...html.matchAll(/id="(nj\w+)"/g)].map(([, id]) => $("#" + id)));
  $("#newJob").style.display = "none";
  const calls = [];
  const page = vm.createContext({ document, localStorage: { getItem: () => "" }, confirm: () => true });
  vm.runInContext(script, page);
  page.toast = () => {};
  page.loadJobs = async () => {};
  page.fetch = async (url, opt) => {
    const body = opt.body && JSON.parse(opt.body);
    calls.push({url, method: opt.method, body});
    const [status, data] = await page.response(url, body, opt.method);
    return {ok: status < 300, status, text: async () => JSON.stringify(data)};
  };
  page.response = () => [200, {}];
  return {page, $, calls, change: () => $("#jobFields").events.input()};
}

test("job fields are text and callbacks receive their original values", () => {
  const {page} = dashboard();
  const title = `ops' "night" <span> & \\ (value)`;
  const job = { id: "id'quotes", title, cron: "* * * * *", timezone: "UTC" };
  const table = new Element();
  page.appendJob(table, job);
  const cells = table.children[0].children;
  assert.equal(cells[0].children[0].textContent, title);
  for (const [index, name] of [[0, "trigger"], [2, "delJob"]]) {
    let clicked;
    page[name] = (...args) => { clicked = args; };
    cells[5].children[index].events.click();
    assert.deepEqual(clicked, [job.id, title]);
  }
});

const step = {step_id: "alert", order_index: 1, type: "notification",
  config: {channels: ["ops"], message_template: "ok"}, continue_on_error: false};
const job = {
  id: "monitor", title: "Monitor", cron: "0 * * * *", timezone: "UTC", enabled: true,
  steps: [{...step, id: "step-row", job_id: "monitor"}],
  watchdog: {max_success_interval: "3h", channels: ["ops", "gone"]},
  failure_policy: {consecutive_failures: 2, alert_channels: ["<ops>,1", "ops"],
    cooldown: "45m", notify_on_recovery: true, auto_disable: true},
  monitoring: {consecutive_failures: 1, last_success_at: null},
};
const channels = [{id: "ops"}, {id: "<ops>,1"}];

test("new job policies default off, Validate posts the complete current draft only", async () => {
  const {page, $, calls, change} = dashboard();
  page.response = url => url === "/channels" ? [200, channels] :
    [200, {valid: true, issues: [], runtime_only: ["<runtime>"]}];
  await page.loadChannels();
  page.toggleNewJob();
  assert.equal($("#watchdogFields").hidden && $("#policyFields").hidden, true);
  assert.equal($("#njAutoDisable").checked || $("#njRecovery").checked, false);
  assert.equal(page.jobDraft().watchdog, null);
  assert.equal(page.jobDraft().failure_policy, null);
  $("#njTitle").value = " New ";
  $("#njCron").value = job.cron;
  $("#njTz").value = "UTC";
  $("#njEnabled").checked = false;
  $("#njSteps").value = JSON.stringify([step]);
  $("#njWatchdog").checked = $("#njPolicy").checked = true;
  change();
  assert.equal($("#watchdogFields").hidden || $("#policyFields").hidden, false);
  $("#njInterval").value = "36h";
  $("#njChannels").children[1].children[0].checked = true;
  $("#njAlerts").children[0].children[0].checked = true;
  $("#njThreshold").value = "4";
  $("#njAutoDisable").checked = $("#njRecovery").checked = true;
  await page.validateJob();
  const draft = {title: "New", cron: job.cron, timezone: "UTC", enabled: false, steps: [step],
    watchdog: {max_success_interval: "36h", channels: ["<ops>,1"]},
    failure_policy: {consecutive_failures: 4, alert_channels: ["ops"], notify_on_recovery: true, auto_disable: true}};
  assert.deepEqual(calls.slice(1), [{url: "/jobs/dry-run", method: "POST", body: draft}]);
  assert.match($("#njStatus").textContent, /Draft valid.*Runtime only.*<runtime>/);
  assert.equal($("#newJob").style.display, "block");
  await page.submitJob();
  assert.deepEqual(calls[2], {method: "POST", url: "/jobs", body: draft});
  assert.equal($("#newJob").style.display, "none");
});

test("edit preserves missing recipients and step values, stale enabled is never sent by a title save", async () => {
  const {page, $, calls} = dashboard();
  page.response = url => url === "/channels" ? [200, channels] : url === "/jobs/dry-run"
    ? [200, {valid: true, issues: []}] : [200, job];
  await page.editJob(job.id);
  await page.loadChannels(); // a refresh after edit must not dirty the draft
  assert.match($("#njChannels").textContent, /gone \(unavailable\)/);
  assert.equal($("#njAutoDisable").checked && $("#njRecovery").checked, true);
  assert.equal($("#njCooldown").value, "45m");
  $("#njSteps").value = JSON.stringify([Object.fromEntries(Object.entries(step).reverse())]);
  await page.submitJob();
  assert.equal(calls.length, 2, "no-op save should skip PATCH");
  $("#njTitle").value = "Edited";
  await page.validateJob();
  assert.deepEqual(calls[2], {method: "POST", url: "/jobs/dry-run", body: {
    title: "Edited", enabled: true, steps: [step], cron: job.cron, timezone: "UTC",
    watchdog: job.watchdog, failure_policy: job.failure_policy}});
  let live = {...job, enabled: false};
  page.response = (_, patch) => [200, live = {...live, ...patch}];
  await page.submitJob();
  assert.deepEqual(calls[3], {url: "/jobs/monitor", method: "PATCH", body: {title: "Edited"}});
  assert.equal(live.enabled, false);
  assert.equal(live.steps[0].id, "step-row");
});

const largeThresholdJob = {...job, id: "B", title: "B",
  failure_policy: {...job.failure_policy, consecutive_failures: 9007199254740992}};

test("first edit of a large threshold allows a safe correction without sending rounded data", async () => {
  const {page, $, calls, change} = dashboard();
  page.response = url => url === "/jobs/dry-run" ? [200, {valid: true}] : [200, largeThresholdJob];
  await page.editJob("B");
  assert.equal($("#newJob").style.display, "block");
  assert.equal($("#njThresholdHint").hidden, false);
  assert.equal($("#njThreshold").value, "");
  await page.validateJob();
  assert.equal($("#njThreshold").attributes["aria-invalid"], "true");
  $("#njCooldown").value = "1h";
  change();
  await page.submitJob();
  assert.match($("#njStatus").textContent, /Save failed.*consecutive_failures/);
  $("#njThreshold").value = "9007199254740993";
  change();
  await page.submitJob();
  assert.equal(calls.length, 1, "no validation or write may send an unsafe threshold");
  $("#njThreshold").value = String(Number.MAX_SAFE_INTEGER);
  change();
  await page.validateJob();
  await page.submitJob();
  const policy = {...job.failure_policy, cooldown: "1h", consecutive_failures: Number.MAX_SAFE_INTEGER};
  assert.equal(calls[1].url, "/jobs/dry-run");
  assert.deepEqual(calls[1].body.failure_policy, policy);
  assert.deepEqual(calls[2], {method: "PATCH", url: "/jobs/B", body: {failure_policy: policy}});
});

test("switching from disabled A to B compares thresholds only against B, preserving concurrent disable", async () => {
  const a = {...job, id: "A", title: "A", enabled: false,
    failure_policy: {...job.failure_policy, consecutive_failures: 3}};
  for (const [stored, next] of [[9007199254740992, 3], [9007199254740992, 5], [5, 7]]) {
    const {page, $, calls, change} = dashboard();
    let live = {...largeThresholdJob, failure_policy: {...job.failure_policy, consecutive_failures: stored}};
    page.response = (url, body, method) => {
      if (url === "/jobs/A") return [200, a];
      if (method === "PATCH") live = {...live, ...body};
      return [200, live];
    };
    await page.editJob("A");
    await page.editJob("B");
    assert.equal($("#njId").textContent, "B");
    assert.equal($("#njEnabled").checked, true);
    assert.equal($("#njThresholdHint").hidden, Number.isSafeInteger(stored));
    live.enabled = false;
    $("#njThreshold").value = String(next);
    change();
    await page.submitJob();
    assert.deepEqual(calls.slice(2), [{method: "PATCH", url: "/jobs/B",
      body: {failure_policy: {...job.failure_policy, consecutive_failures: next}}}]);
    assert.equal(live.enabled, false);
    assert.equal(live.failure_policy.consecutive_failures, next);
  }
});

test("a stored out-of-range threshold can be left untouched or explicitly removed", async () => {
  const {page, $, calls, change} = dashboard();
  page.openJobForm(largeThresholdJob);
  await page.submitJob();
  assert.equal(calls.length, 0);
  $("#njTitle").value = "Only title";
  change();
  await page.submitJob();
  assert.deepEqual(calls[0], {method: "PATCH", url: "/jobs/B", body: {title: "Only title"}});
  page.openJobForm(largeThresholdJob);
  $("#njPolicy").checked = false;
  change();
  await page.submitJob();
  assert.deepEqual(calls[1].body, {failure_policy: null});
  page.openJobForm(job);
  assert.equal($("#njThresholdHint").hidden, true);
});

test("a failed form fill reports the error and leaves no mixed draft to submit", async () => {
  const {page, $, calls} = dashboard();
  let error;
  page.toast = message => { error = message; };
  page.openJobForm(job);
  page.response = () => [200, {...largeThresholdJob, steps: [null]}];
  await page.editJob("B");
  assert.match(error, /Could not open job/);
  assert.equal($("#newJob").style.display, "none");
  await page.submitJob();
  await page.validateJob();
  assert.equal(calls.length, 1);
});

test("only changed fields are patched, explicitly disabling a policy sends null", async () => {
  const {page, $, calls} = dashboard();
  page.openJobForm(job);
  $("#njWatchdog").checked = false;
  $("#njCooldown").value = "20m";
  $("#njAutoDisable").checked = false;
  await page.submitJob();
  assert.deepEqual(calls[0].body, {watchdog: null, failure_policy: {...job.failure_policy, cooldown: "20m", auto_disable: false}});
  page.openJobForm(job);
  $("#njPolicy").checked = false;
  await page.submitJob();
  assert.deepEqual(calls[1].body, {failure_policy: null});
  page.openJobForm(job);
  $("#njEnabled").checked = false;
  $("#njSteps").value = JSON.stringify([{...step, retry: 2}]);
  await page.submitJob();
  assert.deepEqual(calls[2].body, {enabled: false, steps: [{...step, retry: 2}]});
  page.openJobForm();
  assert.equal($("#njPolicy").checked || $("#njWatchdog").checked || $("#njAutoDisable").checked, false);
});

test("invalid 200 and save errors target the right controls, preserve input and use text", async () => {
  const {page, $, calls, change} = dashboard();
  page.openJobForm(job);
  const issues = ["steps[0].config.channels[0]: <missing>", "watchdog.channels[0]: not found",
    "failure_policy.alert_channels[0]: channel not found", "invalid timezone", "invalid cron or no next occurrence"];
  page.response = () => [200, {valid: false, issues, runtime_only: ["<check at runtime>"]}];
  await page.validateJob();
  const status = $("#njStatus");
  assert.match(status.textContent, /Draft invalid.*<missing>.*<check at runtime>/);
  for (const [i, id] of ["#njSteps", "#njChannels", "#njAlerts", "#njTz", "#njCron"].entries()) {
    assert.equal($(id).attributes["aria-invalid"], "true");
    status.children[i+1].children[0].events.click();
    assert.equal($(id).focused, true);
  }
  $("#njCooldown").value = "broken";
  change();
  assert.equal(status.textContent, "");
  assert.equal($("#njSteps").attributes["aria-invalid"], undefined);
  page.response = () => [400, {error: "failure_policy.cooldown must be a positive duration"}];
  await page.submitJob();
  assert.match(status.textContent, /Save failed.*cooldown/);
  assert.equal($("#njCooldown").attributes["aria-invalid"], "true");
  assert.equal($("#njCooldown").value, "broken");
  assert.equal($("#newJob").style.display, "block");
  assert.equal($("#jobFields").disabled, false);
  $("#njSteps").value = "{broken";
  await page.validateJob();
  await page.submitJob();
  assert.equal($("#njSteps").value, "{broken");
  assert.match(status.textContent, /steps JSON/);
  assert.equal(calls.length, 2);
  $("#njSteps").value = "[]";
  $("#njThreshold").value = "1.5";
  await page.validateJob();
  assert.equal($("#njThreshold").attributes["aria-invalid"], "true");
  assert.equal(calls.length, 2);
});

test("late validation cannot replace a new result, a different editor or a save error", async () => {
  const {page, $, change} = dashboard();
  page.openJobForm(job);
  const status = $("#njStatus");
  for (const scenario of ["edit", "switch", "cancel", "save"]) {
    if (scenario === "save") $("#njTitle").value = "do not lose";
    let complete;
    page.response = () => new Promise(resolve => { complete = resolve; });
    const old = page.validateJob();
    assert.equal($("#njValidate").disabled, true);
    page.response = url => url === "/jobs/dry-run" ? [200, {valid: true, issues: []}] : [409, {error: "job changed concurrently"}];
    if (scenario === "edit") {
      $("#njCron").value = "0 9 * * *";
      change();
      await page.validateJob();
    } else if (scenario === "switch") page.openJobForm();
    else if (scenario === "cancel") page.closeJobForm();
    else await page.submitJob();
    complete([200, {valid: false, issues: ["late"]}]);
    await old;
    assert.equal($("#njValidate").disabled, false);
    if (scenario === "edit") assert.equal(status.textContent, "Draft valid");
    else if (scenario === "save") assert.match(status.textContent, /Save failed.*concurrently/);
    else assert.equal(status.textContent, "");
    page.openJobForm(job);
  }
});

test("only recorded sources can identify an automatic disable", () => {
  const {page} = dashboard();
  for (const [source, expected] of [["manual", "Manually disabled"], ["failure_policy", "Auto-disabled by Failure Policy"],
    ["created_disabled", "Created disabled"], ["unknown", "Reason unknown"], [undefined, "Reason unknown"], ["<script>", "Reason unknown"]]) {
    const table = new Element();
    const monitoring = {consecutive_failures: 3, last_success_at: "2026-02-22T09:00:00Z", disabled_reason: source};
    page.appendJob(table, {...job, enabled: false, monitoring, failure_policy: source === "failure_policy" ? null : job.failure_policy});
    const cells = table.children[0].children;
    assert.match(cells[3].textContent, /3 consecutive failures.*Last success.*2026/);
    assert.equal(cells[4].textContent, expected);
  }
  const table = new Element();
  page.appendJob(table, {...job, enabled: false, monitoring: undefined});
  assert.match(table.textContent, /Unavailable.*Reason unknown/);
});

test("job filter combines status, ad-hoc and paging, preserves selection and rejects late pages", async () => {
  const {page, $, calls} = dashboard();
  const id = "a /?#&+";
  const named = {id, title: "<b>raw</b>"};
  page.jobFilter([named]);
  assert.equal($("#execJob").children[1].textContent, named.title + " · " + id);
  $("#execJob").value = id;
  $("#incAdhoc").checked = true;
  $("#execStatus").value = "failed";
  page.jobFilter([named]);
  assert.equal($("#execJob").value, id);
  const execution = {job_id: id, status: 'failed" onclick="oops', steps: [{stdout: "<b>unsafe</b>", exit_code: 1}]};
  page.response = () => [200, Array(10).fill(execution)];
  await page.resetExecs();
  assert.equal($("#execNext").disabled, false);
  assert.equal($("#execPrev").disabled, true);
  assert.match($("#execs").innerHTML, /&lt;b&gt;unsafe&lt;\/b&gt;/);
  assert.doesNotMatch($("#execs").innerHTML, /" onclick="/);
  let finish;
  page.response = () => new Promise(resolve => { finish = resolve; });
  const previous = page.pageExecs(1);
  const query = new URL(calls[1].url, "http://mock.invalid").searchParams;
  assert.deepEqual(Object.fromEntries(query), {limit:"10", offset:"10", include_adhoc:"true", status:"failed", job_id:id});
  $("#execJob").value = "";
  page.response = () => [200, []];
  await page.resetExecs();
  finish([500, {error: "stale"}]);
  await previous;
  assert.equal(calls[2].url, "/executions?limit=10&offset=0&include_adhoc=true&status=failed");
  assert.match($("#execs").innerHTML, /No executions/);
  assert.equal($("#execPage").textContent, "page 1");
  assert.equal($("#execNext").disabled, true);
  $("#execJob").value = id;
  await page.pageExecs(1);
  page.jobFilter([]);
  assert.equal($("#execJob").value, "");
  assert.equal(calls.at(-1).url, calls[2].url);
});

test("trigger, ad-hoc send, toggle and delete stay separate from validation", async () => {
  const {page, $, calls} = dashboard();
  const id = "a&b";
  page.loadExecs = async () => {};
  page.response = () => [200, {status:"success", stdout:"<unsafe>"}];
  await page.trigger(id, "ops");
  $("#sendBody").value = JSON.stringify({steps:[step]});
  await page.runSend();
  assert.match($("#sendOut").textContent, /<unsafe>/);
  await page.toggleJob(id, false);
  await page.delJob(id, "ops");
  assert.deepEqual(calls, [
    {method:"POST", url:"/jobs/a%26b/trigger?wait=true&timeout=60", body:undefined},
    {method:"POST", url:"/send", body:{steps:[step]}},
    {method:"PATCH", url:"/jobs/a%26b", body:{enabled:false}},
    {method:"DELETE", url:"/jobs/a%26b", body:undefined},
  ]);
});

test("late job fetch cannot overwrite a new draft, and a failed validation leaves it editable", async () => {
  const {page, $, change} = dashboard();
  let resolve;
  page.response = () => new Promise(done => { resolve = done; });
  const loading = page.editJob(job.id);
  page.openJobForm();
  $("#njTitle").value = "keep this";
  change();
  resolve([200, job]);
  await loading;
  assert.equal($("#njTitle").value, "keep this");
  assert.equal($("#njMode").textContent, "New job");
  page.response = () => [401, null];
  await page.validateJob();
  assert.match($("#njStatus").textContent, /Validation failed.*HTTP 401/);
  assert.equal($("#njTitle").value, "keep this");
  assert.equal($("#njValidate").disabled || $("#jobFields").disabled, false);
  const table = new Element();
  page.appendJob(table, {...job, failure_policy: null, monitoring: {consecutive_failures: 0}});
  assert.match(table.textContent, /Failure Policy off.*Last success/);
});
