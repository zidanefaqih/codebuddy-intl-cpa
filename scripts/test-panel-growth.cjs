const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const { test } = require('node:test');
const vm = require('node:vm');

const html = fs.readFileSync(path.join(__dirname, '../workbuddy/panel.html'), 'utf8');
const code = html.slice(html.indexOf('function esc('), html.indexOf('// mdLite renders'))
  + html.slice(html.indexOf('const managing='), html.indexOf('/* Start usage polling'));

function fixture() {
  const elements = new Map();
  const calls = [];
  const el = id => {
    if (!elements.has(id)) elements.set(id, {value: '', innerHTML: '', querySelectorAll: () => []});
    return elements.get(id);
  };
  const ctx = {
    document: {getElementById: el, addEventListener() {}, querySelectorAll: () => []},
    lastAccounts: [{auth_index: 'A', cn_growth: true}, {auth_index: 'B', cn_growth: true},
      {auth_index: 'paused', cn_growth: true, disabled: true}, {auth_index: 'global'}],
    tr: s => s, confirm: () => false, prompt: () => null,
    api: async (url, opts) => {
      calls.push([url, opts?.body && JSON.parse(opts.body)]);
      return {results: [{auth_index: 'A', snapshot: {tasks: []}}]};
    },
  };
  vm.createContext(ctx);
  vm.runInContext(code, ctx);
  el('growthAccount').value = 'A';
  return {ctx, calls, el};
}

test('growth reads are lazy; a late account response cannot replace the selection', async () => {
  const {ctx, calls, el} = fixture();
  await ctx.growthSync(true);
  assert.deepEqual(calls, []);
  assert.doesNotMatch(el('growthAccount').innerHTML, /paused|global/);
  el('growth').open = true;
  let finish;
  const older = new Promise(resolve => { finish = resolve; });
  const row = name => ({results: [{snapshot: {tasks: [{title: name}]}}]});
  ctx.api = url => url.endsWith('=A') ? older : row('<b>recent</b>');
  const first = ctx.growthQuery();
  await ctx.growthSelect('B');
  finish(row('old account'));
  await first;
  assert.match(el('growthData').innerHTML, /&lt;b&gt;recent/);
  assert.doesNotMatch(el('growthData').innerHTML, /old account|<b>recent/);
});

test('cancelled operations and all-account spending send no requests', async () => {
  const {ctx, el, calls} = fixture();
  await ctx.growthSync(true);
  el('growth').open = true;
  const acct = {auth_index: 'A', name: 'workbuddy-a.json'};
  ctx.fetch = async () => { throw new Error('unconfirmed file access'); };
  await ctx.accountFile('delete', acct);
  await ctx.accountFile('export', acct);
  await ctx.manageAccounts('test', [acct]);
  for (const action of ['open', 'makeup', 'draw']) await ctx.growthRun(action);
  el('growthAccount').value = '';
  ctx.confirm = () => true;
  for (const action of ['open', 'makeup', 'draw']) await ctx.growthRun(action);
  assert.deepEqual(calls, []);
  el('growthAutoClaim').checked = true;
  await ctx.growthRun('accept');
  assert.deepEqual(calls[0], ['/tasks/run', {action: 'accept', all: true, auto_claim: true}]);
  assert.equal(calls[1][0], '/tasks?all=true&refresh=true');
});

test('confirmed single draw stays scoped and ignores a double click', async () => {
  const {ctx, el, calls} = fixture();
  await ctx.growthSync(true);
  el('growth').open = true;
  ctx.confirm = () => true;
  await Promise.all([ctx.growthRun('draw'), ctx.growthRun('draw')]);
  assert.deepEqual(calls, [['/tasks/run', {action: 'draw', auth_index: 'A', confirm: true}],
    ['/tasks?auth_index=A&refresh=true', undefined]]);
});

test('deletion requires the exact filename and uses the host management prefix', async () => {
  const {ctx} = fixture();
  const a = {name: 'workbuddy-cn a.json', auth_index: 'A'};
  const requests = [];
  Object.assign(ctx, {
    getKey: () => 'fixture', authFailUntil: 0, authHeaders: () => ({}), API: '/custom/plugins/workbuddy',
    fetch: async (url, opts) => {
      requests.push([url, opts.method]);
      return {ok: true, json: async () => ({status: 'ok'})};
    },
    acctView: {picked: new Set(['A', 'B']), expanded: new Set(['A'])}, toast() {}, load() {},
  });
  ctx.prompt = () => 'workbuddy-cn.json';
  await ctx.accountFile('delete', a);
  assert.deepEqual(requests, []);
  ctx.prompt = () => a.name;
  await ctx.accountFile('delete', a);
  assert.deepEqual(requests, [['/custom/auth-files?name=workbuddy-cn%20a.json', 'DELETE']]);
  assert.deepEqual([...ctx.acctView.picked], ['B']);
});
