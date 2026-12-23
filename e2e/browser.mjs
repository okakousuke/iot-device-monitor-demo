// 実際のサーバーとブラウザーで、画面操作・通信断・復旧・再起動・再接続を確認する。
// 使い方: node e2e/browser.mjs <サーバーの実行ファイル>
// データは一時フォルダに作成し、終了時に削除する。ブラウザーは導入済みのChromeまたはEdgeを使う。
import assert from 'node:assert/strict';
import { spawn } from 'node:child_process';
import { mkdtemp, mkdir, rm, writeFile } from 'node:fs/promises';
import { createServer as createHttp } from 'node:http';
import { createServer } from 'node:net';
import { createInterface } from 'node:readline';
import { tmpdir } from 'node:os';
import path from 'node:path';
import { chromium } from 'playwright-core';

const exe = path.resolve(process.argv[2] ?? (process.platform === 'win32' ? 'iot-monitor.exe' : 'iot-monitor'));
const shots = process.env.E2E_SCREENSHOTS;
const dataDir = await mkdtemp(path.join(tmpdir(), 'iot-monitor-e2e-'));
const port = await new Promise((resolve, reject) => {
  const s = createServer().once('error', reject).listen(0, '127.0.0.1', () => {
    const { port: p } = s.address();
    s.close(() => resolve(p));
  });
});
const url = `http://127.0.0.1:${port}`;
let server;
const passwords = {}; // 初回起動時にサーバーが表示したもの。一時データ専用
let adminCookie = '';

async function startServer(...args) {
  server = spawn(exe, ['-port', String(port), '-data', dataDir, ...args], { stdio: ['ignore', 'inherit', 'pipe'] });
  createInterface({ input: server.stderr }).on('line', (line) => {
    const m = /初期パスワード.* (\w+): (\S+)$/.exec(line);
    if (m) passwords[m[1]] = m[2];
    else console.error(line);
  });
  for (let i = 0; i < 100; i++) {
    if (server.exitCode !== null) throw new Error(`サーバーが終了しました (${server.exitCode})`);
    if (await fetch(`${url}/api/session`).then((r) => r.ok, () => false)) return;
    await new Promise((r) => setTimeout(r, 100));
  }
  throw new Error('サーバーが起動しません');
}

// Windowsでは強制終了になるため、書き込み中の異常終了からの復元も兼ねて確認できる。
async function killServer() {
  if (!server || server.exitCode !== null || server.signalCode !== null) return;
  const exited = new Promise((r) => server.once('exit', r));
  server.kill('SIGKILL');
  await exited;
}

const getState = () => fetch(`${url}/api/state`, { headers: { Cookie: adminCookie } }).then((r) => r.json());
const started = Date.now();
const step = (msg) => console.log(`[${((Date.now() - started) / 1000).toFixed(1).padStart(5)}s] OK ${msg}`);

let browser;
try {
  await startServer('-simulate=false');
  for (const channel of ['chrome', 'msedge']) {
    browser = await chromium.launch({ channel, headless: true }).catch(() => undefined);
    if (browser) break;
  }
  assert(browser, 'ChromeまたはEdgeが必要です');
  console.log(`ブラウザー: ${browser.version()}`);

  const newPage = async (options) => {
    const page = await (await browser.newContext({ locale: 'ja-JP', ...options })).newPage();
    page.setDefaultTimeout(10_000);
    page.problems = [];
    page.on('pageerror', (e) => page.problems.push(String(e)));
    page.on('console', (m) => m.type() === 'error' && page.problems.push(m.text()));
    await page.goto(url);
    return page;
  };
  const login = async (page, name, password = passwords[name]) => {
    await page.getByLabel('ユーザー名').fill(name);
    await page.getByLabel('パスワード').fill(password);
    await page.keyboard.press('Enter');
  };
  const expected = /ERR_CONNECTION|ERR_INCOMPLETE|ERR_EMPTY/; // サーバーを止めたことによるもの
  const card = (page, id, state) => page.locator(`[data-device="${id}"]${state ? `[data-state="${state}"]` : ''}`);
  const mode = (page, id, label) => card(page, id).getByRole('radio', { name: label });
  const shot = async (page, name) => {
    if (!shots) return;
    await mkdir(shots, { recursive: true });
    await page.screenshot({ path: path.join(shots, name), fullPage: true });
  };

  const page = await newPage({ viewport: { width: 1280, height: 900 }, colorScheme: 'light' });
  const second = await newPage({ viewport: { width: 390, height: 844 }, colorScheme: 'dark' });
  const loginButton = (p) => p.getByRole('button', { name: 'ログイン' });

  await loginButton(page).waitFor();
  await shot(page, 'login.png');
  assert.equal(await page.locator('[data-device]').count(), 0);
  assert.equal(await page.evaluate(() => fetch('/api/state').then((r) => r.status)), 401);
  await login(page, 'admin', 'wrong-password');
  await page.getByRole('alert').getByText('ユーザー名またはパスワードが違います').waitFor();
  assert.equal(await page.getByLabel('パスワード').inputValue(), '');
  page.problems = []; // ここまでの401は意図したもの
  await login(page, 'admin');
  await page.getByText('admin（管理者）').waitFor();
  adminCookie = (await page.context().cookies()).map((c) => `${c.name}=${c.value}`).join('; ');
  assert.equal(await page.evaluate(() => document.cookie), '', 'Cookieを画面のスクリプトから読めない');
  await login(second, 'admin');
  await second.getByText('admin（管理者）').waitFor();
  step('ログインするまで状態を表示せず、誤ったパスワードを拒否する');

  const post = (api, body) => fetch(`${url}/api/${api}`, {
    method: 'POST', headers: { 'Content-Type': 'application/json', Cookie: adminCookie }, body: JSON.stringify(body),
  }).then((r) => assert.equal(r.status, 204));
  const missingTile = page.locator('[data-count="missing"]');
  await page.locator('[data-state="waiting"]').nth(5).waitFor();
  await missingTile.getByText('初回待ち 6・途絶 0').waitFor();
  await page.getByText('履歴はまだありません').waitFor();
  await page.getByText('通知はまだありません').waitFor();
  await post('heartbeats', { deviceId: 'D-01' });
  await card(page, 'D-01', 'waiting').getByText('秒前').waitFor();
  await shot(page, 'waiting.png');
  await post('readings', { deviceId: 'D-01', temperature: 40 });
  await card(page, 'D-01', 'normal').waitFor();
  await missingTile.getByText('初回待ち 5・途絶 0').waitFor();
  step('起動直後は「初回待ち」と表示し、障害履歴に残さない');
  await killServer();
  await startServer();

  await card(page, 'D-01', 'normal').waitFor();
  await card(page, 'D-02', 'warning').waitFor();
  assert.equal(await page.locator('[data-device]').count(), 6);
  assert.match(await page.locator('[data-count="warning"]').innerText(), /1/);
  await page.getByText('リアルタイム更新中').waitFor();
  step('6台を表示し、正常と警告を区別できる');

  const before = await card(page, 'D-01').locator('.temp').innerText();
  await page.waitForFunction(
    (t) => document.querySelector('[data-device="D-01"] .temp').innerText !== t, before, { timeout: 8000 });
  step('再読み込みなしで温度が更新される');

  await mode(page, 'D-01', '高温').click();
  await card(page, 'D-01', 'warning').waitFor({ timeout: 5000 });
  await card(second, 'D-01', 'warning').waitFor({ timeout: 5000 });
  assert(await mode(second, 'D-01', '高温').isChecked());
  step('高温の操作で警告になり、別の画面にも反映される');

  // 2つの画面からほぼ同時に別のモードを選んでも、両方の画面とサーバーが同じ結果にそろう
  await Promise.all([
    mode(page, 'D-04', '高温').click(),
    mode(second, 'D-04', '通信断').click(),
  ]);
  await page.waitForTimeout(1500);
  const agreed = (await getState()).devices[3].mode;
  assert(['hot', 'down'].includes(agreed), agreed);
  for (const p of [page, second]) {
    assert.equal(await card(p, 'D-04').locator('input:checked').getAttribute('value'), agreed);
  }
  await mode(page, 'D-04', '通常運転').click();
  step(`2画面からの同時操作でも表示が一致する（結果: ${agreed}）`);

  await mode(page, 'D-01', '通常運転').click();
  await card(page, 'D-01', 'normal').waitFor({ timeout: 5000 });
  await mode(page, 'D-03', '通信断').focus();
  await page.keyboard.press('Space');
  await card(page, 'D-03', 'missing').getByText('未受信（途絶）').waitFor({ timeout: 10_000 });
  await missingTile.getByText('初回待ち 0・途絶 1').waitFor();
  await shot(second, 'missing-mobile.png');
  assert(await mode(page, 'D-03', '通信断').evaluate((el) => el === document.activeElement), '操作後もフォーカスを保つ');
  step('キーボードで通信断にすると未受信（途絶）になる');
  await card(page, 'D-03', 'offline').waitFor({ timeout: 12_000 });
  assert.match(await card(page, 'D-03').locator('.temp').getAttribute('class'), /stale/);
  step('受信がないままだとオフラインになる');
  await shot(page, 'desktop-light.png');
  await shot(second, 'mobile-dark.png');

  const beforeRestart = await getState();
  await killServer();
  await page.getByRole('alert').getByText('サーバーとの接続が切れています').waitFor({ timeout: 10_000 });
  assert(await mode(page, 'D-01', '高温').isDisabled());
  step('サーバー停止を画面で知らせ、操作を無効にする');
  await shot(page, 'disconnected.png');

  await startServer();
  await page.getByText('リアルタイム更新中').waitFor({ timeout: 12_000 });
  const afterRestart = await getState();
  const d3 = (s) => s.devices.find((d) => d.id === 'D-03');
  assert.deepEqual(d3(afterRestart), d3(beforeRestart));
  const ids = new Set(afterRestart.events.map((e) => e.id));
  assert(beforeRestart.events.every((e) => ids.has(e.id)));
  await card(page, 'D-03', 'offline').waitFor();
  step('強制終了からの再起動後も、障害・モード・履歴を復元し、画面が自動で再接続する');

  await mode(page, 'D-03', '通常運転').click();
  await card(page, 'D-03', 'normal').waitFor({ timeout: 5000 });
  await card(page, 'D-03').getByText('復旧しました').waitFor();
  await page.getByRole('combobox').selectOption('D-03');
  const rows = page.locator('.history tbody tr');
  assert.match(await rows.nth(0).innerText(), /正常に復旧しました（異常の継続時間/);
  assert.match(await rows.nth(1).innerText(), /オフライン/);
  assert.match(await rows.nth(2).innerText(), /未受信/);
  assert((await rows.allInnerTexts()).every((t) => t.includes('D-03')));
  step('通信の再開で復旧し、障害履歴に経過と継続時間が残る');

  const notices = page.locator('[data-notice-device="D-03"]');
  assert.deepEqual(await notices.evaluateAll((els) => els.map((el) => el.dataset.notice)), ['recovered', 'offline', 'missing']);
  const recorded = (await getState()).notices.filter((n) => n.deviceId === 'D-03').length;
  for (const temperature of [80, 40, 80, 40]) await post('readings', { deviceId: 'D-03', temperature });
  const flapped = await getState();
  assert.equal(flapped.notices.filter((n) => n.deviceId === 'D-03').length, recorded + 1, '警告は1回だけ通知する');
  assert.equal(flapped.events.filter((e) => e.deviceId === 'D-03').slice(0, 4).filter((e) => e.to === 'warning').length, 2);
  await shot(page, 'notices.png');
  await shot(second, 'notices-mobile.png');
  step('途絶・オフライン・復旧を通知し、短時間の繰り返しは通知を増やさず履歴にだけ残す');

  const viewer = await newPage({ viewport: { width: 1280, height: 900 } });
  await login(viewer, 'viewer');
  await viewer.getByText('viewer（閲覧者）').waitFor();
  await card(viewer, 'D-01').waitFor();
  assert(await mode(viewer, 'D-01', '高温').isDisabled());
  assert.deepEqual(viewer.problems, []);
  assert.equal(await viewer.evaluate(() => fetch('/api/simulator', {
    method: 'POST', headers: { 'Content-Type': 'application/json' }, body: '{"deviceId":"D-01","mode":"down"}',
  }).then((r) => r.status)), 403);
  assert.equal((await getState()).devices[0].mode, 'normal');
  await shot(viewer, 'viewer.png');
  step('閲覧者は状態を見られるが、画面からもAPIからも操作できない');

  const evil = createHttp((req, res) => {
    res.setHeader('Content-Type', 'text/html; charset=utf-8');
    res.end(`<form method="post" enctype="text/plain" action="${url}/api/simulator"><input name='{"deviceId":"D-01","mode":"down","x":"' value='"}'></form>
      <script>
        const post = (h) => fetch('${url}/api/simulator', { method: 'POST', mode: 'no-cors', credentials: 'include', headers: h, body: '{"deviceId":"D-01","mode":"down"}' }).catch(() => {});
        Promise.all([post({}), fetch('${url}/api/state', { credentials: 'include' }).then((r) => r.text(), () => 'blocked')]).then(([, s]) => { document.title = 'done:' + s; });
      </script>`);
  });
  await new Promise((r) => evil.listen(0, '127.0.0.1', r));
  const attacker = await page.context().newPage(); // 管理者のCookieを持つ、同じホストの別ポートのページ
  await attacker.goto(`http://127.0.0.1:${evil.address().port}/`);
  await attacker.waitForFunction(() => document.title.startsWith('done:'));
  assert.equal(await attacker.title(), 'done:blocked');
  const [submitted] = await Promise.all([
    attacker.waitForResponse((r) => r.url().endsWith('/api/simulator')),
    attacker.evaluate(() => document.querySelector('form').submit()),
  ]);
  assert.equal(submitted.status(), 403);
  await attacker.close();
  evil.close();
  assert.equal((await getState()).devices[0].mode, 'normal');
  step('別ポートの悪意あるページからは、管理者のCookieがあっても操作も読み取りもできない');

  await card(page, 'D-01').locator('svg[role="img"]').focus();
  await page.keyboard.press('ArrowLeft');
  assert.match(await card(page, 'D-01').locator('.tooltip').innerText(), /℃/);
  await card(page, 'D-01').locator('summary').click();
  await card(page, 'D-01').locator('.values tbody tr').nth(3).waitFor();
  step('グラフの値をキーボードと一覧で確認できる');

  for (const p of [page, second]) {
    const overflow = await p.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth);
    assert.equal(overflow, 0, '横方向にはみ出している');
  }
  assert.deepEqual(second.problems.concat(page.problems).filter((m) => !expected.test(m)), []);
  step('1280pxと390pxで横にはみ出さず、画面のエラーもない');

  const admin2 = await page.context().newPage(); // 同じログインを共有する別のタブ
  await admin2.goto(url);
  await admin2.getByText('admin（管理者）').waitFor();
  await page.getByRole('button', { name: 'ログアウト' }).click();
  await loginButton(page).waitFor();
  await loginButton(admin2).waitFor({ timeout: 6_000 });
  assert.equal(await page.locator('[data-device]').count(), 0);
  assert.equal((await fetch(`${url}/api/state`, { headers: { Cookie: adminCookie } })).status, 401);
  await card(second, 'D-01').waitFor(); // 別にログインした画面は続けて使える
  step('ログアウトすると別のタブも含めて表示が終わり、以前のCookieは使えない');

  // 機器名にスクリプトを含む保存データを読み込んでも、文字として表示する
  const attack = '<img src=x onerror="window.pwned=1"><script>window.pwned=1</script>';
  await killServer();
  const { devices, events, notices: saved } = afterRestart;
  devices[0].name = attack;
  await writeFile(path.join(dataDir, 'state.json'), JSON.stringify({
    seq: 1, eventId: events[0].id, noticeId: saved[0].id, devices, events, notices: saved,
  }));
  await writeFile(path.join(dataDir, 'journal.jsonl'), '');
  await startServer('-simulate=false');
  await second.getByRole('heading', { name: attack }).waitFor({ timeout: 12_000 });
  assert.equal(await second.evaluate(() => window.pwned), undefined);
  assert.equal(await second.locator('main img, main script').count(), 0);
  step('機器名に含まれるHTMLやスクリプトは実行されず、文字として表示される');
  console.log('E2E: すべて成功');
} finally {
  await browser?.close();
  await killServer();
  await rm(dataDir, { recursive: true, force: true, maxRetries: 5, retryDelay: 200 });
}
