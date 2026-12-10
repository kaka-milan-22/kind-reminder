const { test } = require("node:test");
const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const vm = require("node:vm");

test("job fields are text and callbacks receive their original values", () => {
  const html = fs.readFileSync(path.join(__dirname, "../internal/api/dashboard.html"), "utf8");
  const script = html.match(/<script>([\s\S]*?)<\/script>/)[1];
  class Element {
    children = [];
    events = {};
    append(...elements) { this.children.push(...elements); }
    insertCell() { const cell = new Element(); this.append(cell); return cell; }
    insertRow() { return this.insertCell(); }
    addEventListener(name, callback) { this.events[name] = callback; }
    set innerHTML(_) { assert.fail("job fields must be inserted as text"); }
  }
  const document = { createElement: () => new Element(), querySelector: () => new Element() };
  const page = vm.createContext({ document, localStorage: { getItem: () => "" } });
  vm.runInContext(script, page);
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
