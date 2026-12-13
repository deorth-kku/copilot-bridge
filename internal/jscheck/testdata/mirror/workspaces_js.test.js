// Unit tests for the workspaces page's client JS
// (internal/mirror/static/workspaces.js): the WebSocket-driven list
// rendering, the row actions (jump-to-window / open), and the close
// button — direct close when no session runs, two-tap confirmation when
// one does (closing the window kills its agent sessions).
//
// The test reads the committed source file directly, so the suite always
// runs against the live file (no fixture copy to keep in sync). The DOM
// is the committed stub (jscheck/testdata/domstub.js); the list element
// gets an innerHTML setter that parses the assignment into child nodes.
'use strict';
const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const {
  El,
  parseHTML,
  makeDocument,
  makeWindow,
  WebSocketStub,
  installGlobals,
  uninstallGlobals,
} = require('../domstub.js');

const src = fs.readFileSync(__dirname + '/../../../mirror/static/workspaces.js', 'utf8');
const sleep = ms => new Promise(res => setTimeout(res, ms));

const URI_A = 'file:///c%3A/Users/user0/ws-a';
const URI_B = 'file:///c%3A/Users/user0/ws-b';

// The list element parses innerHTML assignments into real child nodes.
class ListEl extends El {
  constructor() { super('div', { attrs: { id: 'list' } }); }
  set innerHTML(html) {
    this.children.length = 0;
    for (const n of parseHTML(String(html))) {
      n.parentElement = this;
      this.children.push(n);
    }
  }
}

function setup(opts = {}) {
  const root = new El('div');
  const nav = new El('button', { attrs: { id: 'nav' } });
  const q = new El('input', { attrs: { id: 'q' } });
  const list = new ListEl();
  const count = new El('span', { attrs: { id: 'count' } });
  const poweroff = new El('button', { attrs: { id: 'poweroff' } });
  const toast = new El('div', { attrs: { id: 'toast' } });
  for (const el of [nav, q, list, count, poweroff, toast]) root.appendChild(el);
  const doc = makeDocument(root);
  const win = makeWindow(doc, { host: '127.0.0.1:8123' });
  WebSocketStub.instances.length = 0;
  const fetches = [];
  installGlobals(doc, win, {
    fetch: (url, init) => {
      fetches.push({ url, body: init && init.body ? JSON.parse(init.body) : null });
      return Promise.resolve({
        ok: opts.fetchOk !== false,
        json: () => Promise.resolve(opts.fetchJson || { ok: true }),
      });
    },
  });
  new Function(src)();
  const ws = WebSocketStub.instances.at(-1);
  return { root, nav, q, list, count, poweroff, toast, doc, win, ws, fetches };
}

// Deliver one workspace list to the page.
function push(ws, workspaces) {
  ws.fireMessage(JSON.stringify({ type: 'workspaces', workspaces }));
}

function rowOf(list, uri) {
  return list.children.find(c => c.getAttribute && c.getAttribute('data-uri') === uri) || null;
}

// Dispatch a click at el (the stub walks the ancestor chain from target).
function click(el) {
  el.dispatchEvent({ type: 'click', target: el, preventDefault() {} });
}

test('workspaces: open rows carry a close button, closed rows do not', () => {
  const s = setup();
  try {
    push(s.ws, [
      { uri: URI_A, name: 'ws-a', open: true, window: 't1' },
      { uri: URI_B, name: 'ws-b' },
    ]);
    assert.equal(s.count.textContent, '2 / 2');
    assert.ok(rowOf(s.list, URI_A).querySelector('.close'), 'open row must carry a close button');
    assert.equal(rowOf(s.list, URI_B).querySelector('.close'), null);
  } finally { uninstallGlobals(); }
});

test('workspaces: clicking an open row jumps to its mirror window', () => {
  const s = setup();
  try {
    push(s.ws, [{ uri: URI_A, name: 'ws-a', open: true, window: 't1' }]);
    click(rowOf(s.list, URI_A));
    assert.equal(s.win.location.href, '/?win=t1');
    assert.equal(s.fetches.length, 0, 'a row click must never hit the close API');
  } finally { uninstallGlobals(); }
});

test('workspaces: closing a session-free workspace posts the close request', async () => {
  const s = setup();
  try {
    push(s.ws, [{ uri: URI_A, name: 'ws-a', open: true, window: 't1' }]);
    click(rowOf(s.list, URI_A).querySelector('.close'));
    assert.deepEqual(s.fetches, [{ url: '/api/workspaces/close', body: { uri: URI_A } }]);
    await sleep(0); // let the response tick land (status clears on success)
    assert.equal(rowOf(s.list, URI_A).querySelector('.status').textContent, '');
  } finally { uninstallGlobals(); }
});

test('workspaces: a failed close marks the row error and keeps it', async () => {
  const s = setup({ fetchOk: false, fetchJson: { err: 'boom' } });
  try {
    push(s.ws, [{ uri: URI_A, name: 'ws-a', open: true, window: 't1' }]);
    click(rowOf(s.list, URI_A).querySelector('.close'));
    await sleep(0);
    const row = rowOf(s.list, URI_A);
    assert.ok(row.classList.contains('err'));
    assert.equal(row.querySelector('.status').textContent, 'boom');
  } finally { uninstallGlobals(); }
});

test('workspaces: a workspace with sessions arms first, the second tap closes', () => {
  const s = setup();
  try {
    push(s.ws, [
      { uri: URI_A, name: 'ws-a', open: true, window: 't1', sessions: 1 },
      { uri: URI_B, name: 'ws-b', open: true, window: 't2' },
    ]);
    const btnA = rowOf(s.list, URI_A).querySelector('.close');
    click(btnA);
    assert.equal(s.fetches.length, 0, 'the first tap must not close');
    const rowA = rowOf(s.list, URI_A);
    assert.ok(rowA.classList.contains('arm'));
    // The confirmation hint lives in the toast, not the row status.
    assert.equal(s.toast.textContent, '再点一次确认关闭（1 个会话将中断）');
    assert.ok(s.toast.classList.contains('show'));
    assert.ok(s.toast.classList.contains('warn'));
    assert.equal(rowA.querySelector('.status').textContent, '');
    // The second tap on the armed row closes it.
    click(btnA);
    assert.deepEqual(s.fetches.map(f => f.body.uri), [URI_A]);
    // A session-free row closes on the first tap (no confirmation).
    click(rowOf(s.list, URI_B).querySelector('.close'));
    assert.deepEqual(s.fetches.map(f => f.body.uri), [URI_A, URI_B]);
  } finally { uninstallGlobals(); }
});

test('workspaces: arming moves between workspaces and survives a re-render', () => {
  const s = setup();
  try {
    push(s.ws, [
      { uri: URI_A, name: 'ws-a', open: true, window: 't1', sessions: 1 },
      { uri: URI_B, name: 'ws-b', open: true, window: 't2', sessions: 2 },
    ]);
    click(rowOf(s.list, URI_A).querySelector('.close'));
    assert.ok(rowOf(s.list, URI_A).classList.contains('arm'));
    click(rowOf(s.list, URI_B).querySelector('.close'));
    // B takes the arm and A's glow is cleared IMMEDIATELY — no re-render
    // involved: the arm branch disarms the previous row before arming.
    assert.ok(rowOf(s.list, URI_B).classList.contains('arm'));
    assert.ok(!rowOf(s.list, URI_A).classList.contains('arm'), 'the old armed row must lose its glow');
    assert.equal(s.fetches.length, 0);
    // A WS push re-renders the rows: the armed state must survive.
    push(s.ws, [
      { uri: URI_A, name: 'ws-a', open: true, window: 't1', sessions: 1 },
      { uri: URI_B, name: 'ws-b', open: true, window: 't2', sessions: 2 },
    ]);
    assert.ok(rowOf(s.list, URI_B).classList.contains('arm'));
  } finally { uninstallGlobals(); }
});